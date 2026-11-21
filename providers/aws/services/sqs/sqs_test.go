package sqs

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

type env struct {
	s     *Service
	clock *clock.Fake
	sched *scheduler.Scheduler
	ctx   context.Context
}

func principal(account, region string) kernel.Principal {
	return kernel.Principal{Scope: kernel.Scope{Provider: "aws", Path: []kernel.ScopeSegment{{Key: "account", Value: account}, {Key: "region", Value: region}}}}
}

func start(t testing.TB, dir string) *env {
	t.Helper()
	m := store.New(dir, store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	fake := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := New()
	sched := scheduler.New(scheduler.DefaultOptions(fake))
	if err := s.Start(context.Background(), kernel.Kernel{Store: m, Clock: fake, Scheduler: sched}); err != nil {
		t.Fatal(err)
	}
	ctx := kernel.WithPrincipal(callContext(t), principal("111", "us-east-1"))
	return &env{s: s, clock: fake, sched: sched, ctx: context.WithValue(ctx, baseURLKey{}, "http://localhost:4750")}
}

// callContext ends after a few seconds of real time, so a receive that never returns fails
// its test quickly rather than holding up the whole run.
func callContext(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func newEnv(t testing.TB) *env {
	t.Helper()
	return start(t, t.TempDir())
}

func (e *env) create(t testing.TB, name string, attrs map[string]string) string {
	t.Helper()
	out, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: name, Attributes: attrs})
	if err != nil {
		t.Fatal(err)
	}
	return out.QueueUrl
}

func (e *env) send(t testing.TB, url, body string) {
	t.Helper()
	if _, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: body}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) receive(t testing.TB, url string, n int32) []gen.Message {
	t.Helper()
	out, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, MaxNumberOfMessages: &n})
	if err != nil {
		t.Fatal(err)
	}
	return out.Messages
}

func ptr[T any](v T) *T { return &v }

func wantType(t *testing.T, err error, want string) {
	t.Helper()
	var e *awsjson.Error
	if !errors.As(err, &e) || !strings.HasSuffix(e.Type, want) {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

func TestCreateQueueIsIdempotent(t *testing.T) {
	e := newEnv(t)
	attrs := map[string]string{"VisibilityTimeout": "45", "DelaySeconds": "2"}
	first := e.create(t, "q", attrs)
	if want := "http://localhost:4750/111/q"; first != want {
		t.Fatalf("url = %q, want %q", first, want)
	}
	if again := e.create(t, "q", attrs); again != first {
		t.Fatalf("second create = %q", again)
	}
}

func TestCreateQueueRejectsDifferentAttributes(t *testing.T) {
	e := newEnv(t)
	e.create(t, "q", nil)
	for _, attrs := range []map[string]string{{"VisibilityTimeout": "45"}, {"DelaySeconds": "9"}, {"MessageRetentionPeriod": "100"}, {"ReceiveMessageWaitTimeSeconds": "5"}} {
		_, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "q", Attributes: attrs})
		wantType(t, err, "QueueNameExists")
	}
}

func TestCreateQueueValidation(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		name, want string
		attrs      map[string]string
	}{
		{"a.fifo", "InvalidParameterValue", nil},
		{"a", "InvalidParameterValue", map[string]string{"FifoQueue": "true"}},
		{strings.Repeat("x", 76) + ".fifo", "InvalidParameterValue", map[string]string{"FifoQueue": "true"}},
		{"a.fifo", "InvalidAttributeValue", map[string]string{"FifoQueue": "yes"}},
		{"a.fifo", "InvalidAttributeValue", map[string]string{"FifoQueue": "true", "ContentBasedDeduplication": "maybe"}},
		{"a.fifo", "InvalidAttributeValue", map[string]string{"FifoQueue": "true", "DeduplicationScope": "global"}},
		{"a.fifo", "InvalidAttributeValue", map[string]string{"FifoQueue": "true", "FifoThroughputLimit": "unlimited"}},
		{"q", "InvalidAttributeName", map[string]string{"ContentBasedDeduplication": "true"}},
		{"bad name", "InvalidParameterValue", nil},
		{strings.Repeat("x", 81), "InvalidParameterValue", nil},
		{"q", "InvalidAttributeValue", map[string]string{"VisibilityTimeout": "soon"}},
		{"q", "InvalidAttributeValue", map[string]string{"VisibilityTimeout": "43201"}},
		{"q", "InvalidAttributeValue", map[string]string{"DelaySeconds": "901"}},
		{"q", "InvalidAttributeValue", map[string]string{"DelaySeconds": "-1"}},
		{"q", "InvalidAttributeValue", map[string]string{"MessageRetentionPeriod": "59"}},
		{"q", "InvalidAttributeValue", map[string]string{"MessageRetentionPeriod": "1209601"}},
		{"q", "InvalidAttributeValue", map[string]string{"ReceiveMessageWaitTimeSeconds": "21"}},
		{"q", "InvalidAttributeValue", map[string]string{"MaximumMessageSize": "1023"}},
		{"q", "InvalidAttributeValue", map[string]string{"MaximumMessageSize": "1048577"}},
		{"q", "InvalidAttributeValue", map[string]string{"KmsDataKeyReusePeriodSeconds": "59"}},
		{"q", "InvalidAttributeValue", map[string]string{"SqsManagedSseEnabled": "maybe"}},
		{"q", "InvalidAttributeValue", map[string]string{"KmsMasterKeyId": "alias/aws/sqs", "SqsManagedSseEnabled": "true"}},
		{"q", "InvalidAttributeValue", map[string]string{"Policy": "[]"}},
		{"q", "InvalidAttributeValue", map[string]string{"RedrivePolicy": "{}"}},
		{"q", "InvalidAttributeValue", map[string]string{"RedrivePolicy": "not json"}},
		{"q", "InvalidAttributeValue", map[string]string{"RedrivePolicy": `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:111:dlq","maxReceiveCount":0}`}},
		{"q", "InvalidAttributeValue", map[string]string{"RedrivePolicy": `{"deadLetterTargetArn":"nope","maxReceiveCount":5}`}},
		{"q", "InvalidAttributeValue", map[string]string{"RedrivePolicy": `{"deadLetterTargetArn":"arn:aws:sqs:eu-west-1:111:dlq","maxReceiveCount":5}`}},
		{"q", "InvalidAttributeValue", map[string]string{"RedrivePolicy": `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:222:dlq","maxReceiveCount":5}`}},
		{"q", "InvalidAttributeValue", map[string]string{"RedrivePolicy": `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:111:missing","maxReceiveCount":5}`}},
		{"q", "InvalidAttributeValue", map[string]string{"RedriveAllowPolicy": "not json"}},
		{"q", "InvalidAttributeValue", map[string]string{"RedriveAllowPolicy": `{"redrivePermission":"sometimes"}`}},
		{"q", "InvalidAttributeValue", map[string]string{"RedriveAllowPolicy": `{"redrivePermission":"allowAll","sourceQueueArns":["arn:aws:sqs:us-east-1:111:a"]}`}},
		{"q", "InvalidAttributeValue", map[string]string{"RedriveAllowPolicy": `{"redrivePermission":"byQueue"}`}},
		{"q", "InvalidAttributeValue", map[string]string{"RedriveAllowPolicy": `{"redrivePermission":"byQueue","sourceQueueArns":["bad"]}`}},
		{"q", "InvalidAttributeName", map[string]string{"Colour": "blue"}},
	} {
		_, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: tc.name, Attributes: tc.attrs})
		wantType(t, err, tc.want)
	}
}

func TestGetQueueUrl(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	out, err := e.s.GetQueueUrl(e.ctx, &gen.GetQueueUrlRequest{QueueName: "q"})
	if err != nil || out.QueueUrl != url {
		t.Fatalf("%+v, %v", out, err)
	}
	_, err = e.s.GetQueueUrl(e.ctx, &gen.GetQueueUrlRequest{QueueName: "missing"})
	wantType(t, err, "QueueDoesNotExist")
}

func TestQueuesAreIsolatedByRegionAndAccount(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	for _, p := range []kernel.Principal{principal("111", "eu-west-1"), principal("222", "us-east-1")} {
		other := kernel.WithPrincipal(e.ctx, p)
		_, err := e.s.SendMessage(other, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "x"})
		wantType(t, err, "QueueDoesNotExist")
	}
}

func TestListQueues(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"b1", "a2", "a1", "a3"} {
		e.create(t, name, nil)
	}
	all, err := e.s.ListQueues(e.ctx, &gen.ListQueuesRequest{})
	if err != nil || len(all.QueueUrls) != 4 || all.NextToken != "" {
		t.Fatalf("%+v, %v", all, err)
	}
	if !strings.HasSuffix(all.QueueUrls[0], "/a1") {
		t.Fatalf("not in name order: %v", all.QueueUrls)
	}
	page1, err := e.s.ListQueues(e.ctx, &gen.ListQueuesRequest{QueueNamePrefix: "a", MaxResults: ptr(int32(2))})
	if err != nil || len(page1.QueueUrls) != 2 || page1.NextToken != "a2" {
		t.Fatalf("%+v, %v", page1, err)
	}
	page2, err := e.s.ListQueues(e.ctx, &gen.ListQueuesRequest{QueueNamePrefix: "a", MaxResults: ptr(int32(2)), NextToken: page1.NextToken})
	if err != nil || len(page2.QueueUrls) != 1 || page2.NextToken != "" || !strings.HasSuffix(page2.QueueUrls[0], "/a3") {
		t.Fatalf("%+v, %v", page2, err)
	}
	for _, bad := range []int32{0, 1001} {
		_, err := e.s.ListQueues(e.ctx, &gen.ListQueuesRequest{MaxResults: ptr(bad)})
		wantType(t, err, "InvalidParameterValue")
	}
}

func TestListQueuesTruncatesWithoutTokenWhenUnpaged(t *testing.T) {
	e := newEnv(t)
	for i := range maxListResults + 1 {
		e.create(t, "q"+strconv.Itoa(i), nil)
	}
	out, err := e.s.ListQueues(e.ctx, &gen.ListQueuesRequest{})
	if err != nil || len(out.QueueUrls) != maxListResults || out.NextToken != "" {
		t.Fatalf("%d urls, token %q, %v", len(out.QueueUrls), out.NextToken, err)
	}
}

func TestDeleteQueueRemovesItsMessages(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	e.send(t, url, "x")
	if _, err := e.s.DeleteQueue(e.ctx, &gen.DeleteQueueRequest{QueueUrl: url}); err != nil {
		t.Fatal(err)
	}
	_, err := e.s.DeleteQueue(e.ctx, &gen.DeleteQueueRequest{QueueUrl: url})
	wantType(t, err, "QueueDoesNotExist")
	var n int
	if err := e.s.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("messages left = %d, %v", n, err)
	}
}

func TestPurgeQueue(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	e.send(t, url, "x")
	if _, err := e.s.PurgeQueue(e.ctx, &gen.PurgeQueueRequest{QueueUrl: url}); err != nil {
		t.Fatal(err)
	}
	if got := e.receive(t, url, 1); len(got) != 0 {
		t.Fatalf("after purge, received %v", got)
	}
	_, err := e.s.PurgeQueue(e.ctx, &gen.PurgeQueueRequest{QueueUrl: url + "x"})
	wantType(t, err, "QueueDoesNotExist")
}

func TestSendReturnsTheAWSChecksum(t *testing.T) {
	e := newEnv(t)
	out, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: e.create(t, "q", nil), MessageBody: "hello"})
	// The MD5 of "hello" is a fixed value, which AWS SDKs verify.
	if err != nil || out.MD5OfMessageBody != "5d41402abc4b2a76b9719d911017c592" || out.MessageId == "" {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestSendValidation(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	for _, tc := range []struct {
		in   gen.SendMessageRequest
		want string
	}{
		{gen.SendMessageRequest{QueueUrl: url}, "MissingParameter"},
		{gen.SendMessageRequest{QueueUrl: url, MessageBody: "x", MessageDeduplicationId: "d"}, "InvalidParameterValue"},
		{gen.SendMessageRequest{QueueUrl: url, MessageBody: "x", DelaySeconds: ptr(int32(901))}, "InvalidParameterValue"},
		{gen.SendMessageRequest{QueueUrl: url, MessageBody: "bell\x07"}, "InvalidMessageContents"},
		{gen.SendMessageRequest{QueueUrl: url, MessageBody: "bad\xff"}, "InvalidMessageContents"},
		{gen.SendMessageRequest{QueueUrl: url, MessageBody: "\ufffe"}, "InvalidMessageContents"},
		{gen.SendMessageRequest{QueueUrl: "http://bad host/q"}, "QueueDoesNotExist"},
		{gen.SendMessageRequest{QueueUrl: "http://[::1"}, "QueueDoesNotExist"},
	} {
		_, err := e.s.SendMessage(e.ctx, &tc.in)
		wantType(t, err, tc.want)
	}
}

func TestDelayHidesAMessageUntilItExpires(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", map[string]string{"DelaySeconds": "10"})
	e.send(t, url, "queue default")
	if _, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "own delay", DelaySeconds: ptr(int32(30))}); err != nil {
		t.Fatal(err)
	}
	if got := e.receive(t, url, 10); len(got) != 0 {
		t.Fatalf("received during delay: %v", got)
	}
	e.clock.Advance(10 * time.Second)
	if got := e.receive(t, url, 10); len(got) != 1 || got[0].Body != "queue default" {
		t.Fatalf("after queue delay: %v", got)
	}
	e.clock.Advance(20 * time.Second)
	if got := e.receive(t, url, 10); len(got) != 1 || got[0].Body != "own delay" {
		t.Fatalf("after own delay: %v", got)
	}
}

func TestVisibilityTimeoutRedeliversAnUndeletedMessage(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", map[string]string{"VisibilityTimeout": "30"})
	e.send(t, url, "x")
	first := e.receive(t, url, 1)
	if len(first) != 1 || first[0].Body != "x" {
		t.Fatalf("first receive: %v", first)
	}
	if got := e.receive(t, url, 1); len(got) != 0 {
		t.Fatalf("received while invisible: %v", got)
	}
	e.clock.Advance(30 * time.Second)
	second := e.receive(t, url, 1)
	if len(second) != 1 || second[0].ReceiptHandle == first[0].ReceiptHandle {
		t.Fatalf("second receive: %v", second)
	}
}

func TestReceiveVisibilityOverride(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	e.send(t, url, "x")
	in := &gen.ReceiveMessageRequest{QueueUrl: url, VisibilityTimeout: ptr(int32(5))}
	if out, err := e.s.ReceiveMessage(e.ctx, in); err != nil || len(out.Messages) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	e.clock.Advance(5 * time.Second)
	if got := e.receive(t, url, 1); len(got) != 1 {
		t.Fatal("message should reappear after the overridden timeout")
	}
}

func TestReceiveDefaultsToOneMessageInOrder(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	e.send(t, url, "first")
	e.send(t, url, "second")
	out, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url})
	if err != nil || len(out.Messages) != 1 || out.Messages[0].Body != "first" {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestReceiveValidation(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	for _, in := range []*gen.ReceiveMessageRequest{
		{QueueUrl: url, MaxNumberOfMessages: ptr(int32(0))},
		{QueueUrl: url, MaxNumberOfMessages: ptr(int32(11))},
		{QueueUrl: url, VisibilityTimeout: ptr(int32(-1))},
	} {
		_, err := e.s.ReceiveMessage(e.ctx, in)
		wantType(t, err, "InvalidParameterValue")
	}
	_, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url + "x"})
	wantType(t, err, "QueueDoesNotExist")
}

func TestDeleteMessage(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", map[string]string{"VisibilityTimeout": "1"})
	e.send(t, url, "x")
	handle := e.receive(t, url, 1)[0].ReceiptHandle
	for range 2 { // Deleting twice succeeds, as on AWS.
		if _, err := e.s.DeleteMessage(e.ctx, &gen.DeleteMessageRequest{QueueUrl: url, ReceiptHandle: handle}); err != nil {
			t.Fatal(err)
		}
	}
	e.clock.Advance(time.Minute)
	if got := e.receive(t, url, 1); len(got) != 0 {
		t.Fatalf("deleted message came back: %v", got)
	}
	_, err := e.s.DeleteMessage(e.ctx, &gen.DeleteMessageRequest{QueueUrl: url, ReceiptHandle: "bad"})
	wantType(t, err, "ReceiptHandleIsInvalid")
	_, err = e.s.DeleteMessage(e.ctx, &gen.DeleteMessageRequest{QueueUrl: url + "x", ReceiptHandle: handle})
	wantType(t, err, "QueueDoesNotExist")
}

func TestConcurrentReceiversNeverShareAMessage(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	const total = 50
	for i := range total {
		e.send(t, url, time.Duration(i).String())
	}
	var (
		mu   sync.Mutex
		seen = map[string]int{}
		wg   sync.WaitGroup
	)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				out, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, MaxNumberOfMessages: ptr(int32(3))})
				if err != nil {
					t.Error(err)
					return
				}
				if len(out.Messages) == 0 {
					return
				}
				mu.Lock()
				for _, m := range out.Messages {
					seen[m.MessageId]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != total {
		t.Fatalf("received %d distinct messages, want %d", len(seen), total)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("message %s delivered %d times", id, n)
		}
	}
}

func TestMessagesSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	first := start(t, dir)
	url := first.create(t, "q", nil)
	first.send(t, url, "kept")
	if err := first.s.db.Close(); err != nil {
		t.Fatal(err)
	}
	second := start(t, dir)
	if got := second.receive(t, url, 1); len(got) != 1 || got[0].Body != "kept" {
		t.Fatalf("after restart: %v", got)
	}
}

// TestPropertyQueueModel compares random operations against a simple in-memory model.
// It holds these rules: a visible message is always delivered, a hidden one never is,
// and a deleted one never returns.
func TestPropertyQueueModel(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		e := newEnv(t)
		url := e.create(t, "q", map[string]string{"VisibilityTimeout": "10"})
		type modelMsg struct {
			visibleAt time.Time
			handle    string
		}
		model := map[string]*modelMsg{}
		next := 0
		rt.Repeat(map[string]func(*rapid.T){
			"send": func(*rapid.T) {
				body := time.Duration(next).String()
				next++
				e.send(t, url, body)
				model[body] = &modelMsg{visibleAt: e.clock.Now()}
			},
			"receive": func(*rapid.T) {
				now := e.clock.Now()
				visible := 0
				for _, m := range model {
					if !m.visibleAt.After(now) {
						visible++
					}
				}
				got := e.receive(t, url, 10)
				if want := min(visible, 10); len(got) != want {
					rt.Fatalf("received %d, want %d", len(got), want)
				}
				for _, g := range got {
					m, ok := model[g.Body]
					if !ok || m.visibleAt.After(now) {
						rt.Fatalf("delivered hidden or deleted message %q", g.Body)
					}
					m.visibleAt = now.Add(10 * time.Second)
					m.handle = g.ReceiptHandle
				}
			},
			"delete": func(rt *rapid.T) {
				for body, m := range model {
					if m.handle != "" {
						if _, err := e.s.DeleteMessage(e.ctx, &gen.DeleteMessageRequest{QueueUrl: url, ReceiptHandle: m.handle}); err != nil {
							rt.Fatal(err)
						}
						delete(model, body)
						return
					}
				}
			},
			"wait": func(rt *rapid.T) {
				e.clock.Advance(time.Duration(rapid.IntRange(1, 15).Draw(rt, "seconds")) * time.Second)
			},
		})
	})
}

func TestDescriptorMatchesBehavior(t *testing.T) {
	e := newEnv(t)
	d := e.s.Descriptor()
	if d.Name != "sqs" || len(d.Operations) != len(gen.Operations(e.s)) {
		t.Fatalf("%+v", d)
	}
	for name, level := range d.Operations {
		body, _ := json.Marshal(map[string]any{})
		_, err := e.s.ops[name](e.ctx, body)
		var ae *awsjson.Error
		notImplemented := errors.As(err, &ae) && ae.Status == http.StatusNotImplemented
		if level == kernel.LevelNone {
			// An operation with required members fails validation first, so call it directly.
			if err != nil && !notImplemented && !strings.Contains(err.Error(), "MissingParameter") {
				t.Errorf("%s is level none but returned %v", name, err)
			}
			if _, ok := implemented[name]; ok {
				t.Errorf("%s is implemented but reported as none", name)
			}
			continue
		}
		if notImplemented {
			t.Errorf("%s is level %s but isn't implemented", name, level)
		}
	}
}

func TestServeHTTPRoundTrip(t *testing.T) {
	e := newEnv(t)
	r := httptest.NewRequest("POST", "http://example.test/", strings.NewReader(`{"QueueName":"q"}`))
	r = r.WithContext(e.ctx)
	r.Header.Set("X-Amz-Target", "AmazonSQS.CreateQueue")
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "http://example.test/111/q") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestQueueURLKeepsHTTPSUnderTLS(t *testing.T) {
	e := newEnv(t)
	r := httptest.NewRequest("POST", "https://localhost:4750/", strings.NewReader(`{"QueueName":"secure"}`))
	r = r.WithContext(e.ctx)
	r.Header.Set("X-Amz-Target", "AmazonSQS.CreateQueue")
	r.TLS = &tls.ConnectionState{}
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "https://localhost:4750/111/secure") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestMigrationsAreAppendOnly(t *testing.T) {
	lock, err := os.ReadFile("testdata/migrations.sum")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CheckMigrationLock(string(lock), migrations); err != nil {
		t.Fatal(err)
	}
}

func TestHealthAndStop(t *testing.T) {
	e := newEnv(t)
	if err := e.s.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestStartFailures(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New().Start(context.Background(), kernel.Kernel{Store: store.New(filepath.Join(file, "x"), store.Normal)}); err == nil {
		t.Fatal("expected an error for an unusable data directory")
	}
	// Data from a newer version must be refused, not overwritten.
	m := store.New(t.TempDir(), store.Normal)
	defer m.Close()
	db, err := m.Open("sqs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if err := New().Start(context.Background(), kernel.Kernel{Store: m}); err == nil {
		t.Fatal("expected an error for newer data")
	}
}

// exec runs SQL that sets up a database failure for the next call.
func exec(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, q := range statements {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDatabaseFailuresReachTheCaller(t *testing.T) {
	const dropMessages = "DROP TABLE messages"
	const nullableMessages = `CREATE TABLE messages (seq INTEGER PRIMARY KEY, queue_id INT, id TEXT, body TEXT, md5 TEXT, visible_at INT, receipt TEXT, receive_count INT,
		expires_at INT, attributes TEXT, attributes_md5 TEXT, system_attributes TEXT, system_md5 TEXT, sent_at INT, first_received INT, received_at INT, sender TEXT,
		group_id TEXT, dlq_source TEXT, dedup_id TEXT)`
	const failUpdates = `CREATE TRIGGER fail BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'injected'); END`
	send := func(e *env, url string) error {
		_, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "x"})
		return err
	}
	receive := func(e *env, url string) error {
		_, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url})
		return err
	}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *env)
		call  func(*env, string) error
	}{
		{"send", func(t *testing.T, e *env) { exec(t, e.s.db, dropMessages) }, send},
		{"purge", func(t *testing.T, e *env) { exec(t, e.s.db, dropMessages) }, func(e *env, url string) error {
			_, err := e.s.PurgeQueue(e.ctx, &gen.PurgeQueueRequest{QueueUrl: url})
			return err
		}},
		{"delete queue", func(t *testing.T, e *env) {
			exec(t, e.s.db, `CREATE TRIGGER fail_delete BEFORE DELETE ON queues BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		}, func(e *env, url string) error {
			_, err := e.s.DeleteQueue(e.ctx, &gen.DeleteQueueRequest{QueueUrl: url})
			return err
		}},
		{"delete message", func(t *testing.T, e *env) { exec(t, e.s.db, dropMessages) }, func(e *env, url string) error {
			_, err := e.s.DeleteMessage(e.ctx, &gen.DeleteMessageRequest{QueueUrl: url, ReceiptHandle: strings.Repeat("A", 26)})
			return err
		}},
		{"receive select", func(t *testing.T, e *env) { exec(t, e.s.db, dropMessages) }, receive},
		{"receive scan", func(t *testing.T, e *env) {
			exec(t, e.s.db, dropMessages, nullableMessages, `INSERT INTO messages (queue_id, visible_at, expires_at) VALUES (1, 0, 9999999999999)`)
		}, receive},
		{"receive update", func(t *testing.T, e *env) {
			exec(t, e.s.db, `INSERT INTO messages (queue_id, id, body, md5, visible_at, expires_at) VALUES (1, 'i', 'b', 'm', 0, 9999999999999)`, failUpdates)
		}, receive},
		{"lookup", func(t *testing.T, e *env) { exec(t, e.s.db, "PRAGMA foreign_keys = OFF", "DROP TABLE queues") }, send},
		{"create", func(t *testing.T, e *env) { exec(t, e.s.db, "PRAGMA foreign_keys = OFF", "DROP TABLE queues") }, func(e *env, _ string) error {
			_, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "other"})
			return err
		}},
		{"list query", func(t *testing.T, e *env) { exec(t, e.s.db, "PRAGMA foreign_keys = OFF", "DROP TABLE queues") }, func(e *env, _ string) error {
			_, err := e.s.ListQueues(e.ctx, &gen.ListQueuesRequest{})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.s.db.SetMaxOpenConns(1) // Keeps per-connection PRAGMAs in effect for the call.
			url := e.create(t, "q", nil)
			tc.setup(t, e)
			if err := tc.call(e, url); err == nil {
				t.Fatal("expected the database failure to reach the caller")
			}
		})
	}
}

func TestRetentionHidesExpiredMessagesExactlyOnTime(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", map[string]string{"MessageRetentionPeriod": "60"})
	e.send(t, url, "x")
	e.clock.Advance(time.Minute - time.Millisecond)
	if got := e.receive(t, url, 1); len(got) != 1 {
		t.Fatal("expired too early")
	}
	e.send(t, url, "y")
	e.clock.Advance(time.Minute)
	if got := e.receive(t, url, 10); len(got) != 0 {
		t.Fatalf("received expired messages: %v", got)
	}
}

func TestDefaultRetentionIsFourDays(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	e.send(t, url, "x")
	e.clock.Advance(4*24*time.Hour - time.Millisecond)
	if got := e.receive(t, url, 1); len(got) != 1 {
		t.Fatal("expired too early")
	}
	e.send(t, url, "y")
	e.clock.Advance(4 * 24 * time.Hour)
	if got := e.receive(t, url, 10); len(got) != 0 {
		t.Fatalf("received expired messages: %v", got)
	}
}

func (e *env) messageRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.s.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSchedulerRemovesExpiredMessages(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", map[string]string{"MessageRetentionPeriod": "60"})
	long := e.create(t, "long", map[string]string{"MessageRetentionPeriod": "3600"})
	e.send(t, url, "x")
	e.send(t, long, "kept")
	e.clock.Advance(59 * time.Second)
	if _, err := e.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := e.messageRows(t); n != 2 {
		t.Fatalf("rows = %d before anything expired", n)
	}
	e.clock.Advance(time.Second)
	if n, err := e.sched.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("fired %d, %v", n, err)
	}
	if n := e.messageRows(t); n != 1 {
		t.Fatalf("rows = %d, want only the long-lived message", n)
	}
}

func TestExpiryTimerIsNotDuplicatedOrResetByARestart(t *testing.T) {
	dir := t.TempDir()
	first := start(t, dir)
	var firstDue int64
	if err := first.s.db.QueryRow(`SELECT due_at FROM timers`).Scan(&firstDue); err != nil {
		t.Fatal(err)
	}
	second := start(t, dir)
	second.clock.Advance(time.Hour)
	third := New()
	m := store.New(dir, store.Normal)
	defer m.Close()
	later := clock.NewFake(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	if err := third.Start(context.Background(), kernel.Kernel{Store: m, Clock: later, Scheduler: scheduler.New(scheduler.DefaultOptions(later))}); err != nil {
		t.Fatal(err)
	}
	var n int
	var due int64
	if err := third.db.QueryRow(`SELECT COUNT(*), MAX(due_at) FROM timers`).Scan(&n, &due); err != nil || n != 1 || due != firstDue {
		t.Fatalf("%d timers, due %d, want %d, %v", n, due, firstDue, err)
	}
}

// TestUpgradeFromTheFirstSchema opens data written by the first release of this schema, and
// checks that existing queues and messages keep working with today's defaults.
func TestUpgradeFromTheFirstSchema(t *testing.T) {
	dir := t.TempDir()
	m := store.New(dir, store.Normal)
	db, err := m.Open("sqs")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background(), db, migrations[:1]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO queues (account, region, name, visibility, delay) VALUES ('111', 'us-east-1', 'old', 45, 0);
		INSERT INTO messages (queue_id, id, body, md5, visible_at) VALUES (1, 'i', 'kept', 'm', 0)`); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	e := start(t, dir)
	url := "http://localhost:4750/111/old"
	got := e.receive(t, url, 1)
	if len(got) != 1 || got[0].Body != "kept" {
		t.Fatalf("after the upgrade: %v", got)
	}
	// The visibility set before the upgrade still applies.
	e.clock.Advance(44 * time.Second)
	if again := e.receive(t, url, 1); len(again) != 0 {
		t.Fatal("reappeared too early")
	}
	// A message from before the upgrade has no retention limit to break on.
	e.clock.Advance(365 * 24 * time.Hour)
	if again := e.receive(t, url, 1); len(again) != 1 {
		t.Fatal("an old message should still be available")
	}
	// Existing queues get the default retention for new messages.
	e.send(t, url, "new")
	var retention int32
	if err := e.s.db.QueryRow(`SELECT retention FROM queues WHERE name = 'old'`).Scan(&retention); err != nil || retention != defaultRetention {
		t.Fatalf("retention %d, %v", retention, err)
	}
}

func TestStartReportsATimerFailure(t *testing.T) {
	dir := t.TempDir()
	first := start(t, dir)
	exec(t, first.s.db, "DELETE FROM timers", "CREATE TRIGGER f BEFORE INSERT ON timers BEGIN SELECT RAISE(ABORT, 'injected'); END")
	m := store.New(dir, store.Normal)
	defer m.Close()
	fake := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	err := New().Start(context.Background(), kernel.Kernel{Store: m, Clock: fake, Scheduler: scheduler.New(scheduler.DefaultOptions(fake))})
	if err == nil {
		t.Fatal("expected an error")
	}
}

func TestExpiryReportsDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	exec(t, e.s.db, "DROP TABLE messages")
	if err := e.s.expireMessages(context.Background(), scheduler.Timer{}); err == nil {
		t.Fatal("expected an error")
	}
}

type pollResult struct {
	messages []gen.Message
	err      error
}

// poll starts a long poll and waits until it's blocked on the clock.
func (e *env) poll(t *testing.T, ctx context.Context, in *gen.ReceiveMessageRequest) <-chan pollResult {
	t.Helper()
	before := e.clock.Waiters()
	done := make(chan pollResult, 1)
	go func() {
		out, err := e.s.ReceiveMessage(ctx, in)
		if err != nil {
			done <- pollResult{err: err}
			return
		}
		done <- pollResult{messages: out.Messages}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for e.clock.Waiters() == before {
		if time.Now().After(deadline) {
			t.Fatal("the long poll never started waiting")
		}
		time.Sleep(time.Millisecond)
	}
	return done
}

func await(t *testing.T, done <-chan pollResult) pollResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("the long poll never returned")
		return pollResult{}
	}
}

func stillWaiting(t *testing.T, done <-chan pollResult) {
	t.Helper()
	select {
	case r := <-done:
		t.Fatalf("returned early: %+v", r)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestLongPollReturnsAtOnceWhenAMessageIsReady(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	e.send(t, url, "x")
	out, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, WaitTimeSeconds: ptr(int32(20))})
	if err != nil || len(out.Messages) != 1 || e.clock.Waiters() != 0 {
		t.Fatalf("%+v, %v, waiters %d", out, err, e.clock.Waiters())
	}
}

func TestLongPollWakesWhenAMessageArrives(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	done := e.poll(t, e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, WaitTimeSeconds: ptr(int32(20))})
	stillWaiting(t, done)
	e.send(t, url, "hello")
	r := await(t, done)
	if r.err != nil || len(r.messages) != 1 || r.messages[0].Body != "hello" {
		t.Fatalf("%+v", r)
	}
}

func TestLongPollIgnoresOtherQueues(t *testing.T) {
	e := newEnv(t)
	url, other := e.create(t, "q", nil), e.create(t, "other", nil)
	done := e.poll(t, e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, WaitTimeSeconds: ptr(int32(20))})
	e.send(t, other, "not for you")
	stillWaiting(t, done)
	e.send(t, url, "yours")
	if r := await(t, done); len(r.messages) != 1 || r.messages[0].Body != "yours" {
		t.Fatalf("%+v", r)
	}
}

func TestLongPollEndsExactlyAtItsTimeout(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	done := e.poll(t, e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, WaitTimeSeconds: ptr(int32(20))})
	e.clock.Advance(20*time.Second - time.Millisecond)
	stillWaiting(t, done)
	e.clock.Advance(time.Millisecond)
	if r := await(t, done); r.err != nil || len(r.messages) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestLongPollReturnsWhenADelayedMessageBecomesVisible(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	if _, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "later", DelaySeconds: ptr(int32(5))}); err != nil {
		t.Fatal(err)
	}
	done := e.poll(t, e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, WaitTimeSeconds: ptr(int32(20))})
	e.clock.Advance(5*time.Second - time.Millisecond)
	stillWaiting(t, done)
	e.clock.Advance(time.Millisecond)
	if r := await(t, done); len(r.messages) != 1 || r.messages[0].Body != "later" {
		t.Fatalf("%+v", r)
	}
}

func TestLongPollIgnoresADelayBeyondItsTimeout(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	if _, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "later", DelaySeconds: ptr(int32(60))}); err != nil {
		t.Fatal(err)
	}
	done := e.poll(t, e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, WaitTimeSeconds: ptr(int32(1))})
	e.clock.Advance(time.Second)
	if r := await(t, done); r.err != nil || len(r.messages) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestQueueDefaultWaitAppliesAndCanBeOverridden(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", map[string]string{"ReceiveMessageWaitTimeSeconds": "10"})
	out, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, WaitTimeSeconds: ptr(int32(0))})
	if err != nil || len(out.Messages) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	done := e.poll(t, e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url})
	e.clock.Advance(10*time.Second - time.Millisecond)
	stillWaiting(t, done)
	e.clock.Advance(time.Millisecond)
	if r := await(t, done); r.err != nil {
		t.Fatalf("%+v", r)
	}
}

func TestWaitTimeValidation(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	for _, bad := range []int32{-1, 21} {
		_, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, WaitTimeSeconds: ptr(bad)})
		wantType(t, err, "InvalidParameterValue")
	}
}

func TestLongPollEndsWhenTheClientLeaves(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	ctx, cancel := context.WithCancel(e.ctx)
	done := e.poll(t, ctx, &gen.ReceiveMessageRequest{QueueUrl: url, WaitTimeSeconds: ptr(int32(20))})
	cancel()
	if r := await(t, done); r.err != nil || len(r.messages) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestLongPollEndsAtShutdown(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	draining := make(chan struct{})
	e.s.draining = draining
	done := e.poll(t, e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, WaitTimeSeconds: ptr(int32(20))})
	close(draining)
	if r := await(t, done); r.err != nil || len(r.messages) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestSendWithNoWaitersDoesNotBlock(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	e.send(t, url, "a")
	e.send(t, url, "b")
	if got := e.receive(t, url, 10); len(got) != 2 {
		t.Fatalf("%v", got)
	}
}

func BenchmarkSendMessage(b *testing.B) {
	e := newEnv(b)
	url := e.create(b, "q", nil)
	b.ReportAllocs()
	for b.Loop() {
		e.send(b, url, "payload")
	}
}

func BenchmarkSendReceiveDelete(b *testing.B) {
	e := newEnv(b)
	url := e.create(b, "q", nil)
	for b.Loop() {
		e.send(b, url, "payload")
		msgs := e.receive(b, url, 1)
		if _, err := e.s.DeleteMessage(e.ctx, &gen.DeleteMessageRequest{QueueUrl: url, ReceiptHandle: msgs[0].ReceiptHandle}); err != nil {
			b.Fatal(err)
		}
	}
}

// TestLimitsAreInclusive checks the exact boundaries. Mutation testing showed that 100%
// coverage alone didn't catch a limit being off by one.
func TestLimitsAreInclusive(t *testing.T) {
	e := newEnv(t)
	for i, attrs := range []map[string]string{
		{"VisibilityTimeout": "0"},
		{"VisibilityTimeout": "43200"},
		{"DelaySeconds": "0"},
		{"DelaySeconds": "900"},
		{"MessageRetentionPeriod": "60"},
		{"MessageRetentionPeriod": "1209600"},
		{"ReceiveMessageWaitTimeSeconds": "0"},
		{"ReceiveMessageWaitTimeSeconds": "20"},
	} {
		if _, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "limit" + strconv.Itoa(i), Attributes: attrs}); err != nil {
			t.Errorf("%v was rejected: %v", attrs, err)
		}
	}
	for _, limit := range []int32{1, 1000} {
		if _, err := e.s.ListQueues(e.ctx, &gen.ListQueuesRequest{MaxResults: ptr(limit)}); err != nil {
			t.Errorf("MaxResults %d was rejected: %v", limit, err)
		}
	}
}

func TestExactlyFullPageHasNoNextToken(t *testing.T) {
	e := newEnv(t)
	e.create(t, "a", nil)
	e.create(t, "b", nil)
	out, err := e.s.ListQueues(e.ctx, &gen.ListQueuesRequest{MaxResults: ptr(int32(2))})
	if err != nil || len(out.QueueUrls) != 2 || out.NextToken != "" {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestMessagesFromEvents(t *testing.T) {
	m := store.New(t.TempDir(), store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	fake := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	bus := events.NewBus(events.DefaultOptions(fake))
	s := New()
	s.AcceptMessages("test.message")
	if err := s.Start(context.Background(), kernel.Kernel{Store: m, Clock: fake, Scheduler: scheduler.New(scheduler.DefaultOptions(fake)), Events: bus}); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(kernel.WithPrincipal(callContext(t), principal("111", "us-east-1")), baseURLKey{}, "http://localhost:4750")
	e := &env{s: s, clock: fake, ctx: ctx}
	url := e.create(t, "events", nil)
	if ok, err := s.QueueExists(ctx, "111", "us-east-1", "events"); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if ok, _ := s.QueueExists(ctx, "111", "eu-west-1", "events"); ok {
		t.Fatal("a queue in another region exists")
	}

	// An event names its queue by ARN. One for a queue that's gone, or not a queue at all,
	// is dropped.
	for _, ev := range []events.Event{
		{Subject: "arn:aws:sqs:us-east-1:111:events", Data: []byte(`{"Records":[]}`)},
		{Subject: "arn:aws:sqs:us-east-1:111:deleted", Data: []byte("lost")},
		{Subject: "arn:aws:sns:us-east-1:111:topic", Data: []byte("lost")},
	} {
		if err := s.deliver(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.receive(t, url, 10); len(got) != 1 || got[0].Body != `{"Records":[]}` {
		t.Fatalf("%+v", got)
	}
	// A message that can't be stored, or a queue that can't be read, fails delivery.
	exec(t, s.db, `CREATE TRIGGER fail BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	if err := s.deliver(ctx, events.Event{Subject: "arn:aws:sqs:us-east-1:111:events", Data: []byte("x")}); err == nil {
		t.Fatal("a message that can't be stored didn't fail delivery")
	}
	exec(t, s.db, "PRAGMA foreign_keys = OFF", "DROP TABLE queues")
	if err := s.deliver(ctx, events.Event{Subject: "arn:aws:sqs:us-east-1:111:events"}); err == nil {
		t.Fatal("a queue that can't be read didn't fail delivery")
	}
	if _, err := s.QueueExists(ctx, "111", "us-east-1", "events"); err == nil {
		t.Fatal("a queue that can't be read didn't fail the check")
	}
}
