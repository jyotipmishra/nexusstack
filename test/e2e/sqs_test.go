package e2e

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go"

	"github.com/jyotipmishra/nexusstack/internal/nexustest"
)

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
	_, err := c.CancelMessageMoveTask(ctx, &sqs.CancelMessageMoveTaskInput{TaskHandle: aws.String("handle")})
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "NotImplemented" || !strings.Contains(api.ErrorMessage(), "isn't implemented in NexusStack") {
		t.Fatalf("err = %v", err)
	}
}

func TestSDKQueueAttributesTagsAndPermissions(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := client(nx.Endpoint), context.Background()
	dlq, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("orders-dlq")})
	if err != nil {
		t.Fatal(err)
	}
	dlqAttrs, err := c.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: dlq.QueueUrl, AttributeNames: []types.QueueAttributeName{types.QueueAttributeNameQueueArn}})
	if err != nil {
		t.Fatal(err)
	}
	dlqArn := dlqAttrs.Attributes["QueueArn"]
	redrive := `{"deadLetterTargetArn":"` + dlqArn + `","maxReceiveCount":3}`
	q, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("orders"), Tags: map[string]string{"team": "payments"},
		Attributes: map[string]string{"RedrivePolicy": redrive}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{QueueUrl: q.QueueUrl, Attributes: map[string]string{"VisibilityTimeout": "90"}}); err != nil {
		t.Fatal(err)
	}
	attrs, err := c.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: q.QueueUrl, AttributeNames: []types.QueueAttributeName{types.QueueAttributeNameAll}})
	if err != nil || attrs.Attributes["VisibilityTimeout"] != "90" || attrs.Attributes["RedrivePolicy"] != redrive || attrs.Attributes["ApproximateNumberOfMessages"] != "0" {
		t.Fatalf("%v %v", attrs, err)
	}
	sources, err := c.ListDeadLetterSourceQueues(ctx, &sqs.ListDeadLetterSourceQueuesInput{QueueUrl: dlq.QueueUrl})
	if err != nil || len(sources.QueueUrls) != 1 || sources.QueueUrls[0] != aws.ToString(q.QueueUrl) {
		t.Fatalf("%+v %v", sources, err)
	}
	_, err = c.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{QueueUrl: q.QueueUrl, Attributes: map[string]string{"VisibilityTimeout": "never"}})
	var invalid *types.InvalidAttributeValue
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want a typed InvalidAttributeValue", err)
	}

	if _, err := c.TagQueue(ctx, &sqs.TagQueueInput{QueueUrl: q.QueueUrl, Tags: map[string]string{"env": "dev"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UntagQueue(ctx, &sqs.UntagQueueInput{QueueUrl: q.QueueUrl, TagKeys: []string{"team"}}); err != nil {
		t.Fatal(err)
	}
	tags, err := c.ListQueueTags(ctx, &sqs.ListQueueTagsInput{QueueUrl: q.QueueUrl})
	if err != nil || len(tags.Tags) != 1 || tags.Tags["env"] != "dev" {
		t.Fatalf("%+v %v", tags, err)
	}

	if _, err := c.AddPermission(ctx, &sqs.AddPermissionInput{QueueUrl: q.QueueUrl, Label: aws.String("partner"), AWSAccountIds: []string{"222222222222"},
		Actions: []string{"SendMessage"}}); err != nil {
		t.Fatal(err)
	}
	policy, err := c.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: q.QueueUrl, AttributeNames: []types.QueueAttributeName{types.QueueAttributeNamePolicy}})
	if err != nil || !strings.Contains(policy.Attributes["Policy"], `"Sid":"partner"`) {
		t.Fatalf("%v %v", policy, err)
	}
	if _, err := c.RemovePermission(ctx, &sqs.RemovePermissionInput{QueueUrl: q.QueueUrl, Label: aws.String("partner")}); err != nil {
		t.Fatal(err)
	}
}

func TestSDKMessageAttributesBatchesAndDeadLetters(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := client(nx.Endpoint), context.Background()
	dlq, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("jobs-dlq")})
	if err != nil {
		t.Fatal(err)
	}
	q, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("jobs"), Attributes: map[string]string{
		"RedrivePolicy": `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:000000000000:jobs-dlq","maxReceiveCount":1}`}})
	if err != nil {
		t.Fatal(err)
	}
	// The SDK checks the body and attribute checksums of sends and receives itself.
	attrs := map[string]types.MessageAttributeValue{
		"kind":     {DataType: aws.String("String"), StringValue: aws.String("resize")},
		"priority": {DataType: aws.String("Number"), StringValue: aws.String("5")},
		"thumb":    {DataType: aws.String("Binary"), BinaryValue: []byte{0xff, 0xd8}},
	}
	if _, err := c.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: q.QueueUrl, MessageBody: aws.String("image-1"), MessageAttributes: attrs}); err != nil {
		t.Fatal(err)
	}
	batch, err := c.SendMessageBatch(ctx, &sqs.SendMessageBatchInput{QueueUrl: q.QueueUrl, Entries: []types.SendMessageBatchRequestEntry{
		{Id: aws.String("a"), MessageBody: aws.String("image-2"), MessageAttributes: attrs},
		{Id: aws.String("b"), MessageBody: aws.String("image-3"), DelaySeconds: 901},
	}})
	if err != nil || len(batch.Successful) != 1 || len(batch.Failed) != 1 || aws.ToString(batch.Failed[0].Id) != "b" {
		t.Fatalf("%+v %v", batch, err)
	}
	got, err := c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: q.QueueUrl, MaxNumberOfMessages: 10, MessageAttributeNames: []string{"All"},
		MessageSystemAttributeNames: []types.MessageSystemAttributeName{types.MessageSystemAttributeNameAll}})
	if err != nil || len(got.Messages) != 2 || aws.ToString(got.Messages[0].MessageAttributes["kind"].StringValue) != "resize" ||
		got.Messages[0].Attributes["ApproximateReceiveCount"] != "1" {
		t.Fatalf("%+v %v", got, err)
	}
	// One message is handed back at once, and the other deleted.
	changed, err := c.ChangeMessageVisibilityBatch(ctx, &sqs.ChangeMessageVisibilityBatchInput{QueueUrl: q.QueueUrl,
		Entries: []types.ChangeMessageVisibilityBatchRequestEntry{{Id: aws.String("a"), ReceiptHandle: got.Messages[0].ReceiptHandle, VisibilityTimeout: 0}}})
	if err != nil || len(changed.Successful) != 1 {
		t.Fatalf("%+v %v", changed, err)
	}
	deleted, err := c.DeleteMessageBatch(ctx, &sqs.DeleteMessageBatchInput{QueueUrl: q.QueueUrl,
		Entries: []types.DeleteMessageBatchRequestEntry{{Id: aws.String("b"), ReceiptHandle: got.Messages[1].ReceiptHandle}}})
	if err != nil || len(deleted.Successful) != 1 {
		t.Fatalf("%+v %v", deleted, err)
	}
	// Received once already, the message moves to the dead-letter queue on its next receive.
	again, err := c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: q.QueueUrl})
	if err != nil || len(again.Messages) != 0 {
		t.Fatalf("%+v %v", again, err)
	}
	dead, err := c.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: dlq.QueueUrl, MessageAttributeNames: []string{"All"},
		MessageSystemAttributeNames: []types.MessageSystemAttributeName{types.MessageSystemAttributeNameDeadLetterQueueSourceArn}})
	if err != nil || len(dead.Messages) != 1 || aws.ToString(dead.Messages[0].Body) != "image-1" ||
		dead.Messages[0].Attributes["DeadLetterQueueSourceArn"] != "arn:aws:sqs:us-east-1:000000000000:jobs" {
		t.Fatalf("%+v %v", dead, err)
	}
	if _, err := c.ChangeMessageVisibility(ctx, &sqs.ChangeMessageVisibilityInput{QueueUrl: dlq.QueueUrl, ReceiptHandle: dead.Messages[0].ReceiptHandle,
		VisibilityTimeout: 300}); err != nil {
		t.Fatal(err)
	}
}
