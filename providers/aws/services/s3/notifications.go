package s3

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// NotificationEvent is the outbox event type of a message for a bucket's notification
// destination. Its subject is the destination's ARN, and its data the message body.
const NotificationEvent = "aws.s3.notification"

// Queues tells S3 whether a queue exists, so it can check a notification destination.
type Queues interface {
	QueueExists(ctx context.Context, account, region, name string) (bool, error)
}

// SetQueues gives S3 the queue service its notifications go to.
func (s *Service) SetQueues(q Queues) { s.queues = q }

// notificationEvents are the event types a configuration can name.
var notificationEvents = []string{
	"s3:ReducedRedundancyLostObject", "s3:ObjectCreated:*", "s3:ObjectCreated:Put", "s3:ObjectCreated:Post", "s3:ObjectCreated:Copy",
	"s3:ObjectCreated:CompleteMultipartUpload", "s3:ObjectRemoved:*", "s3:ObjectRemoved:Delete", "s3:ObjectRemoved:DeleteMarkerCreated",
	"s3:ObjectRestore:*", "s3:ObjectRestore:Post", "s3:ObjectRestore:Completed", "s3:ObjectRestore:Delete", "s3:Replication:*",
	"s3:Replication:OperationFailedReplication", "s3:Replication:OperationNotTracked", "s3:Replication:OperationMissedThreshold",
	"s3:Replication:OperationReplicatedAfterThreshold", "s3:LifecycleTransition", "s3:IntelligentTiering", "s3:ObjectAcl:Put",
	"s3:LifecycleExpiration:*", "s3:LifecycleExpiration:Delete", "s3:LifecycleExpiration:DeleteMarkerCreated", "s3:ObjectTagging:*",
	"s3:ObjectTagging:Put", "s3:ObjectTagging:Delete",
}

// destination is one notification configuration, whatever kind of destination it names.
type destination struct {
	id, arn string
	events  []string
	filter  *gen.NotificationConfigurationFilter
}

func destinations(c *gen.NotificationConfiguration) []destination {
	var out []destination
	for _, q := range c.QueueConfigurations {
		out = append(out, destination{q.Id, q.QueueArn, q.Events, q.Filter})
	}
	for _, t := range c.TopicConfigurations {
		out = append(out, destination{t.Id, t.TopicArn, t.Events, t.Filter})
	}
	for _, l := range c.LambdaFunctionConfigurations {
		out = append(out, destination{l.Id, l.LambdaFunctionArn, l.Events, l.Filter})
	}
	return out
}

// keyFilter returns a filter's prefix and suffix, failing if either is given twice or the
// filter names anything else.
func keyFilter(f *gen.NotificationConfigurationFilter) (prefix, suffix string, err error) {
	if f == nil || f.Key == nil {
		return "", "", nil
	}
	seen := map[string]bool{}
	for _, r := range f.Key.FilterRules {
		name := strings.ToLower(r.Name)
		switch {
		case name != "prefix" && name != "suffix":
			return "", "", invalidArgument("filter rule name must be either prefix or suffix")
		case seen[name]:
			return "", "", invalidArgument("Cannot specify more than one " + name + " rule in a filter.")
		case name == "prefix":
			prefix = r.Value
		default:
			suffix = r.Value
		}
		seen[name] = true
	}
	return prefix, suffix, nil
}

// eventMatches reports whether a configured event type covers an event, as s3:ObjectCreated:*
// covers s3:ObjectCreated:Put.
func eventMatches(configured, event string) bool {
	family, wild := strings.CutSuffix(configured, "*")
	return configured == event || wild && strings.HasPrefix(event, family)
}

// overlap reports whether two configurations, whose filters are valid, can match the same
// event for the same key.
func overlap(a, b destination) bool {
	shared := slices.ContainsFunc(a.events, func(x string) bool {
		return slices.ContainsFunc(b.events, func(y string) bool { return eventMatches(x, y) || eventMatches(y, x) })
	})
	ap, as, _ := keyFilter(a.filter)
	bp, bs, _ := keyFilter(b.filter)
	prefixes := strings.HasPrefix(ap, bp) || strings.HasPrefix(bp, ap)
	suffixes := strings.HasSuffix(as, bs) || strings.HasSuffix(bs, as)
	return shared && prefixes && suffixes
}

// checkNotifications validates a notification configuration as S3 does, and its
// destinations unless asked not to.
func (s *Service) checkNotifications(ctx context.Context, c *gen.NotificationConfiguration, skipDestinations bool) error {
	all := destinations(c)
	for _, d := range all {
		if len(d.events) == 0 || slices.ContainsFunc(d.events, func(e string) bool { return !slices.Contains(notificationEvents, e) }) {
			return invalidArgument("The event is not supported for notifications")
		}
		if _, _, err := keyFilter(d.filter); err != nil {
			return err
		}
	}
	for i, d := range all {
		for _, other := range all[i+1:] {
			if overlap(d, other) {
				return invalidArgument("Configurations overlap. Configurations on the same bucket cannot share a common event type.")
			}
		}
	}
	if skipDestinations {
		return nil
	}
	for _, d := range all {
		ok, err := s.destinationExists(ctx, d.arn)
		if err != nil {
			return err
		}
		if !ok {
			e := invalidArgument("Unable to validate the following destination configurations")
			e.Fields = map[string]any{"ArgumentName": d.arn, "ArgumentValue": "The destination doesn't exist or isn't supported here yet."}
			return e
		}
	}
	return nil
}

// destinationExists reports whether a destination exists. Only SQS queues can be
// destinations here, because SNS and Lambda aren't built yet. As on AWS, FIFO queues can't be.
func (s *Service) destinationExists(ctx context.Context, arn string) (bool, error) {
	parts := strings.Split(arn, ":")
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "sqs" || strings.HasSuffix(parts[5], ".fifo") || s.queues == nil {
		return false, nil
	}
	return s.queues.QueueExists(ctx, parts[4], parts[3], parts[5])
}

// PutBucketNotificationConfiguration replaces a bucket's notification configuration. Each
// queue it names gets a test event, as on S3.
func (s *Service) PutBucketNotificationConfiguration(ctx context.Context, in *gen.PutBucketNotificationConfigurationRequest) (*gen.Unit, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	c := in.NotificationConfiguration
	if err := s.checkNotifications(ctx, c, in.SkipDestinationValidation != nil && *in.SkipDestinationValidation); err != nil {
		return nil, err
	}
	text, _ := json.Marshal(c) // It holds only strings.
	now := s.clock.Now()
	test, _ := json.Marshal(map[string]string{"Service": "Amazon S3", "Event": "s3:TestEvent", "Time": now.UTC().Format(eventTime),
		"Bucket": b.name, "RequestId": requestID(), "HostId": requestID()})
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE buckets SET notification = ? WHERE name = ?`, string(text), in.Bucket); err != nil {
			return err
		}
		for _, q := range c.QueueConfigurations {
			if err := events.Append(ctx, tx, events.New("aws.s3", NotificationEvent, q.QueueArn, test, now)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.bus.Notify()
	return &gen.Unit{}, nil
}

// GetBucketNotificationConfiguration returns a bucket's notification configuration, which is
// empty if it has none.
func (s *Service) GetBucketNotificationConfiguration(ctx context.Context, in *gen.GetBucketNotificationConfigurationRequest) (*gen.NotificationConfiguration, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	var text string
	if err := s.db.QueryRowContext(ctx, `SELECT notification FROM buckets WHERE name = ?`, in.Bucket).Scan(&text); err != nil {
		return nil, err
	}
	out := &gen.NotificationConfiguration{}
	if text == "" {
		return out, nil
	}
	return out, json.Unmarshal([]byte(text), out)
}

// eventTime is how S3 events write times: ISO 8601 with milliseconds.
const eventTime = "2006-01-02T15:04:05.000Z"

func requestID() string { return rand.Text()[:16] }

// eventRecord is one record of an S3 event message, in S3's event format, version 2.1.
type eventRecord struct {
	EventVersion string            `json:"eventVersion"`
	EventSource  string            `json:"eventSource"`
	AWSRegion    string            `json:"awsRegion"`
	EventTime    string            `json:"eventTime"`
	EventName    string            `json:"eventName"`
	UserIdentity map[string]string `json:"userIdentity"`
	Request      map[string]string `json:"requestParameters"`
	Response     map[string]string `json:"responseElements"`
	S3           eventS3           `json:"s3"`
}

type eventS3 struct {
	SchemaVersion   string      `json:"s3SchemaVersion"`
	ConfigurationID string      `json:"configurationId"`
	Bucket          eventBucket `json:"bucket"`
	Object          eventObject `json:"object"`
}

type eventBucket struct {
	Name          string            `json:"name"`
	OwnerIdentity map[string]string `json:"ownerIdentity"`
	ARN           string            `json:"arn"`
}

type eventObject struct {
	Key       string `json:"key"`
	Size      *int64 `json:"size,omitempty"`
	ETag      string `json:"eTag,omitempty"`
	VersionID string `json:"versionId,omitempty"`
	Sequencer string `json:"sequencer"`
}

// notify adds a message to the outbox, in the caller's transaction, for each queue of the
// bucket's notification configuration that the event and the key match. Topics and
// functions get nothing, because SNS and Lambda aren't built yet.
func (s *Service) notify(ctx context.Context, tx *sql.Tx, event string, o object) error {
	var text, account, region, versioning string
	err := tx.QueryRowContext(ctx, `SELECT notification, account, region, versioning FROM buckets WHERE name = ?`, o.bucket).
		Scan(&text, &account, &region, &versioning)
	if errors.Is(err, sql.ErrNoRows) || err == nil && text == "" {
		return nil // A bucket deleted meanwhile has nobody to notify.
	}
	if err != nil {
		return err
	}
	var c gen.NotificationConfiguration
	if err := json.Unmarshal([]byte(text), &c); err != nil {
		return err
	}
	now := s.clock.Now()
	for _, q := range c.QueueConfigurations {
		prefix, suffix, _ := keyFilter(q.Filter) // Validated when the configuration was set.
		matched := slices.ContainsFunc(q.Events, func(e string) bool { return eventMatches(e, "s3:"+event) })
		if !matched || !strings.HasPrefix(o.key, prefix) || !strings.HasSuffix(o.key, suffix) {
			continue
		}
		// Keys are form-encoded, as S3 writes them, but keep their slashes.
		obj := eventObject{Key: strings.ReplaceAll(url.QueryEscape(o.key), "%2F", "/"), VersionID: reportedVersion(versioning, o.version), Sequencer: fmt.Sprintf("%016X", now.UnixNano())}
		if strings.HasPrefix(event, "ObjectCreated") || strings.HasPrefix(event, "ObjectTagging") || event == "ObjectAcl:Put" || event == "LifecycleTransition" {
			size := o.size
			obj.Size, obj.ETag = &size, o.etag
		}
		owner := map[string]string{"principalId": canonicalID(account)}
		record := eventRecord{EventVersion: "2.1", EventSource: "aws:s3", AWSRegion: region, EventTime: now.UTC().Format(eventTime), EventName: event,
			UserIdentity: owner, Request: map[string]string{"sourceIPAddress": "127.0.0.1"},
			Response: map[string]string{"x-amz-request-id": requestID(), "x-amz-id-2": requestID()},
			S3:       eventS3{SchemaVersion: "1.0", ConfigurationID: q.Id, Bucket: eventBucket{Name: o.bucket, OwnerIdentity: owner, ARN: "arn:aws:s3:::" + o.bucket}, Object: obj}}
		body, _ := json.Marshal(map[string][]eventRecord{"Records": {record}}) // It holds only strings and numbers.
		if err := events.Append(ctx, tx, events.New("aws.s3", NotificationEvent, q.QueueArn, body, now)); err != nil {
			return err
		}
	}
	return nil
}
