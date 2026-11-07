// Package e2e drives NexusStack with the official AWS SDK and the real binaries.
package e2e

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"

	"github.com/jyotipmishra/nexusstack/internal/nexustest"
)

var (
	binDir   string
	coverDir string
)

// TestMain builds the real binaries once. With NEXUS_E2E_COVERDIR set, they're instrumented
// so that what they execute counts toward the coverage gate.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "nexus-e2e-")
	if err != nil {
		panic(err)
	}
	binDir = dir
	coverDir = os.Getenv("NEXUS_E2E_COVERDIR")
	args := []string{"build", "-o", dir + "/"}
	if coverDir != "" {
		args = append(args, "-cover", "-covermode=atomic", "-coverpkg=github.com/jyotipmishra/nexusstack/...")
	}
	args = append(args, "github.com/jyotipmishra/nexusstack/cmd/...")
	if out, err := exec.Command("go", args...).CombinedOutput(); err != nil {
		panic(fmt.Sprintf("build failed: %v\n%s", err, out))
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func client(endpoint string) *sqs.Client {
	return sqs.New(sqs.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
}

func TestSDKRoundTrip(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := client(nx.Endpoint), context.Background()

	created, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{
		QueueName:  aws.String("orders"),
		Attributes: map[string]string{"VisibilityTimeout": "30"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The SDK verifies this response's MD5 itself, so a wrong checksum fails here.
	sent, err := c.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: created.QueueUrl, MessageBody: aws.String(`{"id":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: created.QueueUrl})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 1 || *got.Messages[0].Body != `{"id":1}` || *got.Messages[0].MessageId != *sent.MessageId {
		t.Fatalf("received %+v", got.Messages)
	}

	// The fake clock proves the visibility timeout without a 30-second sleep.
	hidden, err := c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: created.QueueUrl})
	if err != nil || len(hidden.Messages) != 0 {
		t.Fatalf("while hidden: %+v, %v", hidden, err)
	}
	nx.Clock.Advance(31 * time.Second)
	again, err := c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: created.QueueUrl})
	if err != nil || len(again.Messages) != 1 {
		t.Fatalf("after the timeout: %+v, %v", again, err)
	}
	if _, err := c.DeleteMessage(ctx, &sqs.DeleteMessageInput{QueueUrl: created.QueueUrl, ReceiptHandle: again.Messages[0].ReceiptHandle}); err != nil {
		t.Fatal(err)
	}
	nx.Clock.Advance(time.Hour)
	gone, err := c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: created.QueueUrl})
	if err != nil || len(gone.Messages) != 0 {
		t.Fatalf("after delete: %+v, %v", gone, err)
	}

	listed, err := c.ListQueues(ctx, &sqs.ListQueuesInput{})
	if err != nil || len(listed.QueueUrls) != 1 {
		t.Fatalf("list: %+v, %v", listed, err)
	}
	byName, err := c.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String("orders")})
	if err != nil || *byName.QueueUrl != *created.QueueUrl {
		t.Fatalf("get url: %+v, %v", byName, err)
	}
	if _, err := c.PurgeQueue(ctx, &sqs.PurgeQueueInput{QueueUrl: created.QueueUrl}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: created.QueueUrl}); err != nil {
		t.Fatal(err)
	}
}

func TestSDKLongPollAndRetention(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := client(nx.Endpoint), context.Background()
	q, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{
		QueueName:  aws.String("waiting"),
		Attributes: map[string]string{"MessageRetentionPeriod": "60"},
	})
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan *sqs.ReceiveMessageOutput, 1)
	go func() {
		out, err := c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: q.QueueUrl, WaitTimeSeconds: 20})
		if err != nil {
			t.Error(err)
		}
		received <- out
	}()
	time.Sleep(50 * time.Millisecond) // Gives the long poll time to begin waiting.
	if _, err := c.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: q.QueueUrl, MessageBody: aws.String("woke you")}); err != nil {
		t.Fatal(err)
	}
	select {
	case out := <-received:
		if out == nil || len(out.Messages) != 1 || *out.Messages[0].Body != "woke you" {
			t.Fatalf("%+v", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the long poll didn't return when a message arrived")
	}

	if _, err := c.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: q.QueueUrl, MessageBody: aws.String("expires")}); err != nil {
		t.Fatal(err)
	}
	nx.Clock.Advance(time.Minute)
	gone, err := c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: q.QueueUrl})
	if err != nil || len(gone.Messages) != 0 {
		t.Fatalf("after retention: %+v, %v", gone, err)
	}
}

// TestShutdownDoesNotWaitForLongPolls checks that a 20-second long poll doesn't hold up a
// graceful stop of the real binary.
func TestShutdownDoesNotWaitForLongPolls(t *testing.T) {
	p, ctx := startBinary(t, t.TempDir()), context.Background()
	c := client(p.data)
	q, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("q")})
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{})
	go func() {
		_, _ = c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: q.QueueUrl, WaitTimeSeconds: 20})
		close(finished)
	}()
	time.Sleep(200 * time.Millisecond) // Gives the long poll time to begin waiting.
	began := time.Now()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Wait(); err != nil {
		t.Fatalf("graceful stop returned %v", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("shutdown took %v", took)
	}
	<-finished
}

// nexusOutput runs a nexus command against a data directory and returns what it printed.
func nexusOutput(t *testing.T, dataDir, adminPort string, args ...string) string {
	t.Helper()
	cmd := exec.Command(filepath.Join(binDir, "nexus"), args...)
	cmd.Env = append(os.Environ(), "NEXUS_DATA_DIR="+dataDir, "NEXUS_ADMIN_PORT="+adminPort, "GOCOVERDIR="+goCoverDir(t))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("nexus %v: %v", args, err)
	}
	return string(out)
}

func stop(t *testing.T, p *process) {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Wait(); err != nil {
		t.Fatalf("graceful stop returned %v", err)
	}
}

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

func stsClient(endpoint string, creds aws.CredentialsProvider) *sts.Client {
	return sts.New(sts.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), Credentials: creds, Retryer: aws.NopRetryer{}})
}

func sqsWith(endpoint string, creds aws.CredentialsProvider) *sqs.Client {
	return sqs.New(sqs.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), Credentials: creds, Retryer: aws.NopRetryer{}})
}

func issuedCreds(c *ststypes.Credentials) aws.CredentialsProvider {
	return credentials.NewStaticCredentialsProvider(*c.AccessKeyId, *c.SecretAccessKey, *c.SessionToken)
}

// TestSDKAssumeRoleActsInTheRolesAccount checks that credentials from AssumeRole work across
// services, and act in the role's account: they don't see the caller's queues.
func TestSDKAssumeRoleActsInTheRolesAccount(t *testing.T) {
	nx := nexustest.Start(t)
	ctx, rootCreds := context.Background(), credentials.NewStaticCredentialsProvider("test", "test", "")
	who, err := stsClient(nx.Endpoint, rootCreds).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		t.Fatal(err)
	}
	if *who.Account != "000000000000" || *who.Arn != "arn:aws:iam::000000000000:root" {
		t.Fatalf("%s %s", *who.Account, *who.Arn)
	}
	if _, err := sqsWith(nx.Endpoint, rootCreds).CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("in-home-account")}); err != nil {
		t.Fatal(err)
	}

	out, err := stsClient(nx.Endpoint, rootCreds).AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn: aws.String("arn:aws:iam::222222222222:role/Deployer"), RoleSessionName: aws.String("pipeline"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if *out.AssumedRoleUser.Arn != "arn:aws:sts::222222222222:assumed-role/Deployer/pipeline" || out.Credentials.Expiration == nil {
		t.Fatalf("%+v", out.AssumedRoleUser)
	}
	role := issuedCreds(out.Credentials)
	who, err = stsClient(nx.Endpoint, role).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		t.Fatal(err)
	}
	if *who.Account != "222222222222" || *who.Arn != *out.AssumedRoleUser.Arn {
		t.Fatalf("%s %s", *who.Account, *who.Arn)
	}
	listed, err := sqsWith(nx.Endpoint, role).ListQueues(ctx, &sqs.ListQueuesInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.QueueUrls) != 0 {
		t.Fatalf("the role's account sees the caller's queues: %v", listed.QueueUrls)
	}
	created, err := sqsWith(nx.Endpoint, role).CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("in-role-account")})
	if err != nil || !strings.Contains(*created.QueueUrl, "/222222222222/") {
		t.Fatalf("%+v, %v", created, err)
	}
}

// TestSDKSessionTokensExpire checks that issued credentials stop working on time, and that the
// SDKs see the same error codes as on AWS.
func TestSDKSessionTokensExpire(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	out, err := stsClient(nx.Endpoint, credentials.NewStaticCredentialsProvider("test", "test", "")).GetSessionToken(ctx, &sts.GetSessionTokenInput{DurationSeconds: aws.Int32(900)})
	if err != nil {
		t.Fatal(err)
	}
	session := issuedCreds(out.Credentials)
	if _, err := sqsWith(nx.Endpoint, session).ListQueues(ctx, &sqs.ListQueuesInput{}); err != nil {
		t.Fatalf("fresh credentials were refused: %v", err)
	}
	wrongToken := credentials.NewStaticCredentialsProvider(*out.Credentials.AccessKeyId, *out.Credentials.SecretAccessKey, "forged")
	_, err = sqsWith(nx.Endpoint, wrongToken).ListQueues(ctx, &sqs.ListQueuesInput{})
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "InvalidClientTokenId" {
		t.Fatalf("a forged token: %v", err)
	}
	nx.Clock.Advance(15 * time.Minute)
	for name, call := range map[string]func() error{
		"SQS, a JSON service": func() error {
			_, err := sqsWith(nx.Endpoint, session).ListQueues(ctx, &sqs.ListQueuesInput{})
			return err
		},
		"STS, a query service": func() error {
			_, err := stsClient(nx.Endpoint, session).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
			return err
		},
	} {
		err := call()
		if !errors.As(err, &api) || api.ErrorCode() != "ExpiredToken" {
			t.Errorf("%s: err = %v, want ExpiredToken", name, err)
		}
	}
}

func iamClient(endpoint string) *iam.Client {
	return iam.New(iam.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), Retryer: aws.NopRetryer{}})
}

const (
	lambdaTrust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	readObjects = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::bucket/*"}]}`
)

// TestSDKIAMRolesAndPolicies drives roles and policies through the real SDK, which decodes the
// XML independently of this project.
func TestSDKIAMRolesAndPolicies(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := iamClient(nx.Endpoint), context.Background()
	created, err := c.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("Worker"), AssumeRolePolicyDocument: aws.String(lambdaTrust), Path: aws.String("/app/")})
	if err != nil {
		t.Fatal(err)
	}
	if *created.Role.Arn != "arn:aws:iam::000000000000:role/app/Worker" || created.Role.CreateDate == nil {
		t.Fatalf("%+v", created.Role)
	}
	got, err := c.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String("Worker")})
	if err != nil {
		t.Fatal(err)
	}
	if doc, _ := url.QueryUnescape(*got.Role.AssumeRolePolicyDocument); doc != lambdaTrust {
		t.Fatalf("trust document = %q", *got.Role.AssumeRolePolicyDocument)
	}
	if _, err := c.UpdateAssumeRolePolicy(ctx, &iam.UpdateAssumeRolePolicyInput{RoleName: aws.String("Worker"), PolicyDocument: aws.String(lambdaTrust)}); err != nil {
		t.Fatal(err)
	}
	roles, err := c.ListRoles(ctx, &iam.ListRolesInput{})
	if err != nil || len(roles.Roles) != 1 {
		t.Fatalf("%+v, %v", roles, err)
	}

	p, err := c.CreatePolicy(ctx, &iam.CreatePolicyInput{PolicyName: aws.String("ReadObjects"), PolicyDocument: aws.String(readObjects)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: p.Policy.Arn}); err != nil {
		t.Fatal(err)
	}
	version, err := c.GetPolicyVersion(ctx, &iam.GetPolicyVersionInput{PolicyArn: p.Policy.Arn, VersionId: aws.String("v1")})
	if err != nil || version.PolicyVersion.Document == nil {
		t.Fatalf("%+v, %v", version, err)
	}
	if listed, err := c.ListPolicies(ctx, &iam.ListPoliciesInput{}); err != nil || len(listed.Policies) != 1 {
		t.Fatalf("%+v, %v", listed, err)
	}
	if _, err := c.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{RoleName: aws.String("Worker"), PolicyArn: p.Policy.Arn}); err != nil {
		t.Fatal(err)
	}
	attached, err := c.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String("Worker")})
	if err != nil || len(attached.AttachedPolicies) != 1 || *attached.AttachedPolicies[0].PolicyName != "ReadObjects" {
		t.Fatalf("%+v, %v", attached, err)
	}
	if _, err := c.PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: aws.String("Worker"), PolicyName: aws.String("inline"), PolicyDocument: aws.String(readObjects)}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetRolePolicy(ctx, &iam.GetRolePolicyInput{RoleName: aws.String("Worker"), PolicyName: aws.String("inline")}); err != nil {
		t.Fatal(err)
	}
	if names, err := c.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{RoleName: aws.String("Worker")}); err != nil || len(names.PolicyNames) != 1 {
		t.Fatalf("%+v, %v", names, err)
	}

	// Deleting in the wrong order fails the way it does on AWS.
	_, err = c.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String("Worker")})
	var conflict *iamtypes.DeleteConflictException
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want a typed DeleteConflictException", err)
	}
	if _, err := c.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String("Worker"), PolicyName: aws.String("inline")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String("Worker"), PolicyArn: p.Policy.Arn}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: p.Policy.Arn}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String("Worker")}); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String("Worker")})
	var missing *iamtypes.NoSuchEntityException
	if !errors.As(err, &missing) {
		t.Fatalf("err = %v, want a typed NoSuchEntityException", err)
	}
	_, err = c.CreatePolicy(ctx, &iam.CreatePolicyInput{PolicyName: aws.String("Bad"), PolicyDocument: aws.String(`{"Statement":{"Effect":"Maybe"}}`)})
	var malformed *iamtypes.MalformedPolicyDocumentException
	if !errors.As(err, &malformed) {
		t.Fatalf("err = %v, want a typed MalformedPolicyDocumentException", err)
	}
}

func TestSDKIAMUsersAndKeys(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := iamClient(nx.Endpoint), context.Background()
	if _, err := c.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String("alice")}); err != nil {
		t.Fatal(err)
	}
	if u, err := c.GetUser(ctx, &iam.GetUserInput{UserName: aws.String("alice")}); err != nil || *u.User.Arn != "arn:aws:iam::000000000000:user/alice" {
		t.Fatalf("%+v, %v", u, err)
	}
	if listed, err := c.ListUsers(ctx, &iam.ListUsersInput{}); err != nil || len(listed.Users) != 1 {
		t.Fatalf("%+v, %v", listed, err)
	}
	key, err := c.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String("alice")})
	if err != nil || !strings.HasPrefix(*key.AccessKey.AccessKeyId, "AKIA") || len(*key.AccessKey.SecretAccessKey) != 40 {
		t.Fatalf("%+v, %v", key, err)
	}
	if keys, err := c.ListAccessKeys(ctx, &iam.ListAccessKeysInput{UserName: aws.String("alice")}); err != nil || len(keys.AccessKeyMetadata) != 1 {
		t.Fatalf("%+v, %v", keys, err)
	}
	if _, err := c.AttachUserPolicy(ctx, &iam.AttachUserPolicyInput{UserName: aws.String("alice"), PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess")}); err != nil {
		t.Fatal(err)
	}
	if attached, err := c.ListAttachedUserPolicies(ctx, &iam.ListAttachedUserPoliciesInput{UserName: aws.String("alice")}); err != nil || len(attached.AttachedPolicies) != 1 {
		t.Fatalf("%+v, %v", attached, err)
	}
	if _, err := c.DetachUserPolicy(ctx, &iam.DetachUserPolicyInput{UserName: aws.String("alice"), PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{UserName: aws.String("alice"), AccessKeyId: key.AccessKey.AccessKeyId}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String("alice")}); err != nil {
		t.Fatal(err)
	}
}

func TestSDKSeesTypedErrors(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := client(nx.Endpoint), context.Background()
	_, err := c.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String("missing")})
	var missing *types.QueueDoesNotExist
	if !errors.As(err, &missing) {
		t.Fatalf("err = %v, want a typed QueueDoesNotExist", err)
	}
}

func TestUnimplementedOperationFailsClearly(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := client(nx.Endpoint), context.Background()
	_, err := c.ListQueueTags(ctx, &sqs.ListQueueTagsInput{QueueUrl: aws.String(nx.Endpoint + "/0/q")})
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "NotImplemented" || !strings.Contains(api.ErrorMessage(), "isn't implemented in NexusStack") {
		t.Fatalf("err = %v", err)
	}
}

// process is a running nexus binary.
type process struct {
	cmd       *exec.Cmd
	data      string
	adminPort string
}

func startBinary(t *testing.T, dataDir string, extraEnv ...string) *process {
	t.Helper()
	cmd := exec.Command(filepath.Join(binDir, "nexus"), "up")
	cmd.Env = append(os.Environ(), "NEXUS_DATA_DIR="+dataDir, "NEXUS_DATA_PORT=0", "NEXUS_ADMIN_PORT=0", "GOCOVERDIR="+goCoverDir(t))
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	p := &process{cmd: cmd}
	sc := bufio.NewScanner(out)
	deadline := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
	defer deadline.Stop()
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "Cloud APIs: "); ok {
			p.data = "http://" + v
		}
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "Admin API:  "); ok {
			_, port, err := net.SplitHostPort(v)
			if err != nil {
				t.Fatal(err)
			}
			p.adminPort = port
			return p
		}
	}
	t.Fatal("nexus exited before it was ready")
	return nil
}

// goCoverDir returns where instrumented binaries write. Go requires a value, so it uses a
// throwaway directory when coverage isn't being collected.
func goCoverDir(t *testing.T) string {
	if coverDir != "" {
		return coverDir
	}
	return t.TempDir()
}

func TestBinaryKeepsStateAcrossGracefulRestart(t *testing.T) {
	dir, ctx := t.TempDir(), context.Background()
	first := startBinary(t, dir)
	c := client(first.data)
	q, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("kept")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: q.QueueUrl, MessageBody: aws.String("still here")}); err != nil {
		t.Fatal(err)
	}

	health := exec.Command(filepath.Join(binDir, "nexus"), "healthcheck")
	health.Env = append(os.Environ(), "NEXUS_ADMIN_PORT="+first.adminPort, "GOCOVERDIR="+goCoverDir(t))
	if out, err := health.CombinedOutput(); err != nil {
		t.Fatalf("healthcheck: %v: %s", err, out)
	}

	if err := first.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := first.cmd.Wait(); err != nil {
		t.Fatalf("graceful stop returned %v", err)
	}

	second := startBinary(t, dir)
	got, err := client(second.data).ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: aws.String(second.data + "/000000000000/kept")})
	if err != nil || len(got.Messages) != 1 || *got.Messages[0].Body != "still here" {
		t.Fatalf("after restart: %+v, %v", got, err)
	}
	if err := second.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
}

// TestAcknowledgedMessagesSurviveACrash kills the process with no warning, repeatedly,
// and checks that every message the client saw acknowledged is still there afterwards.
func TestAcknowledgedMessagesSurviveACrash(t *testing.T) {
	dir, ctx := t.TempDir(), context.Background()
	acknowledged := 0
	for round := range 5 {
		p := startBinary(t, dir)
		c := client(p.data)
		q, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("crash")})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 20 {
			if _, err := c.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: q.QueueUrl, MessageBody: aws.String(fmt.Sprintf("%d-%d", round, i))}); err != nil {
				t.Fatal(err)
			}
			acknowledged++
		}
		if err := p.cmd.Process.Kill(); err != nil { // SIGKILL: no cleanup runs.
			t.Fatal(err)
		}
		_ = p.cmd.Wait()
	}

	p := startBinary(t, dir)
	c := client(p.data)
	url := aws.String(p.data + "/000000000000/crash")
	seen := map[string]bool{}
	for {
		got, err := c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: url, MaxNumberOfMessages: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Messages) == 0 {
			break
		}
		for _, m := range got.Messages {
			seen[*m.Body] = true
		}
	}
	if len(seen) != acknowledged {
		t.Fatalf("recovered %d messages, but %d were acknowledged", len(seen), acknowledged)
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
}

func TestToolBinariesRun(t *testing.T) {
	for _, tc := range []struct {
		bin  string
		args []string
		code int
	}{
		{"nexus", []string{"version"}, 0},
		{"nexus", []string{"not-a-command"}, 2},
		{"nexus-codegen", nil, 2},
		{"covergate", nil, 2},
		{"nexus-dev", nil, 2},
	} {
		cmd := exec.Command(filepath.Join(binDir, tc.bin), tc.args...)
		cmd.Env = append(os.Environ(), "GOCOVERDIR="+goCoverDir(t))
		err := cmd.Run()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		if code != tc.code {
			t.Errorf("%s %v: exit %d, want %d", tc.bin, tc.args, code, tc.code)
		}
	}
}
