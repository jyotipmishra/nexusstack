package sqs

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

const (
	defaultMaxSize  = 1 << 20 // 1 MiB, which is also the most SQS takes.
	minMaxSize      = 1024
	defaultKMSReuse = 300
	minKMSReuse     = 60
	maxKMSReuse     = 86400
	maxReceiveCount = 1000
	// maxRedriveSources is the most queues a redrive allow policy can name.
	maxRedriveSources = 10
)

// attributeColumns are the queues columns that hold the attributes, in the order
// attributes.values lists them.
const attributeColumns = `visibility, delay, retention, wait, max_size, policy, redrive_policy, redrive_allow_policy, kms_key, kms_reuse, sqs_sse,
	fifo, content_dedup, dedup_scope, throughput`

// attributes are a queue's settable attributes. Policies are kept as JSON: the access
// policy as sent, and the redrive policies in the form SQS returns them.
type attributes struct {
	visibility, delay, retention, wait, maxSize int32
	policy, redrive, redriveAllow               string
	kmsKey                                      string
	kmsReuse                                    int32
	sqsSSE                                      bool
	// A FIFO queue deduplicates within a scope, the queue or the message group, by ID or,
	// with content-based deduplication, by body. The throughput limit is kept, not modelled.
	fifo, contentDedup     bool
	dedupScope, throughput string
}

// defaultAttributes are a new queue's attributes. As on AWS, it's encrypted with SQS-owned keys.
func defaultAttributes() attributes {
	return attributes{visibility: defaultVisibility, retention: defaultRetention, maxSize: defaultMaxSize, kmsReuse: defaultKMSReuse, sqsSSE: true,
		dedupScope: scopeQueue, throughput: perQueue}
}

func (a attributes) values() []any {
	return []any{a.visibility, a.delay, a.retention, a.wait, a.maxSize, a.policy, a.redrive, a.redriveAllow, a.kmsKey, a.kmsReuse, a.sqsSSE,
		a.fifo, a.contentDedup, a.dedupScope, a.throughput}
}

// targets are where a row of attributeColumns is scanned to.
func (a *attributes) targets() []any {
	return []any{&a.visibility, &a.delay, &a.retention, &a.wait, &a.maxSize, &a.policy, &a.redrive, &a.redriveAllow, &a.kmsKey, &a.kmsReuse, &a.sqsSSE,
		&a.fifo, &a.contentDedup, &a.dedupScope, &a.throughput}
}

// The values of DeduplicationScope and FifoThroughputLimit.
const (
	scopeQueue        = "queue"
	scopeGroup        = "messageGroup"
	perQueue          = "perQueue"
	perMessageGroupID = "perMessageGroupId"
)

// readOnlyAttributes are reported by GetQueueAttributes but can't be set.
var readOnlyAttributes = []string{"ApproximateNumberOfMessages", "ApproximateNumberOfMessagesNotVisible", "ApproximateNumberOfMessagesDelayed",
	"CreatedTimestamp", "LastModifiedTimestamp", "QueueArn"}

// settableAttributes are the attributes CreateQueue and SetQueueAttributes take.
var settableAttributes = []string{"DelaySeconds", "MaximumMessageSize", "MessageRetentionPeriod", "Policy", "ReceiveMessageWaitTimeSeconds",
	"VisibilityTimeout", "RedrivePolicy", "RedriveAllowPolicy", "KmsMasterKeyId", "KmsDataKeyReusePeriodSeconds", "SqsManagedSseEnabled"}

// fifoAttributes belong to FIFO queues. Standard queues neither take nor report them.
var fifoAttributes = []string{"FifoQueue", "ContentBasedDeduplication", "DeduplicationScope", "FifoThroughputLimit"}

// checkFIFOAttributes refuses FIFO attributes for a standard queue, as AWS doesn't know them
// there. FifoQueue=false is allowed, since it describes a standard queue.
func checkFIFOAttributes(a attributes, attrs map[string]string) error {
	if a.fifo {
		return nil
	}
	for _, name := range fifoAttributes[1:] {
		if _, ok := attrs[name]; ok {
			return unknownAttribute(name)
		}
	}
	return nil
}

func parseBool(name, value string) (bool, error) {
	b, err := strconv.ParseBool(value)
	if err != nil {
		return false, invalidValue(name)
	}
	return b, nil
}

func parseChoice(name, value string, choices ...string) (string, error) {
	if !slices.Contains(choices, value) {
		return "", invalidValue(name)
	}
	return value, nil
}

func invalidValue(name string) error {
	return gen.NewInvalidAttributeValueError("Invalid value for the parameter " + name + ".")
}

func unknownAttribute(name string) error {
	return gen.NewInvalidAttributeNameError("Unknown Attribute " + name + ".")
}

func parseNumber(name, value string, low, high int32) (int32, error) {
	n, err := strconv.ParseInt(value, 10, 32)
	if err != nil || n < int64(low) || n > int64(high) {
		return 0, invalidValue(name)
	}
	return int32(n), nil
}

// redrivePolicy is a queue's dead-letter queue and how many receives send a message there.
type redrivePolicy struct {
	DeadLetterTargetArn string `json:"deadLetterTargetArn"`
	MaxReceiveCount     int32  `json:"maxReceiveCount"`
}

// parseRedrive reads a redrive policy, whose count may be sent as a number or a string.
func parseRedrive(value string) (string, error) {
	var in struct {
		DeadLetterTargetArn string          `json:"deadLetterTargetArn"`
		MaxReceiveCount     json.RawMessage `json:"maxReceiveCount"`
	}
	if err := json.Unmarshal([]byte(value), &in); err != nil {
		return "", invalidValue("RedrivePolicy")
	}
	count, err := parseNumber("RedrivePolicy", strings.Trim(string(in.MaxReceiveCount), `"`), 1, maxReceiveCount)
	if err != nil || splitArn(in.DeadLetterTargetArn) == nil {
		return "", invalidValue("RedrivePolicy")
	}
	out, _ := json.Marshal(redrivePolicy{DeadLetterTargetArn: in.DeadLetterTargetArn, MaxReceiveCount: count}) // Only strings and numbers.
	return string(out), nil
}

// redriveAllowPolicy says which queues may use a queue as their dead-letter queue.
type redriveAllowPolicy struct {
	RedrivePermission string   `json:"redrivePermission"`
	SourceQueueArns   []string `json:"sourceQueueArns,omitempty"`
}

func parseRedriveAllow(value string) (string, error) {
	var p redriveAllowPolicy
	if err := json.Unmarshal([]byte(value), &p); err != nil {
		return "", invalidValue("RedriveAllowPolicy")
	}
	ok := true
	switch p.RedrivePermission {
	case "allowAll", "denyAll":
		ok = len(p.SourceQueueArns) == 0
	case "byQueue":
		ok = len(p.SourceQueueArns) > 0 && len(p.SourceQueueArns) <= maxRedriveSources && !slices.ContainsFunc(p.SourceQueueArns, func(arn string) bool { return splitArn(arn) == nil })
	default:
		ok = false
	}
	if !ok {
		return "", invalidValue("RedriveAllowPolicy")
	}
	out, _ := json.Marshal(p) // Only strings.
	return string(out), nil
}

// splitArn returns a queue ARN's region, account and name, or nil if it isn't one.
func splitArn(arn string) []string {
	parts := strings.Split(arn, ":")
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "sqs" || !validQueueName.MatchString(parts[5]) {
		return nil
	}
	return parts[3:]
}

// parseAttributes applies attributes to a queue's current ones. An attribute it can't honor
// is rejected, because ignoring it would change how the application behaves.
func parseAttributes(base attributes, attrs map[string]string) (attributes, error) {
	out := base
	for name, value := range attrs {
		var err error
		switch name {
		case "VisibilityTimeout":
			out.visibility, err = parseNumber(name, value, 0, maxVisibility)
		case "DelaySeconds":
			out.delay, err = parseNumber(name, value, 0, maxDelay)
		case "MessageRetentionPeriod":
			out.retention, err = parseNumber(name, value, minRetention, maxRetention)
		case "ReceiveMessageWaitTimeSeconds":
			out.wait, err = parseNumber(name, value, 0, maxWait)
		case "MaximumMessageSize":
			out.maxSize, err = parseNumber(name, value, minMaxSize, defaultMaxSize)
		case "KmsDataKeyReusePeriodSeconds":
			out.kmsReuse, err = parseNumber(name, value, minKMSReuse, maxKMSReuse)
		case "Policy":
			out.policy = value
			var doc map[string]any
			if value != "" && json.Unmarshal([]byte(value), &doc) != nil {
				err = invalidValue(name)
			}
		case "RedrivePolicy":
			out.redrive = ""
			if value != "" {
				out.redrive, err = parseRedrive(value)
			}
		case "RedriveAllowPolicy":
			out.redriveAllow = ""
			if value != "" {
				out.redriveAllow, err = parseRedriveAllow(value)
			}
		case "KmsMasterKeyId":
			out.kmsKey = value
		case "SqsManagedSseEnabled":
			out.sqsSSE, err = parseBool(name, value)
		case "FifoQueue":
			out.fifo, err = parseBool(name, value)
		case "ContentBasedDeduplication":
			out.contentDedup, err = parseBool(name, value)
		case "DeduplicationScope":
			out.dedupScope, err = parseChoice(name, value, scopeQueue, scopeGroup)
		case "FifoThroughputLimit":
			out.throughput, err = parseChoice(name, value, perQueue, perMessageGroupID)
		default:
			err = unknownAttribute(name)
		}
		if err != nil {
			return attributes{}, err
		}
	}
	// A queue uses one kind of server-side encryption. Naming a KMS key turns off SQS-owned
	// keys, and turning those on drops the KMS key.
	_, kms := attrs["KmsMasterKeyId"]
	_, managed := attrs["SqsManagedSseEnabled"]
	switch {
	case kms && managed && out.kmsKey != "" && out.sqsSSE:
		return attributes{}, gen.NewInvalidAttributeValueError("You can use one type of server-side encryption (SSE) at one time. You can either enable KMS SSE or SQS SSE.")
	case kms && out.kmsKey != "":
		out.sqsSSE = false
	case managed && out.sqsSSE:
		out.kmsKey = ""
	}
	return out, nil
}

// checkRedrive checks that a redrive policy's dead-letter queue exists in the same account
// and region, is of the same type as the source queue, and that its redrive allow policy
// lets the source queue use it.
func (s *Service) checkRedrive(ctx context.Context, account, region, source string, a attributes) error {
	redrive := a.redrive
	if redrive == "" {
		return nil
	}
	var p redrivePolicy
	_ = json.Unmarshal([]byte(redrive), &p) // parseRedrive wrote it.
	target := splitArn(p.DeadLetterTargetArn)
	if target[0] != region || target[1] != account {
		return invalidValue("RedrivePolicy")
	}
	dlq, err := s.find(ctx, s.db, account, region, target[2])
	if err != nil {
		if isMissing(err) {
			return gen.NewInvalidAttributeValueError("Value " + redrive + " for parameter RedrivePolicy is invalid. Reason: Dead letter target does not exist.")
		}
		return err
	}
	if dlq.fifo != a.fifo {
		return gen.NewInvalidAttributeValueError("Value " + redrive + " for parameter RedrivePolicy is invalid. Reason: The dead-letter queue of a FIFO queue must also be a FIFO queue, and that of a standard queue a standard queue.")
	}
	var allow redriveAllowPolicy
	if dlq.redriveAllow != "" {
		_ = json.Unmarshal([]byte(dlq.redriveAllow), &allow) // parseRedriveAllow wrote it.
	}
	if allow.RedrivePermission == "denyAll" || allow.RedrivePermission == "byQueue" && !slices.Contains(allow.SourceQueueArns, queueArn(region, account, source)) {
		return gen.NewInvalidAttributeValueError("Value " + redrive + " for parameter RedrivePolicy is invalid. Reason: Dead-letter target owner does not allow this source queue.")
	}
	return nil
}

// GetQueueAttributes returns the attributes asked for, or all of them for All.
func (s *Service) GetQueueAttributes(ctx context.Context, in *gen.GetQueueAttributesRequest) (*gen.GetQueueAttributesResult, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	// A standard queue has no FIFO attributes, so asking for them returns nothing.
	all := slices.Concat(settableAttributes, readOnlyAttributes, fifoAttributes)
	var wanted []string
	for _, name := range in.AttributeNames {
		switch {
		case name == "All":
			wanted = all
		case !slices.Contains(all, name):
			return nil, unknownAttribute(name)
		default:
			wanted = append(wanted, name)
		}
	}
	values, err := s.attributeValues(ctx, q)
	if err != nil {
		return nil, err
	}
	out := &gen.GetQueueAttributesResult{Attributes: map[string]string{}}
	for _, name := range wanted {
		if v, ok := values[name]; ok {
			out.Attributes[name] = v
		}
	}
	return out, nil
}

// attributeValues returns every attribute a queue has, with its message counts.
func (s *Service) attributeValues(ctx context.Context, q queue) (map[string]string, error) {
	now := s.nowMillis()
	var visible, inFlight, delayed int64
	if err := s.db.QueryRowContext(ctx, `SELECT coalesce(sum(visible_at <= ?), 0), coalesce(sum(visible_at > ? AND receipt IS NOT NULL), 0),
		coalesce(sum(visible_at > ? AND receipt IS NULL), 0) FROM messages WHERE queue_id = ? AND expires_at > ?`, now, now, now, q.id, now).
		Scan(&visible, &inFlight, &delayed); err != nil {
		return nil, err
	}
	n := func(v int32) string { return strconv.Itoa(int(v)) }
	values := map[string]string{
		"VisibilityTimeout": n(q.visibility), "DelaySeconds": n(q.delay), "MessageRetentionPeriod": n(q.retention),
		"ReceiveMessageWaitTimeSeconds": n(q.wait), "MaximumMessageSize": n(q.maxSize), "SqsManagedSseEnabled": strconv.FormatBool(q.sqsSSE),
		"ApproximateNumberOfMessages": strconv.FormatInt(visible, 10), "ApproximateNumberOfMessagesNotVisible": strconv.FormatInt(inFlight, 10),
		"ApproximateNumberOfMessagesDelayed": strconv.FormatInt(delayed, 10), "CreatedTimestamp": strconv.FormatInt(q.created, 10),
		"LastModifiedTimestamp": strconv.FormatInt(q.modified, 10), "QueueArn": q.arn(),
	}
	for name, v := range map[string]string{"Policy": q.policy, "RedrivePolicy": q.redrive, "RedriveAllowPolicy": q.redriveAllow, "KmsMasterKeyId": q.kmsKey} {
		if v != "" {
			values[name] = v
		}
	}
	if q.kmsKey != "" {
		values["KmsDataKeyReusePeriodSeconds"] = n(q.kmsReuse)
	}
	if q.fifo {
		values["FifoQueue"], values["ContentBasedDeduplication"] = "true", strconv.FormatBool(q.contentDedup)
		values["DeduplicationScope"], values["FifoThroughputLimit"] = q.dedupScope, q.throughput
	}
	return values, nil
}

// SetQueueAttributes changes the attributes given and leaves the others as they are. The
// change applies at once, where AWS can take up to a minute.
func (s *Service) SetQueueAttributes(ctx context.Context, in *gen.SetQueueAttributesRequest) (*gen.Unit, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	a, err := parseAttributes(q.attributes, in.Attributes)
	if err != nil {
		return nil, err
	}
	if a.fifo != q.fifo {
		return nil, gen.NewInvalidAttributeValueError("A queue's type can't be changed after it's created.")
	}
	if err := checkFIFOAttributes(a, in.Attributes); err != nil {
		return nil, err
	}
	if _, ok := in.Attributes["RedrivePolicy"]; ok {
		if err := s.checkRedrive(ctx, q.account, q.region, q.name, a); err != nil {
			return nil, err
		}
	}
	_, err = s.db.ExecContext(ctx, `UPDATE queues SET (`+attributeColumns+`, modified) = (`+placeholders(len(a.values())+1)+`) WHERE id = ?`,
		append(a.values(), s.clock.Now().Unix(), q.id)...)
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListDeadLetterSourceQueues lists the queues whose redrive policy names this one, in name
// order, in pages if MaxResults is set.
func (s *Service) ListDeadLetterSourceQueues(ctx context.Context, in *gen.ListDeadLetterSourceQueuesRequest) (*gen.ListDeadLetterSourceQueuesResult, error) {
	limit := maxListResults
	if in.MaxResults != nil {
		limit = int(*in.MaxResults)
		if limit < 1 || limit > maxListResults {
			return nil, awsjson.InvalidParameter("MaxResults must be between 1 and 1000")
		}
	}
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	names, err := s.names(ctx, `SELECT json_group_array(name) FROM (SELECT name FROM queues WHERE account = ? AND region = ? AND redrive_policy != ''
		AND json_extract(redrive_policy, '$.deadLetterTargetArn') = ? AND name > ? ORDER BY name LIMIT ?)`, q.account, q.region, q.arn(), in.NextToken, limit+1)
	if err != nil {
		return nil, err
	}
	out := &gen.ListDeadLetterSourceQueuesResult{QueueUrls: []string{}}
	out.NextToken, names = page(names, limit, in.MaxResults != nil)
	for _, name := range names {
		out.QueueUrls = append(out.QueueUrls, queueURL(ctx, name))
	}
	return out, nil
}
