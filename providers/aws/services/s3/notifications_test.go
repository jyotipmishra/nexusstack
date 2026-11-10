package s3

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// fakeQueues has the queues named, as "account/region/name".
type fakeQueues struct {
	names map[string]bool
	err   error
}

func (f fakeQueues) QueueExists(_ context.Context, account, region, name string) (bool, error) {
	return f.names[account+"/"+region+"/"+name], f.err
}

const queueARN = "arn:aws:sqs:us-east-1:" + account + ":events"

// delivered collects the notification messages the bus delivers, by destination.
type delivered struct {
	messages map[string][]string
}

// notifications gives a bucket a queue destination and returns what's delivered to it.
func (e *env) notifications(t *testing.T) *delivered {
	t.Helper()
	e.s.SetQueues(fakeQueues{names: map[string]bool{account + "/us-east-1/events": true}})
	d := &delivered{messages: map[string][]string{}}
	e.bus.Subscribe("test-notifications", NotificationEvent, func(_ context.Context, ev events.Event) error {
		d.messages[ev.Subject] = append(d.messages[ev.Subject], string(ev.Data))
		return nil
	})
	return d
}

// drain delivers the outbox and returns the event names delivered to the queue since the
// last drain, with each record's key.
func (e *env) drain(t *testing.T, d *delivered) []string {
	t.Helper()
	if _, err := e.bus.Drain(e.ctx); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, body := range d.messages[queueARN] {
		var m struct {
			Event   string
			Records []eventRecord
		}
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatal(err)
		}
		if m.Event != "" {
			names = append(names, m.Event)
		}
		for _, r := range m.Records {
			names = append(names, r.EventName+" "+r.S3.Object.Key)
		}
	}
	d.messages[queueARN] = nil
	return names
}

func queueConfig(id string, events []string, rules ...gen.FilterRule) gen.QueueConfiguration {
	c := gen.QueueConfiguration{Id: id, QueueArn: queueARN, Events: events}
	if len(rules) > 0 {
		c.Filter = &gen.NotificationConfigurationFilter{Key: &gen.S3KeyFilter{FilterRules: rules}}
	}
	return c
}

func (e *env) putNotifications(c *gen.NotificationConfiguration, skip bool) error {
	_, err := e.s.PutBucketNotificationConfiguration(e.ctx, &gen.PutBucketNotificationConfigurationRequest{Bucket: "bkt", NotificationConfiguration: c,
		SkipDestinationValidation: &skip})
	return err
}

func TestBucketNotifications(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	d := e.notifications(t)
	got, err := e.s.GetBucketNotificationConfiguration(e.ctx, &gen.GetBucketNotificationConfigurationRequest{Bucket: "bkt"})
	if err != nil || len(got.QueueConfigurations) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	c := &gen.NotificationConfiguration{QueueConfigurations: []gen.QueueConfiguration{
		queueConfig("all", []string{"s3:ObjectCreated:*", "s3:ObjectRemoved:*", "s3:ObjectTagging:*", "s3:ObjectAcl:Put", "s3:LifecycleExpiration:*",
			"s3:LifecycleTransition"}, gen.FilterRule{Name: "Prefix", Value: "logs/"}, gen.FilterRule{Name: "suffix", Value: ".txt"}),
	}}
	if err := e.putNotifications(c, false); err != nil {
		t.Fatal(err)
	}
	got, _ = e.s.GetBucketNotificationConfiguration(e.ctx, &gen.GetBucketNotificationConfigurationRequest{Bucket: "bkt"})
	if len(got.QueueConfigurations) != 1 || got.QueueConfigurations[0].Filter.Key.FilterRules[0].Value != "logs/" {
		t.Fatalf("%+v", got)
	}
	// Setting a queue destination sends it a test event.
	if names := e.drain(t, d); strings.Join(names, ",") != "s3:TestEvent" {
		t.Fatal(names)
	}

	// Every change to a matching key is reported. Others aren't.
	e.put(t, e.ctx, "bkt", "logs/a b.txt", "x", func(in *gen.PutObjectRequest) { in.Tagging = "k=v" })
	e.put(t, e.ctx, "bkt", "logs/skip.bin", "x")
	e.put(t, e.ctx, "bkt", "other.txt", "x")
	if _, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "logs/copy.txt", CopySource: "bkt/other.txt"}); err != nil {
		t.Fatal(err)
	}
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "logs/big.txt"})
	p := e.uploadPart(t, "logs/big.txt", id, 1, "part")
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "logs/big.txt", UploadId: id, MultipartUpload: completed(p)}); err != nil {
		t.Fatal(err)
	}
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	if _, err := e.s.PutObjectTagging(ctx, &gen.PutObjectTaggingRequest{Bucket: "bkt", Key: "logs/copy.txt", Tagging: tagging("a", "1")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DeleteObjectTagging(e.ctx, &gen.DeleteObjectTaggingRequest{Bucket: "bkt", Key: "logs/copy.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.PutObjectAcl(ctx, &gen.PutObjectAclRequest{Bucket: "bkt", Key: "logs/copy.txt", ACL: "private"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "logs/copy.txt"}); err != nil {
		t.Fatal(err)
	}
	want := "ObjectCreated:Put logs/a+b.txt,ObjectCreated:Copy logs/copy.txt,ObjectCreated:CompleteMultipartUpload logs/big.txt," +
		"ObjectTagging:Put logs/copy.txt,ObjectTagging:Delete logs/copy.txt,ObjectAcl:Put logs/copy.txt,ObjectRemoved:Delete logs/copy.txt"
	if names := e.drain(t, d); strings.Join(names, ",") != want {
		t.Fatalf("%s\nwant %s", strings.Join(names, ","), want)
	}

	// A versioned delete adds a marker, and lifecycle rules report their own events.
	e.setVersioning(t, "bkt", "Enabled")
	v := e.put(t, e.ctx, "bkt", "logs/v.txt", "x").VersionId
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "logs/v.txt"}); err != nil {
		t.Fatal(err)
	}
	e.putLifecycle(t, gen.LifecycleRule{Status: "Enabled", Expiration: &gen.LifecycleExpiration{Days: days(1)},
		Transitions:                 []gen.Transition{{Days: days(0), StorageClass: "GLACIER"}},
		NoncurrentVersionExpiration: &gen.NoncurrentVersionExpiration{NoncurrentDays: days(1)}})
	e.runAt(t, at(2, 0))
	names := e.drain(t, d)
	// Expiration wins over a transition due the same day.
	for _, want := range []string{"ObjectCreated:Put logs/v.txt", "ObjectRemoved:DeleteMarkerCreated logs/v.txt", "LifecycleExpiration:Delete logs/v.txt",
		"LifecycleExpiration:DeleteMarkerCreated logs/a+b.txt"} {
		if !strings.Contains(strings.Join(names, ","), want) {
			t.Errorf("missing %q in %v", want, names)
		}
	}
	e.putLifecycle(t, gen.LifecycleRule{Status: "Enabled", Transitions: []gen.Transition{{Days: days(0), StorageClass: "GLACIER"}}})
	e.put(t, e.ctx, "bkt", "logs/t.txt", "x")
	e.runAt(t, at(3, 0))
	if names := e.drain(t, d); !strings.Contains(strings.Join(names, ","), "LifecycleTransition logs/t.txt") {
		t.Fatal(names, v)
	}
}

func TestNotificationRecord(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	d := e.notifications(t)
	if err := e.putNotifications(&gen.NotificationConfiguration{QueueConfigurations: []gen.QueueConfiguration{queueConfig("cfg", []string{"s3:ObjectCreated:Put"})}}, false); err != nil {
		t.Fatal(err)
	}
	e.drain(t, d)
	e.put(t, e.ctx, "bkt", "k", "hello")
	if _, err := e.bus.Drain(e.ctx); err != nil {
		t.Fatal(err)
	}
	var m struct{ Records []eventRecord }
	if err := json.Unmarshal([]byte(d.messages[queueARN][0]), &m); err != nil {
		t.Fatal(err)
	}
	r := m.Records[0]
	if r.EventVersion != "2.1" || r.EventSource != "aws:s3" || r.AWSRegion != "us-east-1" || r.EventTime != "2026-01-01T00:00:00.000Z" ||
		r.S3.ConfigurationID != "cfg" || r.S3.Bucket.ARN != "arn:aws:s3:::bkt" || r.S3.Bucket.OwnerIdentity["principalId"] != canonicalID(account) ||
		*r.S3.Object.Size != 5 || r.S3.Object.ETag != md5Hex("hello") || r.S3.Object.VersionID != "" || len(r.S3.Object.Sequencer) != 16 {
		t.Fatalf("%+v", r)
	}
}

func TestNotificationErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	q := func(events []string, rules ...gen.FilterRule) *gen.NotificationConfiguration {
		return &gen.NotificationConfiguration{QueueConfigurations: []gen.QueueConfiguration{queueConfig("", events, rules...)}}
	}
	// Without a queue service, no destination validates.
	wantCode(t, e.putNotifications(q([]string{"s3:ObjectCreated:*"}), false), "InvalidArgument", 400)
	e.notifications(t)
	overlapping := q([]string{"s3:ObjectCreated:*"}, gen.FilterRule{Name: "prefix", Value: "a/"})
	overlapping.QueueConfigurations = append(overlapping.QueueConfigurations, queueConfig("", []string{"s3:ObjectCreated:Put"}, gen.FilterRule{Name: "prefix", Value: "a/b"}))
	// A FIFO queue that exists is still refused.
	e.s.SetQueues(fakeQueues{names: map[string]bool{account + "/us-east-1/events": true, account + "/us-east-1/events.fifo": true}})
	for _, tc := range []struct {
		name string
		c    *gen.NotificationConfiguration
	}{
		{"unknown event", q([]string{"s3:ObjectCreated:Everything"})},
		{"no events", q(nil)},
		{"unknown rule", q([]string{"s3:ObjectCreated:*"}, gen.FilterRule{Name: "contains", Value: "x"})},
		{"two prefixes", q([]string{"s3:ObjectCreated:*"}, gen.FilterRule{Name: "prefix", Value: "a"}, gen.FilterRule{Name: "Prefix", Value: "b"})},
		{"overlap", overlapping},
		{"missing queue", &gen.NotificationConfiguration{QueueConfigurations: []gen.QueueConfiguration{{QueueArn: "arn:aws:sqs:us-east-1:" + account + ":nope", Events: []string{"s3:ObjectCreated:*"}}}}},
		{"fifo queue", &gen.NotificationConfiguration{QueueConfigurations: []gen.QueueConfiguration{{QueueArn: "arn:aws:sqs:us-east-1:" + account + ":events.fifo", Events: []string{"s3:ObjectCreated:*"}}}}},
		{"topic", &gen.NotificationConfiguration{TopicConfigurations: []gen.TopicConfiguration{{TopicArn: "arn:aws:sns:us-east-1:" + account + ":t", Events: []string{"s3:ObjectCreated:*"}}}}},
		{"function", &gen.NotificationConfiguration{LambdaFunctionConfigurations: []gen.LambdaFunctionConfiguration{{LambdaFunctionArn: "arn:aws:lambda:us-east-1:" + account + ":function:f", Events: []string{"s3:ObjectCreated:*"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) { wantCode(t, e.putNotifications(tc.c, false), "InvalidArgument", 400) })
	}
	// Overlap needs the filters to overlap too: different prefixes don't, and neither do
	// different event families.
	apart := q([]string{"s3:ObjectCreated:*"}, gen.FilterRule{Name: "prefix", Value: "a/"})
	apart.QueueConfigurations = append(apart.QueueConfigurations, queueConfig("", []string{"s3:ObjectCreated:*"}, gen.FilterRule{Name: "prefix", Value: "b/"}),
		queueConfig("", []string{"s3:ObjectRemoved:*"}, gen.FilterRule{Name: "prefix", Value: "a/"}))
	if err := e.putNotifications(apart, false); err != nil {
		t.Fatal(err)
	}
	// Skipping validation keeps destinations that can't be checked. Nothing is sent to them.
	if err := e.putNotifications(&gen.NotificationConfiguration{TopicConfigurations: []gen.TopicConfiguration{{TopicArn: "arn:aws:sns:us-east-1:" + account + ":t",
		Events: []string{"s3:ObjectCreated:*"}}}, EventBridgeConfiguration: &gen.EventBridgeConfiguration{}}, true); err != nil {
		t.Fatal(err)
	}
	got, _ := e.s.GetBucketNotificationConfiguration(e.ctx, &gen.GetBucketNotificationConfigurationRequest{Bucket: "bkt"})
	if len(got.TopicConfigurations) != 1 || got.EventBridgeConfiguration == nil {
		t.Fatalf("%+v", got)
	}
	e.s.SetQueues(fakeQueues{err: errors.New("broken")})
	wantInternal(t, e.putNotifications(q([]string{"s3:ObjectCreated:*"}), false))
	_, err := e.s.PutBucketNotificationConfiguration(e.ctx, &gen.PutBucketNotificationConfigurationRequest{Bucket: "missing", NotificationConfiguration: q(nil)})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketNotificationConfiguration(e.ctx, &gen.GetBucketNotificationConfigurationRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestNotificationDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.notifications(t)
	c := &gen.NotificationConfiguration{QueueConfigurations: []gen.QueueConfiguration{queueConfig("", []string{"s3:ObjectCreated:*", "s3:ObjectRemoved:*",
		"s3:ObjectTagging:*", "s3:ObjectAcl:Put", "s3:LifecycleExpiration:*", "s3:LifecycleTransition"})}}
	if err := e.putNotifications(c, false); err != nil {
		t.Fatal(err)
	}
	e.put(t, e.ctx, "bkt", "k", "x")
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	// An event that can't be added to the outbox fails the change it reports.
	e.sabotage(t, `CREATE TRIGGER no_outbox BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	wantInternal(t, e.putNotifications(c, false))
	_, err := e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body("x")})
	wantInternal(t, err)
	_, err = e.s.PutObjectTagging(ctx, &gen.PutObjectTaggingRequest{Bucket: "bkt", Key: "k", Tagging: tagging()})
	wantInternal(t, err)
	_, err = e.s.PutObjectAcl(ctx, &gen.PutObjectAclRequest{Bucket: "bkt", Key: "k", ACL: "private"})
	wantInternal(t, err)
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
	e.putLifecycle(t, gen.LifecycleRule{Status: "Enabled", Transitions: []gen.Transition{{Days: days(0), StorageClass: "GLACIER"}}})
	e.setClock(at(1, 0))
	if err := e.s.runLifecycle(e.ctx, scheduler.Timer{}); err == nil {
		t.Fatal("a transition whose event can't be added didn't fail")
	}
	e.setVersioning(t, "bkt", "Enabled")
	e.sabotage(t, `DROP TRIGGER no_outbox`)
	e.put(t, e.ctx, "bkt", "k", "newer")
	e.sabotage(t, `CREATE TRIGGER no_outbox BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	e.putLifecycle(t, gen.LifecycleRule{Status: "Enabled", NoncurrentVersionExpiration: &gen.NoncurrentVersionExpiration{NoncurrentDays: days(1)}})
	e.setClock(at(3, 0))
	if err := e.s.runLifecycle(e.ctx, scheduler.Timer{}); err == nil {
		t.Fatal("an expiration whose event can't be added didn't fail")
	}
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
	// So does a configuration that can't be read, or a bucket table that can't be.
	e.sabotage(t, `DROP TRIGGER no_outbox; UPDATE buckets SET notification = 'not json'`)
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body("x")})
	wantInternal(t, err)
	_, err = e.s.GetBucketNotificationConfiguration(e.ctx, &gen.GetBucketNotificationConfigurationRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `CREATE TRIGGER no_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	wantInternal(t, e.putNotifications(c, false))
	e.sabotage(t, `DROP TRIGGER no_update; ALTER TABLE buckets DROP COLUMN notification`)
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body("x")})
	wantInternal(t, err)
	_, err = e.s.GetBucketNotificationConfiguration(e.ctx, &gen.GetBucketNotificationConfigurationRequest{Bucket: "bkt"})
	wantInternal(t, err)
}
