package sqs

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

func str(v string) gen.MessageAttributeValue {
	return gen.MessageAttributeValue{DataType: "String", StringValue: v}
}

func (e *env) receiveWith(t *testing.T, in gen.ReceiveMessageRequest) []gen.Message {
	t.Helper()
	out, err := e.s.ReceiveMessage(e.ctx, &in)
	if err != nil {
		t.Fatal(err)
	}
	return out.Messages
}

func TestMessageAttributes(t *testing.T) {
	e := newEnv(t)
	e.ctx = kernel.WithPrincipal(e.ctx, kernel.Principal{ID: "AKIDSENDER", Scope: kernel.PrincipalFrom(e.ctx).Scope})
	url := e.create(t, "q", nil)
	attrs := map[string]gen.MessageAttributeValue{
		"trace.id": str("abc"), "trace.span": str("1"), "count": {DataType: "Number.int", StringValue: "42"},
		"blob": {DataType: "Binary", BinaryValue: []byte{0, 1, 2}},
	}
	sent, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "body", MessageAttributes: attrs,
		MessageSystemAttributes: map[string]gen.MessageSystemAttributeValue{"AWSTraceHeader": {DataType: "String", StringValue: "Root=1-abc"}}})
	if err != nil {
		t.Fatal(err)
	}
	if sent.MD5OfMessageAttributes != attributesMD5(attrs) || len(sent.MD5OfMessageAttributes) != 32 || sent.MD5OfMessageSystemAttributes == "" {
		t.Fatalf("%+v", sent)
	}
	e.clock.Advance(time.Second)
	// Only the attributes asked for come back, with the checksum of those.
	got := e.receiveWith(t, gen.ReceiveMessageRequest{QueueUrl: url, MessageAttributeNames: []string{"trace.*", "count"}, VisibilityTimeout: ptr(int32(0)),
		MessageSystemAttributeNames: []string{"SenderId", "SentTimestamp", "ApproximateReceiveCount", "AWSTraceHeader", "DeadLetterQueueSourceArn", "Unknown"}})
	m := got[0]
	if len(m.MessageAttributes) != 3 || m.MessageAttributes["blob"].DataType != "" || m.MD5OfMessageAttributes != attributesMD5(m.MessageAttributes) {
		t.Fatalf("%+v", m)
	}
	sentAt := strconv.FormatInt(e.clock.Now().Add(-time.Second).UnixMilli(), 10)
	if len(m.Attributes) != 4 || m.Attributes["SenderId"] != "AKIDSENDER" || m.Attributes["SentTimestamp"] != sentAt || m.Attributes["ApproximateReceiveCount"] != "1" ||
		m.Attributes["AWSTraceHeader"] != "Root=1-abc" {
		t.Fatalf("%v", m.Attributes)
	}
	// All returns everything, and the first receive time stays as it was.
	firstReceive := strconv.FormatInt(e.clock.Now().UnixMilli(), 10)
	e.clock.Advance(time.Second)
	m = e.receiveWith(t, gen.ReceiveMessageRequest{QueueUrl: url, MessageAttributeNames: []string{"All"}, AttributeNames: []string{"All"}})[0]
	if len(m.MessageAttributes) != 4 || string(m.MessageAttributes["blob"].BinaryValue) != "\x00\x01\x02" || m.MD5OfMessageAttributes != sent.MD5OfMessageAttributes ||
		m.Attributes["ApproximateReceiveCount"] != "2" || m.Attributes["ApproximateFirstReceiveTimestamp"] != firstReceive {
		t.Fatalf("%+v", m)
	}
	// Without names, a message comes back bare.
	e.send(t, url, "plain")
	m = e.receive(t, url, 1)[0]
	if m.MessageAttributes != nil || m.Attributes != nil || m.MD5OfMessageAttributes != "" {
		t.Fatalf("%+v", m)
	}
	// .* is another way to ask for every attribute, and a prefix needs its dot.
	w := wanted{attributes: []string{".*"}}
	if !w.attribute("x") || (wanted{attributes: []string{"trace.*"}}).attribute("tracer") {
		t.Fatal("attribute patterns")
	}
}

func TestMessageGroupOnAStandardQueue(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	if _, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "x", MessageGroupId: "tenant-1"}); err != nil {
		t.Fatal(err)
	}
	if m := e.receiveWith(t, gen.ReceiveMessageRequest{QueueUrl: url, MessageSystemAttributeNames: []string{"MessageGroupId"}})[0]; m.Attributes["MessageGroupId"] != "tenant-1" {
		t.Fatalf("%v", m.Attributes)
	}
}

func TestMessageAttributeValidation(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", map[string]string{"MaximumMessageSize": "1024"})
	many := map[string]gen.MessageAttributeValue{}
	for i := range 11 {
		many["a"+strconv.Itoa(i)] = str("v")
	}
	for _, tc := range []struct {
		attrs map[string]gen.MessageAttributeValue
		want  string
	}{
		{many, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"bad name": str("v")}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"AWS.x": str("v")}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"amazon.x": str("v")}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{".x": str("v")}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"x.": str("v")}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"a..b": str("v")}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"x": {DataType: "Date", StringValue: "v"}}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"x": {DataType: "String." + strings.Repeat("t", 250), StringValue: "v"}}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"x": {DataType: "String", StringValue: "v", StringListValues: []string{"a"}}}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"x": {DataType: "Binary"}}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"x": {DataType: "Binary", BinaryValue: []byte{1}, StringValue: "v"}}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"x": {DataType: "String"}}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"x": {DataType: "String", StringValue: "v", BinaryValue: []byte{1}}}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"x": {DataType: "Number", StringValue: "twelve"}}, "InvalidParameterValue"},
		{map[string]gen.MessageAttributeValue{"x": str("bell\x07")}, "InvalidMessageContents"},
		// Attributes count towards the message size.
		{map[string]gen.MessageAttributeValue{"x": str(strings.Repeat("v", 1020))}, "InvalidParameterValue"},
	} {
		_, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "body", MessageAttributes: tc.attrs})
		wantType(t, err, tc.want)
	}
	for _, sys := range []map[string]gen.MessageSystemAttributeValue{
		{"Other": {DataType: "String", StringValue: "v"}},
		{"AWSTraceHeader": {DataType: "Binary", BinaryValue: []byte{1}}},
		{"AWSTraceHeader": {DataType: "String"}},
	} {
		_, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "body", MessageSystemAttributes: sys})
		wantType(t, err, "InvalidParameterValue")
	}
	// Numbers can have signs, fractions and exponents.
	for _, n := range []string{"-1", "+2.5", ".5", "1e10", "3.0E-2"} {
		if _, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: url, MessageBody: "x",
			MessageAttributes: map[string]gen.MessageAttributeValue{"n": {DataType: "Number", StringValue: n}}}); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
}

func TestChangeMessageVisibility(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	e.send(t, url, "x")
	receipt := e.receive(t, url, 1)[0].ReceiptHandle
	change := func(handle string, timeout int32) error {
		_, err := e.s.ChangeMessageVisibility(e.ctx, &gen.ChangeMessageVisibilityRequest{QueueUrl: url, ReceiptHandle: handle, VisibilityTimeout: &timeout})
		return err
	}
	// Extending the timeout keeps the message hidden past the queue's 30 seconds.
	if err := change(receipt, 120); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Minute)
	if got := e.receive(t, url, 1); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	// A timeout of zero makes it visible at once, after which it isn't in flight.
	if err := change(receipt, 0); err != nil {
		t.Fatal(err)
	}
	wantType(t, change(receipt, 10), "MessageNotInflight")
	receipt = e.receive(t, url, 1)[0].ReceiptHandle
	// A message can stay hidden for 12 hours from its receive, and no longer.
	if err := change(receipt, 7200); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Hour)
	wantType(t, change(receipt, maxVisibility), "InvalidParameterValue")
	if err := change(receipt, maxVisibility-3600); err != nil {
		t.Fatal(err)
	}
	wantType(t, change(receipt, maxVisibility+1), "InvalidParameterValue")
	wantType(t, change("bad", 10), "ReceiptHandleIsInvalid")
	wantType(t, change(strings.Repeat("A", 26), 10), "InvalidParameterValue")
	_, err := e.s.ChangeMessageVisibility(e.ctx, &gen.ChangeMessageVisibilityRequest{QueueUrl: url + "-missing", ReceiptHandle: receipt})
	wantType(t, err, "QueueDoesNotExist")
	// Without a timeout, the message becomes visible.
	if _, err := e.s.ChangeMessageVisibility(e.ctx, &gen.ChangeMessageVisibilityRequest{QueueUrl: url, ReceiptHandle: receipt}); err != nil {
		t.Fatal(err)
	}
	if got := e.receive(t, url, 1); len(got) != 1 {
		t.Fatalf("%v", got)
	}
}

func TestChangeMessageVisibilityDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	e.send(t, url, "x")
	receipt := e.receive(t, url, 1)[0].ReceiptHandle
	exec(t, e.s.db, `CREATE TRIGGER fail BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	if _, err := e.s.ChangeMessageVisibility(e.ctx, &gen.ChangeMessageVisibilityRequest{QueueUrl: url, ReceiptHandle: receipt, VisibilityTimeout: ptr(int32(5))}); err == nil {
		t.Fatal("expected the database failure")
	}
	_, err := e.s.ChangeMessageVisibilityBatch(e.ctx, &gen.ChangeMessageVisibilityBatchRequest{QueueUrl: url,
		Entries: []gen.ChangeMessageVisibilityBatchRequestEntry{{Id: "a", ReceiptHandle: receipt}}})
	if err == nil {
		t.Fatal("expected the database failure")
	}
	exec(t, e.s.db, "DROP TABLE messages")
	if _, err := e.s.ChangeMessageVisibility(e.ctx, &gen.ChangeMessageVisibilityRequest{QueueUrl: url, ReceiptHandle: receipt, VisibilityTimeout: ptr(int32(5))}); err == nil {
		t.Fatal("expected the database failure")
	}
	_, err = e.s.DeleteMessageBatch(e.ctx, &gen.DeleteMessageBatchRequest{QueueUrl: url, Entries: []gen.DeleteMessageBatchRequestEntry{{Id: "a", ReceiptHandle: receipt}}})
	if err == nil {
		t.Fatal("expected the database failure")
	}
}

func TestSendMessageBatch(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	out, err := e.s.SendMessageBatch(e.ctx, &gen.SendMessageBatchRequest{QueueUrl: url, Entries: []gen.SendMessageBatchRequestEntry{
		{Id: "one", MessageBody: "first", MessageAttributes: map[string]gen.MessageAttributeValue{"k": str("v")}},
		{Id: "two", MessageBody: "second", DelaySeconds: ptr(int32(60))},
		{Id: "bad", MessageBody: "x", DelaySeconds: ptr(int32(901))},
		{Id: "empty"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Successful) != 2 || out.Successful[0].Id != "one" || out.Successful[0].MD5OfMessageBody != checksum("first") || out.Successful[0].MD5OfMessageAttributes == "" ||
		out.Successful[1].MessageId == "" {
		t.Fatalf("%+v", out.Successful)
	}
	if len(out.Failed) != 2 || out.Failed[0].Id != "bad" || out.Failed[0].Code != "InvalidParameterValue" || !*out.Failed[0].SenderFault ||
		out.Failed[1].Code != "MissingParameter" {
		t.Fatalf("%+v", out.Failed)
	}
	if got := e.receive(t, url, 10); len(got) != 1 || got[0].Body != "first" {
		t.Fatalf("%v", got)
	}
	// The delayed message appears after its delay, beside the first, whose visibility has lapsed.
	e.clock.Advance(time.Minute)
	if got := e.receive(t, url, 10); len(got) != 2 || got[1].Body != "second" {
		t.Fatalf("%v", got)
	}
}

func TestBatchValidation(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", map[string]string{"MaximumMessageSize": "1024"})
	entries := func(ids ...string) []gen.SendMessageBatchRequestEntry {
		var out []gen.SendMessageBatchRequestEntry
		for _, id := range ids {
			out = append(out, gen.SendMessageBatchRequestEntry{Id: id, MessageBody: "x"})
		}
		return out
	}
	eleven := strings.Split("a b c d e f g h i j k", " ")
	for _, tc := range []struct {
		entries []gen.SendMessageBatchRequestEntry
		want    string
	}{
		{nil, "EmptyBatchRequest"},
		{entries(eleven...), "TooManyEntriesInBatchRequest"},
		{entries("bad id"), "InvalidBatchEntryId"},
		{entries("a", "a"), "BatchEntryIdsNotDistinct"},
		{[]gen.SendMessageBatchRequestEntry{{Id: "a", MessageBody: strings.Repeat("x", 600)}, {Id: "b", MessageBody: strings.Repeat("x", 600)}}, "BatchRequestTooLong"},
	} {
		_, err := e.s.SendMessageBatch(e.ctx, &gen.SendMessageBatchRequest{QueueUrl: url, Entries: tc.entries})
		wantType(t, err, tc.want)
	}
	_, err := e.s.SendMessageBatch(e.ctx, &gen.SendMessageBatchRequest{QueueUrl: url + "-missing", Entries: entries("a")})
	wantType(t, err, "QueueDoesNotExist")
	_, err = e.s.DeleteMessageBatch(e.ctx, &gen.DeleteMessageBatchRequest{QueueUrl: url + "-missing"})
	wantType(t, err, "QueueDoesNotExist")
	_, err = e.s.DeleteMessageBatch(e.ctx, &gen.DeleteMessageBatchRequest{QueueUrl: url})
	wantType(t, err, "EmptyBatchRequest")
	_, err = e.s.ChangeMessageVisibilityBatch(e.ctx, &gen.ChangeMessageVisibilityBatchRequest{QueueUrl: url + "-missing"})
	wantType(t, err, "QueueDoesNotExist")
	_, err = e.s.ChangeMessageVisibilityBatch(e.ctx, &gen.ChangeMessageVisibilityBatchRequest{QueueUrl: url})
	wantType(t, err, "EmptyBatchRequest")

	// A batch that can't be stored fails as a whole.
	exec(t, e.s.db, "DROP TABLE messages")
	if _, err := e.s.SendMessageBatch(e.ctx, &gen.SendMessageBatchRequest{QueueUrl: url, Entries: entries("a")}); err == nil {
		t.Fatal("expected the database failure")
	}
}

func TestDeleteAndChangeBatches(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", nil)
	e.send(t, url, "one")
	e.send(t, url, "two")
	got := e.receive(t, url, 2)
	changed, err := e.s.ChangeMessageVisibilityBatch(e.ctx, &gen.ChangeMessageVisibilityBatchRequest{QueueUrl: url, Entries: []gen.ChangeMessageVisibilityBatchRequestEntry{
		{Id: "a", ReceiptHandle: got[0].ReceiptHandle, VisibilityTimeout: ptr(int32(0))},
		{Id: "b", ReceiptHandle: "bad"},
	}})
	if err != nil || len(changed.Successful) != 1 || changed.Successful[0].Id != "a" || len(changed.Failed) != 1 || changed.Failed[0].Code != "ReceiptHandleIsInvalid" {
		t.Fatalf("%+v %v", changed, err)
	}
	again := e.receive(t, url, 1)
	deleted, err := e.s.DeleteMessageBatch(e.ctx, &gen.DeleteMessageBatchRequest{QueueUrl: url, Entries: []gen.DeleteMessageBatchRequestEntry{
		{Id: "a", ReceiptHandle: again[0].ReceiptHandle}, {Id: "b", ReceiptHandle: got[1].ReceiptHandle}, {Id: "c", ReceiptHandle: "bad"},
	}})
	if err != nil || len(deleted.Successful) != 2 || len(deleted.Failed) != 1 || deleted.Failed[0].Id != "c" {
		t.Fatalf("%+v %v", deleted, err)
	}
	if e.messageRows(t) != 0 {
		t.Fatal("messages left")
	}
}

func TestDeadLetterQueue(t *testing.T) {
	e := newEnv(t)
	dlq := e.create(t, "dlq", nil)
	src := e.create(t, "src", map[string]string{"RedrivePolicy": redrive("dlq", "2"), "VisibilityTimeout": "0"})
	if _, err := e.s.SendMessage(e.ctx, &gen.SendMessageRequest{QueueUrl: src, MessageBody: "poison", MessageAttributes: map[string]gen.MessageAttributeValue{"k": str("v")}}); err != nil {
		t.Fatal(err)
	}
	e.send(t, src, "fine")
	sentAt := e.clock.Now().UnixMilli()
	// Each message can be received twice. On the third receive, the one received twice
	// moves to the dead-letter queue.
	first := e.receive(t, src, 1)[0]
	if first.Body != "poison" {
		t.Fatal(first.Body)
	}
	e.receive(t, src, 1)
	e.clock.Advance(time.Second)
	fine := e.receive(t, src, 10)
	if len(fine) != 1 || fine[0].Body != "fine" {
		t.Fatalf("%v", fine)
	}
	if _, err := e.s.DeleteMessage(e.ctx, &gen.DeleteMessageRequest{QueueUrl: src, ReceiptHandle: fine[0].ReceiptHandle}); err != nil {
		t.Fatal(err)
	}
	moved := e.receiveWith(t, gen.ReceiveMessageRequest{QueueUrl: dlq, AttributeNames: []string{"All"}, MessageAttributeNames: []string{"All"}})
	if len(moved) != 1 || moved[0].MessageId != first.MessageId || moved[0].Body != "poison" || moved[0].MessageAttributes["k"].StringValue != "v" ||
		moved[0].Attributes["DeadLetterQueueSourceArn"] != "arn:aws:sqs:us-east-1:111:src" || moved[0].Attributes["SentTimestamp"] != strconv.FormatInt(sentAt, 10) ||
		moved[0].Attributes["ApproximateReceiveCount"] != "1" {
		t.Fatalf("%+v", moved)
	}
	// With the dead-letter queue gone, messages stay where they are.
	if _, err := e.s.DeleteQueue(e.ctx, &gen.DeleteQueueRequest{QueueUrl: dlq}); err != nil {
		t.Fatal(err)
	}
	e.send(t, src, "stays")
	for range 3 {
		if got := e.receive(t, src, 1); len(got) != 1 || got[0].Body != "stays" {
			t.Fatalf("%v", got)
		}
	}
}

func TestDeadLetterQueueDatabaseFailures(t *testing.T) {
	for _, sabotage := range []string{
		`UPDATE queues SET visibility = 'x' WHERE name = 'dlq'`,
		`CREATE TRIGGER fail BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'injected'); END`,
		`CREATE TRIGGER fail BEFORE DELETE ON messages BEGIN SELECT RAISE(ABORT, 'injected'); END`,
	} {
		e := newEnv(t)
		e.create(t, "dlq", nil)
		src := e.create(t, "src", map[string]string{"RedrivePolicy": redrive("dlq", "1"), "VisibilityTimeout": "0"})
		e.send(t, src, "poison")
		e.receive(t, src, 1)
		exec(t, e.s.db, sabotage)
		if _, err := e.s.ReceiveMessage(e.ctx, &gen.ReceiveMessageRequest{QueueUrl: src}); err == nil {
			t.Fatalf("%s: expected the database failure", sabotage)
		}
	}
}

func TestZeroVisibilityReturnsEachMessageOnce(t *testing.T) {
	e := newEnv(t)
	url := e.create(t, "q", map[string]string{"VisibilityTimeout": "0"})
	e.send(t, url, "one")
	e.send(t, url, "two")
	if got := e.receive(t, url, 10); len(got) != 2 || got[0].Body != "one" || got[1].Body != "two" {
		t.Fatalf("%v", got)
	}
}
