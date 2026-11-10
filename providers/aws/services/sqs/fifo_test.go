package sqs

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

func (e *env) fifo(t *testing.T, name string, attrs map[string]string) string {
	t.Helper()
	all := map[string]string{"FifoQueue": "true"}
	for k, v := range attrs {
		all[k] = v
	}
	return e.create(t, name, all)
}

func (e *env) sendFIFO(t *testing.T, url, body, group, dedup string) *gen.SendMessageResult {
	t.Helper()
	out, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: body, MessageGroupId: group, MessageDeduplicationId: dedup})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func bodies(messages []gen.Message) string {
	var out []string
	for _, m := range messages {
		out = append(out, m.Body)
	}
	return strings.Join(out, ",")
}

func TestFIFOQueueAttributes(t *testing.T) {
	e := newEnv(t)
	url := e.fifo(t, "orders.fifo", nil)
	got := e.attributes(t, url, "All")
	if got["FifoQueue"] != "true" || got["ContentBasedDeduplication"] != "false" || got["DeduplicationScope"] != "queue" || got["FifoThroughputLimit"] != "perQueue" {
		t.Fatalf("%v", got)
	}
	// Creating it again with the same attributes succeeds, and with others fails.
	e.fifo(t, "orders.fifo", nil)
	_, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "orders.fifo", Attributes: map[string]string{"FifoQueue": "true", "ContentBasedDeduplication": "true"}})
	wantType(t, err, "QueueNameExists")
	// High throughput is two attributes, which are kept.
	e.setAttributes(t, url, map[string]string{"DeduplicationScope": "messageGroup", "FifoThroughputLimit": "perMessageGroupId", "ContentBasedDeduplication": "true"})
	got = e.attributes(t, url, "DeduplicationScope", "FifoThroughputLimit", "ContentBasedDeduplication")
	if got["DeduplicationScope"] != "messageGroup" || got["FifoThroughputLimit"] != "perMessageGroupId" || got["ContentBasedDeduplication"] != "true" {
		t.Fatalf("%v", got)
	}
	// A queue's type is fixed, and a standard queue takes no FIFO attributes but FifoQueue=false.
	_, err = e.s.SetQueueAttributes(e.ctx, &gen.SetQueueAttributesRequest{QueueUrl: url, Attributes: map[string]string{"FifoQueue": "false"}})
	wantType(t, err, "InvalidAttributeValue")
	std := e.create(t, "standard", map[string]string{"FifoQueue": "false"})
	e.setAttributes(t, std, map[string]string{"FifoQueue": "false"})
	_, err = e.s.SetQueueAttributes(e.ctx, &gen.SetQueueAttributesRequest{QueueUrl: std, Attributes: map[string]string{"FifoQueue": "true"}})
	wantType(t, err, "InvalidAttributeValue")
	_, err = e.s.SetQueueAttributes(e.ctx, &gen.SetQueueAttributesRequest{QueueUrl: std, Attributes: map[string]string{"DeduplicationScope": "queue"}})
	wantType(t, err, "InvalidAttributeName")
	if got := e.attributes(t, std, "All"); got["FifoQueue"] != "" {
		t.Fatalf("%v", got)
	}
}

func TestFIFOSendValidation(t *testing.T) {
	e := newEnv(t)
	url := e.fifo(t, "q.fifo", nil)
	for _, tc := range []struct {
		in   gen.SendMessageRequest
		want string
	}{
		{gen.SendMessageRequest{MessageDeduplicationId: "d"}, "MissingParameter"},
		{gen.SendMessageRequest{MessageGroupId: "g"}, "InvalidParameterValue"},
		{gen.SendMessageRequest{MessageGroupId: "g", MessageDeduplicationId: "d", DelaySeconds: ptr(int32(5))}, "InvalidParameterValue"},
		{gen.SendMessageRequest{MessageGroupId: "has space", MessageDeduplicationId: "d"}, "InvalidParameterValue"},
		{gen.SendMessageRequest{MessageGroupId: "g", MessageDeduplicationId: strings.Repeat("d", 129)}, "InvalidParameterValue"},
	} {
		tc.in.QueueUrl, tc.in.MessageBody = url, "x"
		_, err := e.s.SendMessage(e.ctx, &tc.in)
		wantType(t, err, tc.want)
	}
}

func TestFIFODeduplication(t *testing.T) {
	e := newEnv(t)
	url := e.fifo(t, "q.fifo", nil)
	first := e.sendFIFO(t, url, "a", "g", "d1")
	if len(first.SequenceNumber) != 20 {
		t.Fatalf("%+v", first)
	}
	// The same ID within five minutes is accepted but not stored again.
	again := e.sendFIFO(t, url, "a again", "g", "d1")
	if again.MessageId != first.MessageId || again.SequenceNumber != first.SequenceNumber || e.messageRows(t) != 1 {
		t.Fatalf("%+v %+v", first, again)
	}
	// The queue's scope spans groups, and the window closes after five minutes.
	if dup := e.sendFIFO(t, url, "b", "other", "d1"); dup.MessageId != first.MessageId {
		t.Fatalf("%+v", dup)
	}
	e.clock.Advance(5 * time.Minute)
	later := e.sendFIFO(t, url, "a", "g", "d1")
	if later.MessageId == first.MessageId || later.SequenceNumber <= first.SequenceNumber {
		t.Fatalf("%+v %+v", first, later)
	}

	// Content-based deduplication hashes the body, and a message group scope keeps groups apart.
	cb := e.fifo(t, "content.fifo", map[string]string{"ContentBasedDeduplication": "true", "DeduplicationScope": "messageGroup"})
	one := e.sendFIFO(t, cb, "same", "g1", "")
	if two := e.sendFIFO(t, cb, "same", "g1", ""); two.MessageId != one.MessageId {
		t.Fatalf("%+v %+v", one, two)
	}
	if three := e.sendFIFO(t, cb, "same", "g2", ""); three.MessageId == one.MessageId {
		t.Fatalf("%+v", three)
	}
	// An explicit ID still wins over the content.
	if four := e.sendFIFO(t, cb, "same", "g1", "explicit"); four.MessageId == one.MessageId {
		t.Fatalf("%+v", four)
	}
}

func TestFIFOOrderingByGroup(t *testing.T) {
	e := newEnv(t)
	url := e.fifo(t, "q.fifo", map[string]string{"ContentBasedDeduplication": "true"})
	for _, m := range [][2]string{{"a1", "a"}, {"a2", "a"}, {"b1", "b"}, {"a3", "a"}} {
		e.sendFIFO(t, url, m[0], m[1], "")
	}
	// A receive takes messages in order, and a group with one in flight waits.
	first := e.receive(t, url, 1)
	if bodies(first) != "a1" {
		t.Fatal(bodies(first))
	}
	if got := e.receive(t, url, 10); bodies(got) != "b1" {
		t.Fatal(bodies(got))
	}
	if got := e.receive(t, url, 10); len(got) != 0 {
		t.Fatal(bodies(got))
	}
	// Deleting the message in flight lets the rest of its group through, in order.
	if _, err := e.s.DeleteMessage(e.ctx, &gen.DeleteMessageRequest{QueueUrl: url, ReceiptHandle: first[0].ReceiptHandle}); err != nil {
		t.Fatal(err)
	}
	got := e.receiveWith(t, gen.ReceiveMessageRequest{QueueUrl: url, MaxNumberOfMessages: ptr(int32(10)), MessageSystemAttributeNames: []string{"All"}})
	if bodies(got) != "a2,a3" {
		t.Fatal(bodies(got))
	}
	if a := got[0].Attributes; a["MessageGroupId"] != "a" || len(a["SequenceNumber"]) != 20 || a["MessageDeduplicationId"] != contentHash("a2") {
		t.Fatalf("%v", a)
	}
	// When the visibility timeout lapses, the group's head comes back first.
	e.clock.Advance(31 * time.Second)
	if got := e.receive(t, url, 1); bodies(got) != "a2" {
		t.Fatal(bodies(got))
	}
}

func TestFIFOReceiveAttempts(t *testing.T) {
	e := newEnv(t)
	url := e.fifo(t, "q.fifo", map[string]string{"ContentBasedDeduplication": "true"})
	e.sendFIFO(t, url, "one", "a", "")
	e.sendFIFO(t, url, "two", "b", "")
	attempt := func(id string) []gen.Message {
		t.Helper()
		return e.receiveWith(t, gen.ReceiveMessageRequest{QueueUrl: url, ReceiveRequestAttemptId: id, MessageSystemAttributeNames: []string{"ApproximateReceiveCount"}})
	}
	first := attempt("try-1")
	// A retry with the same ID gets the same message and receipt, without counting a receive.
	retry := attempt("try-1")
	if len(retry) != 1 || retry[0].ReceiptHandle != first[0].ReceiptHandle || retry[0].Attributes["ApproximateReceiveCount"] != "1" {
		t.Fatalf("%+v %+v", first, retry)
	}
	// Once that message is deleted, the attempt receives afresh.
	if _, err := e.s.DeleteMessage(e.ctx, &gen.DeleteMessageRequest{QueueUrl: url, ReceiptHandle: first[0].ReceiptHandle}); err != nil {
		t.Fatal(err)
	}
	if got := attempt("try-1"); bodies(got) != "two" {
		t.Fatal(bodies(got))
	}
	_, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, ReceiveRequestAttemptId: "has space"})
	wantType(t, err, "InvalidParameterValue")
	// A standard queue ignores attempt IDs, even ones a FIFO queue would refuse.
	std := e.create(t, "std", nil)
	e.send(t, std, "x")
	if _, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: std, ReceiveRequestAttemptId: "has space"}); err != nil {
		t.Fatal(err)
	}
}

func TestFIFOBatchesAndDeadLetters(t *testing.T) {
	e := newEnv(t)
	e.fifo(t, "dlq.fifo", nil)
	_, err := e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "std", Attributes: map[string]string{"RedrivePolicy": redrive("dlq.fifo", "1")}})
	wantType(t, err, "InvalidAttributeValue")
	e.create(t, "plain-dlq", nil)
	_, err = e.s.CreateQueue(e.ctx, &gen.CreateQueueRequest{QueueName: "src.fifo", Attributes: map[string]string{"FifoQueue": "true", "RedrivePolicy": redrive("plain-dlq", "1")}})
	wantType(t, err, "InvalidAttributeValue")
	src := e.fifo(t, "src.fifo", map[string]string{"RedrivePolicy": redrive("dlq.fifo", "1"), "VisibilityTimeout": "0"})

	// A batch deduplicates within itself and reports sequence numbers.
	out, err := e.s.SendMessageBatch(e.ctx, &gen.SendMessageBatchRequest{QueueUrl: src, Entries: []gen.SendMessageBatchRequestEntry{
		{Id: "a", MessageBody: "one", MessageGroupId: "g", MessageDeduplicationId: "same"},
		{Id: "b", MessageBody: "two", MessageGroupId: "g", MessageDeduplicationId: "same"},
		{Id: "c", MessageBody: "three", MessageGroupId: "g"},
	}})
	if err != nil || len(out.Successful) != 2 || out.Successful[0].MessageId != out.Successful[1].MessageId || out.Successful[0].SequenceNumber == "" ||
		len(out.Failed) != 1 || out.Failed[0].Id != "c" {
		t.Fatalf("%+v %v", out, err)
	}
	// Received once, the message moves to the FIFO dead-letter queue with its group and ID.
	e.receive(t, src, 1)
	if got := e.receive(t, src, 1); len(got) != 0 {
		t.Fatal(bodies(got))
	}
	dlq := e.receiveWith(t, gen.ReceiveMessageRequest{QueueUrl: "http://localhost:4750/111/dlq.fifo", MessageSystemAttributeNames: []string{"All"}})
	if bodies(dlq) != "one" || dlq[0].Attributes["MessageGroupId"] != "g" || dlq[0].Attributes["MessageDeduplicationId"] != "same" {
		t.Fatalf("%+v", dlq)
	}
}

func TestFIFOQueuesDropEvents(t *testing.T) {
	e := newEnv(t)
	e.fifo(t, "events.fifo", nil)
	if err := e.s.deliver(context.Background(), events.Event{Subject: "arn:aws:sqs:us-east-1:111:events.fifo", Data: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if e.messageRows(t) != 0 {
		t.Fatal("an event was delivered to a FIFO queue")
	}
}

func TestFIFORecordsExpire(t *testing.T) {
	e := newEnv(t)
	url := e.fifo(t, "q.fifo", map[string]string{"ContentBasedDeduplication": "true"})
	e.sendFIFO(t, url, "x", "g", "")
	e.receiveWith(t, gen.ReceiveMessageRequest{QueueUrl: url, ReceiveRequestAttemptId: "try"})
	e.clock.Advance(5 * time.Minute)
	if err := e.s.expireMessages(context.Background(), scheduler.Timer{}); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.s.db.QueryRow(`SELECT (SELECT count(*) FROM dedup) + (SELECT count(*) FROM receive_attempts)`).Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
}

func TestFIFODatabaseFailures(t *testing.T) {
	for _, tc := range []struct {
		name, sabotage string
		receive        bool
	}{
		{"dedup lookup", "DROP TABLE dedup", false},
		{"dedup record", `CREATE TRIGGER fail BEFORE INSERT ON dedup BEGIN SELECT RAISE(ABORT, 'injected'); END`, false},
		{"attempt lookup", "DROP TABLE receive_attempts", true},
		{"attempt record", `CREATE TRIGGER fail BEFORE INSERT ON receive_attempts BEGIN SELECT RAISE(ABORT, 'injected'); END`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			url := e.fifo(t, "q.fifo", map[string]string{"ContentBasedDeduplication": "true"})
			if tc.receive {
				e.sendFIFO(t, url, "x", "g", "")
			}
			exec(t, e.s.db, tc.sabotage)
			var err error
			if tc.receive {
				_, err = e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: url, ReceiveRequestAttemptId: "try"})
			} else {
				_, err = e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "x", MessageGroupId: "g"})
			}
			if err == nil {
				t.Fatal("expected the database failure")
			}
		})
	}
}
