package sqs

import (
	"strconv"
	"strings"
	"testing"
	"time"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

func (e *env) attributes(t *testing.T, url string, names ...string) map[string]string {
	t.Helper()
	out, err := e.s.GetQueueAttributes(e.ctx, &gen.GetQueueAttributesRequest{QueueUrl: url, AttributeNames: names})
	if err != nil {
		t.Fatal(err)
	}
	return out.Attributes
}

func (e *env) setAttributes(t *testing.T, url string, attrs map[string]string) {
	t.Helper()
	if _, err := e.s.SetQueueAttributes(e.ctx, &gen.SetQueueAttributesRequest{QueueUrl: url, Attributes: attrs}); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func redrive(target string, count string) string {
	return `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:111:` + target + `","maxReceiveCount":` + count + `}`
}

func TestGetQueueAttributes(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	created := e.clock.Now().Unix()
	// One message ready, one received and one delayed.
	e.send(t, url, "ready")
	e.send(t, url, "taken")
	e.receive(t, url, 1)
	if _, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "later", DelaySeconds: ptr(int32(60))}); err != nil {
		t.Fatal(err)
	}
	all := e.attributes(t, url, "All")
	want := map[string]string{
		"VisibilityTimeout": "30", "DelaySeconds": "0", "MessageRetentionPeriod": "345600", "ReceiveMessageWaitTimeSeconds": "0",
		"MaximumMessageSize": "1048576", "SqsManagedSseEnabled": "true", "QueueArn": "arn:aws:sqs:us-east-1:111:q",
		"ApproximateNumberOfMessages": "1", "ApproximateNumberOfMessagesNotVisible": "1", "ApproximateNumberOfMessagesDelayed": "1",
		"CreatedTimestamp": itoa(created), "LastModifiedTimestamp": itoa(created),
	}
	if len(all) != len(want) {
		t.Fatalf("%v", all)
	}
	for k, v := range want {
		if all[k] != v {
			t.Errorf("%s = %q, want %q", k, all[k], v)
		}
	}
	// Only what's asked for is returned, and FIFO attributes don't apply to a standard queue.
	if got := e.attributes(t, url, "QueueArn", "FifoQueue"); len(got) != 1 || got["QueueArn"] == "" {
		t.Fatalf("%v", got)
	}
	if got := e.attributes(t, url); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	_, err := e.s.GetQueueAttributes(e.ctx, &gen.GetQueueAttributesRequest{QueueUrl: url, AttributeNames: []string{"Colour"}})
	wantType(t, err, "InvalidAttributeName")
	_, err = e.s.GetQueueAttributes(e.ctx, &gen.GetQueueAttributesRequest{QueueUrl: url + "-missing"})
	wantType(t, err, "QueueDoesNotExist")
	// Counts that can't be read are an internal error.
	exec(t, e.s.db, "DROP TABLE messages")
	_, err = e.s.GetQueueAttributes(e.ctx, &gen.GetQueueAttributesRequest{QueueUrl: url, AttributeNames: []string{"All"}})
	if err == nil {
		t.Fatal("expected the database failure")
	}
}

func TestSetQueueAttributes(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", map[string]string{"DelaySeconds": "5"})
	e.clock.Advance(time.Minute)
	policy := `{"Version":"2012-10-17","Statement":[]}`
	e.setAttributes(t, url, map[string]string{"VisibilityTimeout": "60", "MaximumMessageSize": "2048", "Policy": policy, "KmsMasterKeyId": "alias/aws/sqs",
		"KmsDataKeyReusePeriodSeconds": "600"})
	got := e.attributes(t, url, "All")
	// Attributes not named keep their values, and a KMS key replaces SQS-owned encryption.
	for k, v := range map[string]string{"VisibilityTimeout": "60", "DelaySeconds": "5", "MaximumMessageSize": "2048", "Policy": policy,
		"KmsMasterKeyId": "alias/aws/sqs", "KmsDataKeyReusePeriodSeconds": "600", "SqsManagedSseEnabled": "false", "LastModifiedTimestamp": itoa(e.clock.Now().Unix())} {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	// Turning SQS-owned encryption back on drops the key, and an empty policy removes it.
	e.setAttributes(t, url, map[string]string{"SqsManagedSseEnabled": "true", "Policy": ""})
	got = e.attributes(t, url, "All")
	if got["SqsManagedSseEnabled"] != "true" || got["KmsMasterKeyId"] != "" || got["KmsDataKeyReusePeriodSeconds"] != "" || got["Policy"] != "" {
		t.Fatalf("%v", got)
	}
	// The maximum size applies to new messages.
	_, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: strings.Repeat("x", 2049)})
	wantType(t, err, "InvalidParameterValue")
	e.send(t, url, strings.Repeat("x", 2048))

	_, err = e.s.SetQueueAttributes(e.ctx, &gen.SetQueueAttributesRequest{QueueUrl: url, Attributes: map[string]string{"DelaySeconds": "1000"}})
	wantType(t, err, "InvalidAttributeValue")
	_, err = e.s.SetQueueAttributes(e.ctx, &gen.SetQueueAttributesRequest{QueueUrl: url + "-missing"})
	wantType(t, err, "QueueDoesNotExist")
	exec(t, e.s.db, `CREATE TRIGGER fail BEFORE UPDATE ON queues BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	if _, err := e.s.SetQueueAttributes(e.ctx, &gen.SetQueueAttributesRequest{QueueUrl: url, Attributes: map[string]string{"DelaySeconds": "1"}}); err == nil {
		t.Fatal("expected the database failure")
	}
}

func TestRedrivePolicies(t *testing.T) {
	e := newEnv(t)
	dlq := e.create(t, "dlq", nil)
	// A redrive policy's count can be a number or a string, and it's returned as a number.
	src := e.create(t, "src", map[string]string{"RedrivePolicy": redrive("dlq", `"5"`)})
	if got := e.attributes(t, src, "RedrivePolicy")["RedrivePolicy"]; got != redrive("dlq", "5") {
		t.Fatal(got)
	}
	// Creating the queue again with the same policy, in either form, succeeds.
	e.create(t, "src", map[string]string{"RedrivePolicy": redrive("dlq", "5")})

	// The dead-letter queue's redrive allow policy decides which queues may use it.
	e.setAttributes(t, dlq, map[string]string{"RedriveAllowPolicy": `{"redrivePermission":"denyAll"}`})
	_, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "other", Attributes: map[string]string{"RedrivePolicy": redrive("dlq", "3")}})
	wantType(t, err, "InvalidAttributeValue")
	allow := `{"redrivePermission":"byQueue","sourceQueueArns":["arn:aws:sqs:us-east-1:111:src"]}`
	e.setAttributes(t, dlq, map[string]string{"RedriveAllowPolicy": allow})
	if got := e.attributes(t, dlq, "RedriveAllowPolicy")["RedriveAllowPolicy"]; got != allow {
		t.Fatal(got)
	}
	_, err = e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "other", Attributes: map[string]string{"RedrivePolicy": redrive("dlq", "3")}})
	wantType(t, err, "InvalidAttributeValue")
	e.setAttributes(t, src, map[string]string{"RedrivePolicy": redrive("dlq", "2")})
	// Setting other attributes doesn't recheck an existing policy.
	e.setAttributes(t, dlq, map[string]string{"RedriveAllowPolicy": `{"redrivePermission":"denyAll"}`})
	e.setAttributes(t, src, map[string]string{"DelaySeconds": "1"})
	_, err = e.s.SetQueueAttributes(e.ctx, &gen.SetQueueAttributesRequest{QueueUrl: src, Attributes: map[string]string{"RedrivePolicy": redrive("dlq", "4")}})
	wantType(t, err, "InvalidAttributeValue")
	// An empty policy removes it, and the allow policy can be removed the same way.
	e.setAttributes(t, src, map[string]string{"RedrivePolicy": ""})
	e.setAttributes(t, dlq, map[string]string{"RedriveAllowPolicy": ""})
	if got := e.attributes(t, src, "All"); got["RedrivePolicy"] != "" {
		t.Fatalf("%v", got)
	}
	// A dead-letter queue that can't be read is an internal error.
	exec(t, e.s.db, `UPDATE queues SET visibility = 'x' WHERE name = 'dlq'`)
	if _, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "third", Attributes: map[string]string{"RedrivePolicy": redrive("dlq", "3")}}); err == nil || isMissing(err) {
		t.Fatalf("err = %v, want the database failure", err)
	}
}

func TestListDeadLetterSourceQueues(t *testing.T) {
	e := newEnv(t)
	dlq := e.create(t, "dlq", nil)
	for _, name := range []string{"c", "a", "b"} {
		e.create(t, name, map[string]string{"RedrivePolicy": redrive("dlq", "3")})
	}
	e.create(t, "unrelated", nil)
	list := func(in gen.ListDeadLetterSourceQueuesRequest) *gen.ListDeadLetterSourceQueuesResult {
		t.Helper()
		in.QueueUrl = dlq
		out, err := e.s.ListDeadLetterSourceQueues(e.ctx, &in)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := list(gen.ListDeadLetterSourceQueuesRequest{}); strings.Join(out.QueueUrls, " ") != "http://localhost:4750/111/a http://localhost:4750/111/b http://localhost:4750/111/c" ||
		out.NextToken != "" {
		t.Fatalf("%+v", out)
	}
	out := list(gen.ListDeadLetterSourceQueuesRequest{MaxResults: ptr(int32(2))})
	if len(out.QueueUrls) != 2 || out.NextToken != "b" {
		t.Fatalf("%+v", out)
	}
	if out := list(gen.ListDeadLetterSourceQueuesRequest{MaxResults: ptr(int32(2)), NextToken: out.NextToken}); len(out.QueueUrls) != 1 || out.NextToken != "" {
		t.Fatalf("%+v", out)
	}
	// A queue nothing sends to has an empty list, not a missing one.
	if out, err := e.s.ListDeadLetterSourceQueues(e.ctx, &gen.ListDeadLetterSourceQueuesRequest{QueueUrl: e.create(t, "unused", nil)}); err != nil ||
		out.QueueUrls == nil || len(out.QueueUrls) != 0 {
		t.Fatalf("%+v %v", out, err)
	}

	_, err := e.s.ListDeadLetterSourceQueues(e.ctx, &gen.ListDeadLetterSourceQueuesRequest{QueueUrl: dlq, MaxResults: ptr(int32(0))})
	wantType(t, err, "InvalidParameterValue")
	_, err = e.s.ListDeadLetterSourceQueues(e.ctx, &gen.ListDeadLetterSourceQueuesRequest{QueueUrl: dlq + "-missing"})
	wantType(t, err, "QueueDoesNotExist")
	exec(t, e.s.db, `UPDATE queues SET redrive_policy = 'x' WHERE name = 'a'`)
	if _, err := e.s.ListDeadLetterSourceQueues(e.ctx, &gen.ListDeadLetterSourceQueuesRequest{QueueUrl: dlq}); err == nil {
		t.Fatal("expected the database failure")
	}
}
