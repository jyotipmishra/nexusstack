// Package e2e drives NexusStack with the official AWS SDK and the real binaries.
package e2e

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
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

func startBinary(t *testing.T, dataDir string) *process {
	t.Helper()
	cmd := exec.Command(filepath.Join(binDir, "nexus"), "up")
	cmd.Env = append(os.Environ(), "NEXUS_DATA_DIR="+dataDir, "NEXUS_DATA_PORT=0", "NEXUS_ADMIN_PORT=0", "GOCOVERDIR="+goCoverDir(t))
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
