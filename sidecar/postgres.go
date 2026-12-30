package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	rdsauth "github.com/aws/aws-sdk-go-v2/feature/rds/auth"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

const (
	// Covers the token, the connect and the sign-in. After that a connection has no limit.
	postgresSignInTimeout = 15 * time.Second
	// The same limit Postgres puts on the first message.
	maxStartupMessage = 10000
	// A sign-in reply is a few hundred bytes, so a longer one is not Postgres.
	maxSignInMessage = 1 << 16
)

// Codes a client can send in place of a protocol version.
// https://www.postgresql.org/docs/current/protocol-message-formats.html
const (
	cancelRequest = 80877102
	sslRequest    = 80877103
	gssRequest    = 80877104
)

// postgresLoop lets an app use an AWS database exactly like the one in the cluster.
// The app connects to localhost with no password and no TLS.
// This signs in to AWS with the pod's identity, checks the server's certificate, then copies bytes.
type postgresLoop struct {
	dir    string
	listen string
	token  func(ctx context.Context) (string, error)
	logger *slog.Logger
}

func newPostgresLoop(dir string, logger *slog.Logger, fetchSVID svidFetcher) *postgresLoop {
	return &postgresLoop{
		dir: dir,
		// Loopback only. Anything that can reach this port is signed in to the database.
		listen: "127.0.0.1:5432",
		token:  rdsToken(dir, fetchSVID),
		logger: logger,
	}
}

// rdsToken returns a function that makes a database token. AWS accepts each one for 15 minutes.
// Making a token is local. Only the STS trade behind it leaves the pod, about once an hour.
func rdsToken(dir string, fetchSVID svidFetcher) func(context.Context) (string, error) {
	client := sts.New(sts.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(envOr("STS_ENDPOINT", "https://sts.us-east-1.amazonaws.com")),
		Credentials:  aws.AnonymousCredentials{},
	})
	audience := envOr("STS_AUDIENCE", "sts.amazonaws.com")
	// The binding can arrive after this container starts, so the role is read on each trade.
	creds := aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		role, err := readFile(dir, "role-arn")
		if err != nil {
			return aws.Credentials{}, err
		}
		out, err := stscreds.NewWebIdentityRoleProvider(client, role, svidRetriever{audience: audience, fetchSVID: fetchSVID},
			func(o *stscreds.WebIdentityRoleOptions) { o.RoleSessionName = "sql" }).Retrieve(ctx)
		if err != nil {
			// The code only. The full message holds the account ID, and these logs ship to Loki.
			return aws.Credentials{}, fmt.Errorf("STS refused the database role: %s", errorCode(err))
		}
		return out, nil
	}))
	return func(ctx context.Context) (string, error) {
		endpoint, err := readFile(dir, "endpoint")
		if err != nil {
			return "", err
		}
		user, err := readFile(dir, "username")
		if err != nil {
			return "", err
		}
		return rdsauth.BuildAuthToken(ctx, endpoint, "us-east-1", user, creds)
	}
}

func (l *postgresLoop) run(ctx context.Context) error {
	ln, err := net.Listen("tcp", l.listen)
	if err != nil {
		l.logger.Error("cannot listen for database connections", "error", err)
		return err
	}
	return l.serve(ctx, ln)
}

func (l *postgresLoop) serve(ctx context.Context, ln net.Listener) error {
	defer context.AfterFunc(ctx, func() { _ = ln.Close() })()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer func() { _ = conn.Close() }()
			if err := l.handle(ctx, conn); err != nil {
				l.logger.Warn("database connection failed", "error", err)
			}
		}()
	}
}

func (l *postgresLoop) handle(ctx context.Context, app net.Conn) error {
	deadline := time.Now().Add(postgresSignInTimeout)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	_ = app.SetDeadline(deadline)

	startup, code, err := readStartup(app)
	if errors.Is(err, io.EOF) {
		return nil // A port check: it connected and sent nothing.
	}
	if err != nil {
		return err
	}

	db, err := l.dial(ctx)
	if err != nil {
		_, _ = app.Write(fatalMessage("workload-identity-sidecar: " + err.Error()))
		return err
	}
	defer func() { _ = db.Close() }()
	_ = db.SetDeadline(deadline)

	if _, err := db.Write(startup); err != nil {
		return fmt.Errorf("sending the first message: %w", err)
	}
	// Postgres never answers a cancel. It closes the connection.
	if code == cancelRequest {
		return nil
	}
	if err := l.signIn(ctx, app, db); err != nil {
		return err
	}

	_ = app.SetDeadline(time.Time{})
	_ = db.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	for _, pair := range [][2]net.Conn{{app, db}, {db, app}} {
		go func() {
			_, _ = io.Copy(pair[0], pair[1])
			done <- struct{}{}
		}()
	}
	// Either side closing ends the session. The deferred closes stop the other copy.
	<-done
	return nil
}

// readStartup returns the app's first real message, whole, and its code.
// An app that asks for encryption first is told no. It then carries on in plain text,
// which never leaves the pod.
func readStartup(app net.Conn) ([]byte, uint32, error) {
	// An app may ask once for each kind of encryption before the real message.
	for range 3 {
		header := make([]byte, 8)
		if _, err := io.ReadFull(app, header); err != nil {
			return nil, 0, err
		}
		size, code := binary.BigEndian.Uint32(header), binary.BigEndian.Uint32(header[4:])
		if size < 8 || size > maxStartupMessage {
			return nil, 0, errors.New("the app did not send a Postgres message")
		}
		if code == sslRequest || code == gssRequest {
			if _, err := app.Write([]byte("N")); err != nil {
				return nil, 0, err
			}
			continue
		}
		message := make([]byte, size)
		copy(message, header)
		if _, err := io.ReadFull(app, message[8:]); err != nil {
			return nil, 0, err
		}
		return message, code, nil
	}
	return nil, 0, errors.New("the app kept asking for encryption")
}

// dial connects to the real database and proves it is the right one before anything is sent.
func (l *postgresLoop) dial(ctx context.Context) (net.Conn, error) {
	endpoint, err := readFile(l.dir, "endpoint")
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, fmt.Errorf("reading the endpoint: %w", err)
	}
	pem, err := readFile(l.dir, "certificates")
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(pem)) {
		return nil, errors.New("the binding holds no valid certificates")
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", endpoint)
	if err != nil {
		return nil, fmt.Errorf("connecting to the database: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	request := binary.BigEndian.AppendUint32(nil, 8)
	request = binary.BigEndian.AppendUint32(request, sslRequest)
	answer := make([]byte, 1)
	if _, err = conn.Write(request); err == nil {
		_, err = io.ReadFull(conn, answer)
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("asking the database for TLS: %w", err)
	}
	if answer[0] != 'S' {
		_ = conn.Close()
		return nil, errors.New("the database refused TLS")
	}
	secure := tls.Client(conn, &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS12})
	if err := secure.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("checking the database's certificate: %w", err)
	}
	return secure, nil
}

// signIn answers the password question with a token and passes everything else to the app.
// The app sees a server that never asked.
func (l *postgresLoop) signIn(ctx context.Context, app, db net.Conn) error {
	for {
		kind, message, err := readMessage(db)
		if err != nil {
			return fmt.Errorf("signing in to the database: %w", err)
		}
		if kind == 'R' && len(message) >= 9 {
			switch method := binary.BigEndian.Uint32(message[5:]); method {
			case 0: // Signed in.
				_, err := app.Write(message)
				return err
			case 3: // Send the password as text. RDS asks this way for a token.
				token, err := l.token(ctx)
				if err != nil {
					_, _ = app.Write(fatalMessage("workload-identity-sidecar: " + err.Error()))
					return err
				}
				reply := binary.BigEndian.AppendUint32([]byte{'p'}, uint32(4+len(token)+1))
				reply = append(append(reply, token...), 0)
				if _, err := db.Write(reply); err != nil {
					return fmt.Errorf("sending the token: %w", err)
				}
				continue
			default:
				err := fmt.Errorf("the database asked for sign-in method %d, so its user does not have rds_iam", method)
				_, _ = app.Write(fatalMessage("workload-identity-sidecar: " + err.Error()))
				return err
			}
		}
		if _, err := app.Write(message); err != nil {
			return err
		}
		if kind == 'E' {
			return errors.New("the database refused the sign-in, and the app has the reason")
		}
	}
}

// readMessage reads one message and no further, so the copy that follows misses nothing.
func readMessage(r io.Reader) (byte, []byte, error) {
	header := make([]byte, 5)
	if _, err := io.ReadFull(r, header); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size < 4 || size > maxSignInMessage {
		return 0, nil, errors.New("not a Postgres reply")
	}
	message := make([]byte, 1+size)
	copy(message, header)
	_, err := io.ReadFull(r, message[5:])
	return header[0], message, err
}

// fatalMessage is a Postgres error, so the app logs a reason instead of a dropped connection.
// 08006 is Postgres's own code for a failed connection.
func fatalMessage(text string) []byte {
	body := "SFATAL\x00VFATAL\x00C08006\x00M" + text + "\x00\x00"
	return append(binary.BigEndian.AppendUint32([]byte{'E'}, uint32(4+len(body))), body...)
}
