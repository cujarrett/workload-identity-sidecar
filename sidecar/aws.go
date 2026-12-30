package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

const (
	// STS sessions last 1 hour.
	awsRefreshInterval = 50 * time.Minute
	// A credentials file already written stays valid for up to an hour, so back off.
	awsRetryInterval = 30 * time.Second
	// A new IAM role is often refused for a few seconds, and the app waits on the file.
	awsFirstRetryInterval = 2 * time.Second
)

// awsBinding is a folder and the profile name its credentials go under.
// AWS_BINDINGS folders hold role-arn. KEY_BINDINGS folders hold a key and an endpoint.
type awsBinding struct {
	dir     string
	profile string
}

// assumeRoleAPI is the one STS call this loop makes, so tests can fake it.
type assumeRoleAPI interface {
	AssumeRoleWithWebIdentity(ctx context.Context, in *sts.AssumeRoleWithWebIdentityInput, opts ...func(*sts.Options)) (*sts.AssumeRoleWithWebIdentityOutput, error)
}

type awsLoop struct {
	bindings []awsBinding
	// keyBindings are in-cluster services that speak an AWS API and issue their own keys.
	keyBindings []awsBinding
	credsFile   string
	audience    string
	sts         assumeRoleAPI
	fetchSVID   svidFetcher
	logger      *slog.Logger
}

func newAWSLoop(pairs, keyPairs string, logger *slog.Logger, fetchSVID svidFetcher) *awsLoop {
	// Regional, not the global endpoint. The mesh egress allowlist only permits this host.
	endpoint := envOr("STS_ENDPOINT", "https://sts.us-east-1.amazonaws.com")
	// AssumeRoleWithWebIdentity is unsigned. The token is the proof, so no credentials are needed.
	client := sts.New(sts.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(endpoint),
		Credentials:  aws.AnonymousCredentials{},
	})
	return &awsLoop{
		bindings:    parseAWSBindings(pairs),
		keyBindings: parseAWSBindings(keyPairs),
		credsFile:   os.Getenv("CREDS_FILE"),
		// Must match a client ID on the AWS identity provider, or STS refuses the token.
		audience:  envOr("STS_AUDIENCE", "sts.amazonaws.com"),
		sts:       client,
		fetchSVID: fetchSVID,
		logger:    logger,
	}
}

// parseAWSBindings reads AWS_BINDINGS, such as "/bindings/nosql:nosql,/bindings/s3:s3".
func parseAWSBindings(pairs string) []awsBinding {
	var bindings []awsBinding
	for _, pair := range strings.Split(pairs, ",") {
		dir, profile, ok := strings.Cut(strings.TrimSpace(pair), ":")
		if !ok || dir == "" || profile == "" {
			continue
		}
		bindings = append(bindings, awsBinding{dir: dir, profile: profile})
	}
	return bindings
}

func (l *awsLoop) run(ctx context.Context) error {
	for {
		wait := awsRefreshInterval
		if err := l.refresh(ctx); err != nil {
			l.logger.Warn("AWS credentials not refreshed, keeping the previous file", "error", err)
			wait = awsFirstRetryInterval
			if info, statErr := os.Stat(l.credsFile); statErr == nil && info.Size() > 0 {
				wait = awsRetryInterval
			}
		}
		if !sleep(ctx, wait) {
			return ctx.Err()
		}
	}
}

// refresh writes one profile per binding.
// It writes the files only when every binding succeeds, so the app never sees a partial set.
func (l *awsLoop) refresh(ctx context.Context) error {
	var creds, config strings.Builder
	if len(l.bindings) > 0 {
		if err := l.assumeRoles(ctx, &creds); err != nil {
			return err
		}
	}
	for _, b := range l.keyBindings {
		if err := addKeyProfile(b, &creds, &config); err != nil {
			return fmt.Errorf("binding %s not ready: %w", b.profile, err)
		}
	}

	// The endpoint goes first. An app that found a key without one would call AWS with it.
	if len(l.keyBindings) > 0 {
		if err := writeFile(filepath.Join(filepath.Dir(l.credsFile), "config"), config.String(), 0o600); err != nil {
			return err
		}
	}
	if err := writeFile(l.credsFile, creds.String(), 0o600); err != nil {
		return err
	}
	l.logger.Info("AWS credentials file updated", "path", l.credsFile)
	return nil
}

// assumeRoles trades one JWT-SVID for STS credentials per binding.
func (l *awsLoop) assumeRoles(ctx context.Context, creds *strings.Builder) error {
	token, err := l.fetchSVID(ctx, l.audience)
	if err != nil {
		return err
	}
	for _, b := range l.bindings {
		roleARN, err := readFile(b.dir, "role-arn")
		if err != nil {
			return fmt.Errorf("binding %s not ready: %w", b.profile, err)
		}

		out, err := l.sts.AssumeRoleWithWebIdentity(ctx, &sts.AssumeRoleWithWebIdentityInput{
			RoleArn:          aws.String(roleARN),
			RoleSessionName:  aws.String(b.profile),
			WebIdentityToken: aws.String(token),
			DurationSeconds:  aws.Int32(3600),
		})
		if err != nil {
			// The role name only. The full ARN holds the account ID, and these logs ship to Loki.
			return fmt.Errorf("STS refused profile %s (role %s): %s", b.profile, path.Base(roleARN), errorCode(err))
		}
		if out.Credentials == nil {
			return fmt.Errorf("STS returned no credentials for profile %s", b.profile)
		}
		writeProfile(creds, b.profile, out)
	}
	return nil
}

// addKeyProfile copies a service's own key into a profile, with the endpoint that accepts it.
// The endpoint goes in the config file, the only place every AWS SDK reads one from.
func addKeyProfile(b awsBinding, creds, config *strings.Builder) error {
	keyID, err := readFile(b.dir, "access-key-id")
	if err != nil {
		return err
	}
	secret, err := readFile(b.dir, "secret-access-key")
	if err != nil {
		return err
	}
	endpoint, err := readFile(b.dir, "endpoint")
	if err != nil {
		return err
	}
	// A line break would let one value add settings of its own to the file.
	if strings.ContainsAny(keyID+secret+endpoint, "\r\n") {
		return errors.New("a key or endpoint holds a line break")
	}
	fmt.Fprintf(creds, "[%s]\naws_access_key_id = %s\naws_secret_access_key = %s\n\n", b.profile, keyID, secret)
	fmt.Fprintf(config, "[profile %s]\nendpoint_url = %s\n\n", b.profile, endpoint)
	return nil
}

func writeProfile(file *strings.Builder, profile string, out *sts.AssumeRoleWithWebIdentityOutput) {
	fmt.Fprintf(file, "[%s]\n", profile)
	fmt.Fprintf(file, "aws_access_key_id = %s\n", aws.ToString(out.Credentials.AccessKeyId))
	fmt.Fprintf(file, "aws_secret_access_key = %s\n", aws.ToString(out.Credentials.SecretAccessKey))
	fmt.Fprintf(file, "aws_session_token = %s\n\n", aws.ToString(out.Credentials.SessionToken))
}

// errorCode keeps only the error code. The full message can echo the token back.
func errorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return "request failed"
}
