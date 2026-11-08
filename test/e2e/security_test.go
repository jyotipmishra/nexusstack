package e2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

// TestRealClientOverTLS trusts the local CA as a user would, by asking the running instance
// for it, and checks the connection with the real SDK.
func TestRealClientOverTLS(t *testing.T) {
	dir, ctx := t.TempDir(), context.Background()
	p := startBinary(t, dir, "NEXUS_TLS=on")
	defer stop(t, p)
	addr := strings.TrimPrefix(p.data, "http://")

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(nexusOutput(t, dir, p.adminPort, "ca"))) {
		t.Fatal("nexus ca didn't print a certificate")
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "https://localhost:" + port
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}
	defer transport.CloseIdleConnections()
	c := sqs.New(sqs.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
		HTTPClient:   &http.Client{Transport: transport},
	})
	q, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("secure")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(*q.QueueUrl, "https://") {
		t.Fatalf("the queue URL would send clients back to plain HTTP: %s", *q.QueueUrl)
	}
	if _, err := c.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: q.QueueUrl, MessageBody: aws.String("over tls")}); err != nil {
		t.Fatal(err)
	}

	// A client that hasn't trusted the CA must refuse the connection.
	untrusting := &http.Client{Transport: &http.Transport{}}
	defer untrusting.CloseIdleConnections()
	if _, err := untrusting.Get(endpoint); err == nil {
		t.Fatal("a client that doesn't trust the CA connected anyway")
	}
}

// TestSignaturesAreEnforcedForRealClients uses the real SDK, so it checks NexusStack against
// what real clients send, rather than against its own idea of a signature.
func TestSignaturesAreEnforcedForRealClients(t *testing.T) {
	p, ctx := startBinary(t, t.TempDir(), "NEXUS_AWS_CREDENTIALS=AKIDREAL:rightsecret"), context.Background()
	defer stop(t, p)
	withCredentials := func(key, secret string) *sqs.Client {
		return sqs.New(sqs.Options{
			Region:       "us-east-1",
			BaseEndpoint: aws.String(p.data),
			Credentials:  credentials.NewStaticCredentialsProvider(key, secret, ""),
			Retryer:      aws.NopRetryer{},
		})
	}
	good := withCredentials("AKIDREAL", "rightsecret")
	assumed, err := stsClient(p.data, credentials.NewStaticCredentialsProvider("AKIDREAL", "rightsecret", "")).AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn: aws.String("arn:aws:iam::222222222222:role/Deployer"), RoleSessionName: aws.String("signed"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqsWith(p.data, issuedCreds(assumed.Credentials)).ListQueues(ctx, &sqs.ListQueuesInput{}); err != nil {
		t.Fatalf("correctly signed role credentials were refused: %v", err)
	}
	tampered := credentials.NewStaticCredentialsProvider(*assumed.Credentials.AccessKeyId, "wrong-secret", *assumed.Credentials.SessionToken)
	if _, err := sqsWith(p.data, tampered).ListQueues(ctx, &sqs.ListQueuesInput{}); err == nil {
		t.Fatal("role credentials with the wrong secret were accepted")
	}
	q, err := good.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("signed")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := good.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: q.QueueUrl, MessageBody: aws.String("hello")}); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		client *sqs.Client
		want   string
	}{
		"wrong secret": {withCredentials("AKIDREAL", "wrongsecret"), "SignatureDoesNotMatch"},
		"unknown key":  {withCredentials("AKIDOTHER", "rightsecret"), "InvalidClientTokenId"},
	} {
		_, err := tc.client.ListQueues(ctx, &sqs.ListQueuesInput{})
		var api smithy.APIError
		if !errors.As(err, &api) || api.ErrorCode() != tc.want {
			t.Errorf("%s: err = %v, want %s", name, err, tc.want)
		}
	}
}

func TestAdminStatusNeedsTheToken(t *testing.T) {
	dir := t.TempDir()
	p := startBinary(t, dir)
	defer stop(t, p)
	if out := nexusOutput(t, dir, p.adminPort, "status"); !strings.Contains(out, `"sqs"`) {
		t.Fatalf("status: %s", out)
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get("http://127.0.0.1:" + p.adminPort + "/api/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a token: %d", resp.StatusCode)
	}
	info, err := os.Stat(filepath.Join(dir, "admin-token"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v, %v", info.Mode().Perm(), err)
	}
}
