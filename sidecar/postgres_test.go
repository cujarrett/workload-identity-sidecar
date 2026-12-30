package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func pgMessage(kind byte, body string) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{kind}, uint32(4+len(body))), body...)
}

func pgStartup(code uint32, body string) []byte {
	head := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
	return append(binary.BigEndian.AppendUint32(head, code), body...)
}

const (
	protocol3   = 196608
	askPassword = "\x00\x00\x00\x03"
	signedIn    = "\x00\x00\x00\x00"
)

// testProxy runs the proxy in front of a fake database.
// The certificate covers 127.0.0.1 and not localhost.
func testProxy(t *testing.T, host string, trusted bool, database func(net.Conn)) net.Conn {
	t.Helper()
	issuer := httptest.NewTLSServer(nil)
	t.Cleanup(issuer.Close)
	ca := issuer.Certificate()
	if !trusted {
		ca = otherCA(t)
	}

	dbListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbListener.Close() })
	go func() {
		conn, err := dbListener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		request := make([]byte, 8)
		if _, err := io.ReadFull(conn, request); err != nil || !bytes.Equal(request, pgStartup(sslRequest, "")) {
			t.Errorf("the proxy's first message was %v, want a request for TLS", request)
			return
		}
		if database == nil {
			_, _ = conn.Write([]byte("N"))
			return
		}
		_, _ = conn.Write([]byte("S"))
		secure := tls.Server(conn, &tls.Config{Certificates: issuer.TLS.Certificates})
		if secure.Handshake() != nil {
			return
		}
		database(secure)
	}()

	dir := t.TempDir()
	_, port, _ := net.SplitHostPort(dbListener.Addr().String())
	writeBinding(t, dir, map[string]string{
		"endpoint":     net.JoinHostPort(host, port),
		"certificates": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})),
	})
	l := &postgresLoop{
		dir:    dir,
		token:  func(context.Context) (string, error) { return "fresh-token", nil },
		logger: slog.New(slog.DiscardHandler),
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = l.serve(t.Context(), ln) }()
	app, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	_ = app.SetDeadline(time.Now().Add(5 * time.Second))
	return app
}

func writeBinding(t *testing.T, dir string, keys map[string]string) {
	t.Helper()
	for name, value := range keys {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// otherCA is a certificate that signed nothing in these tests.
func otherCA(t *testing.T) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func TestPostgres_SignsInWithATokenTheAppNeverSees(t *testing.T) {
	startup := pgStartup(protocol3, "user\x00app\x00database\x00orders\x00\x00")
	app := testProxy(t, "127.0.0.1", true, func(db net.Conn) {
		got := make([]byte, len(startup))
		if _, _ = io.ReadFull(db, got); !bytes.Equal(got, startup) {
			t.Errorf("startup = %q, want it unchanged", got)
		}
		_, _ = db.Write(pgMessage('R', askPassword))
		want := pgMessage('p', "fresh-token\x00")
		got = make([]byte, len(want))
		if _, _ = io.ReadFull(db, got); !bytes.Equal(got, want) {
			t.Errorf("password message = %q, want %q", got, want)
		}
		// Sent in one write, the way Postgres does, so a proxy that reads ahead loses the second.
		_, _ = db.Write(append(pgMessage('R', signedIn), pgMessage('Z', "I")...))
		_, _ = io.Copy(db, db)
	})

	// sslmode=prefer, the default in most drivers, asks for TLS and accepts no.
	_, _ = app.Write(pgStartup(sslRequest, ""))
	answer := make([]byte, 1)
	if _, _ = io.ReadFull(app, answer); string(answer) != "N" {
		t.Fatalf("answer to a request for TLS = %q, want N", answer)
	}
	_, _ = app.Write(startup)
	want := append(pgMessage('R', signedIn), pgMessage('Z', "I")...)
	want = append(want, "a query"...)
	_, _ = app.Write([]byte("a query"))
	got := make([]byte, len(want))
	if _, err := io.ReadFull(app, got); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the app received %q, want %q (%v)", got, want, err)
	}
}

// The token must never reach a server that has not proved who it is.
func TestPostgres_FailuresReachTheAppAsAPostgresError(t *testing.T) {
	leak := func(db net.Conn) {
		if n, _ := io.Copy(io.Discard, db); n > 0 {
			t.Errorf("the proxy sent %d bytes to a server it did not trust", n)
		}
	}
	reply := func(message []byte) func(net.Conn) {
		return func(db net.Conn) {
			_, _ = db.Read(make([]byte, 512))
			_, _ = db.Write(message)
		}
	}
	tests := []struct {
		name     string
		host     string
		trusted  bool
		database func(net.Conn)
		want     string
	}{
		{"no TLS", "127.0.0.1", true, nil, "refused TLS"},
		{"unknown certificate", "127.0.0.1", false, leak, "certificate"},
		{"wrong hostname", "localhost", true, leak, "certificate"},
		{"user without rds_iam", "127.0.0.1", true, reply(pgMessage('R', "\x00\x00\x00\x0aSCRAM-SHA-256\x00\x00")), "rds_iam"},
		{"sign-in refused", "127.0.0.1", true, reply(pgMessage('E', "SFATAL\x00C28000\x00Mrefused\x00\x00")), "28000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := testProxy(t, tt.host, tt.trusted, tt.database)
			_, _ = app.Write(pgStartup(protocol3, "user\x00app\x00\x00"))
			got, _ := io.ReadAll(app)
			if len(got) == 0 || got[0] != 'E' || !strings.Contains(string(got), tt.want) {
				t.Errorf("the app received %q, want a Postgres error with %q", got, tt.want)
			}
		})
	}
}

func TestPostgres_PassesOnACancel(t *testing.T) {
	cancel := pgStartup(cancelRequest, "\x00\x00\x00\x01\x00\x00\x00\x02")
	received := make(chan []byte, 1)
	app := testProxy(t, "127.0.0.1", true, func(db net.Conn) {
		got, _ := io.ReadAll(db)
		received <- got
	})
	_, _ = app.Write(cancel)
	select {
	case got := <-received:
		if !bytes.Equal(got, cancel) {
			t.Errorf("the database received %q, want %q", got, cancel)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancel never arrived")
	}
}

func TestReadStartup_RefusesWhatIsNotPostgres(t *testing.T) {
	for name, input := range map[string]string{
		"an HTTP request": "GET / HTTP/1.1\r\n\r\n",
		"a short length":  "\x00\x00\x00\x04\x00\x03\x00\x00",
	} {
		t.Run(name, func(t *testing.T) {
			app, proxy := net.Pipe()
			go func() { _, _ = app.Write([]byte(input)); _ = app.Close() }()
			if _, _, err := readStartup(proxy); err == nil {
				t.Error("accepted, want an error")
			}
		})
	}
}

func TestRDSToken_IsForTheBindingsUserAndEndpoint(t *testing.T) {
	sts := httptest.NewServer(stsAnswer(t))
	defer sts.Close()
	t.Setenv("STS_ENDPOINT", sts.URL)
	dir := t.TempDir()
	writeBinding(t, dir, map[string]string{
		"endpoint": "db.example.us-east-1.rds.amazonaws.com:5432", "username": "app", "role-arn": "arn:aws:iam::1:role/r",
	})
	token, err := rdsToken(dir, func(context.Context, string) (string, error) { return "svid", nil })(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"db.example.us-east-1.rds.amazonaws.com:5432", "Action=connect", "DBUser=app", "X-Amz-Expires=900"} {
		if !strings.Contains(token, want) {
			t.Errorf("token does not hold %q", want)
		}
	}
}

// stsAnswer is a fake STS that checks it was given the pod's own token.
func stsAnswer(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if got := r.FormValue("WebIdentityToken"); got != "svid" {
			t.Errorf("STS received the token %q, want the pod's own", got)
		}
		_, _ = io.WriteString(w, `<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials>`+
			`<AccessKeyId>AKID</AccessKeyId><SecretAccessKey>s</SecretAccessKey><SessionToken>t</SessionToken>`+
			`<Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`)
	}
}
