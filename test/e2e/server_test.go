package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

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
