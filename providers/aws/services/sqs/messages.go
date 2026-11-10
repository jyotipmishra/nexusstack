package sqs

import (
	"context"
	"crypto/md5" //nolint:gosec // SQS's API specifies MD5 for body and attribute checksums.
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

const (
	maxMessageAttributes = 10
	maxAttributeType     = 256
	maxBatchEntries      = 10
	// maxHidden is how long a received message can stay hidden, counted from its receive.
	maxHidden = maxVisibility * 1000
	// fifoWindow is how long a FIFO queue remembers deduplication and receive attempt IDs.
	fifoWindow = 5 * 60 * 1000
)

var (
	validAttributeName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,256}$`)
	validNumber        = regexp.MustCompile(`^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$`)
	validBatchID       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
	// validToken matches message group, deduplication and receive attempt IDs: up to 128
	// letters, digits and punctuation.
	validToken = regexp.MustCompile(`^[!-~]{1,128}$`)
	// messageSystemAttributes are the attributes ReceiveMessage can return about a message.
	messageSystemAttributes = []string{"SenderId", "SentTimestamp", "ApproximateReceiveCount", "ApproximateFirstReceiveTimestamp", "AWSTraceHeader",
		"DeadLetterQueueSourceArn", "MessageGroupId", "SequenceNumber", "MessageDeduplicationId"}
)

// dbtx is a database or a transaction.
type dbtx interface {
	querier
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func checksum(body string) string {
	sum := md5.Sum([]byte(body)) //nolint:gosec // Required by the SQS API, not used for security.
	return hex.EncodeToString(sum[:])
}

// validText reports whether text has only the characters SQS allows in messages.
func validText(text string) bool {
	if !utf8.ValidString(text) {
		return false
	}
	for _, r := range text {
		if r != 0x9 && r != 0xA && r != 0xD && (r < 0x20 || r > 0xD7FF && r < 0xE000 || r > 0xFFFD && r < 0x10000) {
			return false
		}
	}
	return true
}

// baseType is an attribute's data type without its custom suffix, as in String.json.
func baseType(dataType string) string {
	base, _, _ := strings.Cut(dataType, ".")
	return base
}

// checkAttributes validates message attributes, returning the bytes they add to the message.
func checkAttributes(attrs map[string]gen.MessageAttributeValue) (int, *awserr.Error) {
	if len(attrs) > maxMessageAttributes {
		return 0, awsjson.InvalidParameter("Number of message attributes [" + strconv.Itoa(len(attrs)) + "] exceeds the allowed maximum [10].")
	}
	size := 0
	for name, v := range attrs {
		lower := strings.ToLower(name)
		switch {
		case !validAttributeName.MatchString(name) || strings.HasPrefix(lower, "aws.") || strings.HasPrefix(lower, "amazon.") ||
			strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, ".."):
			return 0, awsjson.InvalidParameter("Message attribute name '" + name + "' is invalid.")
		case len(v.DataType) > maxAttributeType || !slices.Contains([]string{"String", "Number", "Binary"}, baseType(v.DataType)):
			return 0, awsjson.InvalidParameter("The type of message attribute '" + name + "' is invalid. Valid types are String, Number and Binary.")
		case len(v.StringListValues) > 0 || len(v.BinaryListValues) > 0:
			return 0, awsjson.InvalidParameter("Message attribute '" + name + "' uses list values, which SQS reserves for future use.")
		case baseType(v.DataType) == "Binary" && (len(v.BinaryValue) == 0 || v.StringValue != ""):
			return 0, awsjson.InvalidParameter("Message attribute '" + name + "' must contain a non-empty binary value of type 'Binary'.")
		case baseType(v.DataType) != "Binary" && (v.StringValue == "" || v.BinaryValue != nil):
			return 0, awsjson.InvalidParameter("Message attribute '" + name + "' must contain a non-empty value of message attribute type '" + v.DataType + "'.")
		case baseType(v.DataType) == "Number" && !validNumber.MatchString(v.StringValue):
			return 0, awsjson.InvalidParameter("Can't cast the value of message (user) attribute '" + name + "' to a number.")
		case !validText(v.StringValue):
			return 0, gen.NewInvalidMessageContentsError("Message attribute '" + name + "' contains invalid characters.")
		}
		size += len(name) + len(v.DataType) + len(v.StringValue) + len(v.BinaryValue)
	}
	return size, nil
}

// checkSystemAttributes validates message system attributes. AWSTraceHeader is the only one.
func checkSystemAttributes(attrs map[string]gen.MessageAttributeValue) *awserr.Error {
	for name, v := range attrs {
		if name != "AWSTraceHeader" || v.DataType != "String" || v.StringValue == "" || v.BinaryValue != nil || !validText(v.StringValue) {
			return awsjson.InvalidParameter("Message system attribute '" + name + "' is invalid. AWSTraceHeader, a String, is the only one.")
		}
	}
	return nil
}

// attributesMD5 is the checksum SQS gives for message attributes, which SDKs verify: each
// attribute in name order, as its length-prefixed name, type and value, with a byte that
// says whether the value is text or binary. It's empty for no attributes.
func attributesMD5(attrs map[string]gen.MessageAttributeValue) string {
	if len(attrs) == 0 {
		return ""
	}
	names := make([]string, 0, len(attrs))
	for name := range attrs {
		names = append(names, name)
	}
	sort.Strings(names)
	h := md5.New() //nolint:gosec // Required by the SQS API, not used for security.
	field := func(b []byte) {
		_ = binary.Write(h, binary.BigEndian, uint32(len(b))) //nolint:gosec // Values are far below 4 GiB.
		h.Write(b)
	}
	for _, name := range names {
		v := attrs[name]
		field([]byte(name))
		field([]byte(v.DataType))
		if baseType(v.DataType) == "Binary" {
			h.Write([]byte{2})
			field(v.BinaryValue)
		} else {
			h.Write([]byte{1})
			field([]byte(v.StringValue))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func attributesJSON(attrs map[string]gen.MessageAttributeValue) string {
	if len(attrs) == 0 {
		return ""
	}
	text, _ := json.Marshal(attrs) // Only strings and bytes.
	return string(text)
}

func decodeAttributes(text string) map[string]gen.MessageAttributeValue {
	if text == "" {
		return nil
	}
	var attrs map[string]gen.MessageAttributeValue
	_ = json.Unmarshal([]byte(text), &attrs) // attributesJSON wrote it.
	return attrs
}

// systemAttributes converts message system attributes, which have the same members as
// message attributes.
func systemAttributes(in map[string]gen.MessageSystemAttributeValue) map[string]gen.MessageAttributeValue {
	if in == nil {
		return nil
	}
	out := map[string]gen.MessageAttributeValue{}
	for name, v := range in {
		out[name] = gen.MessageAttributeValue(v)
	}
	return out
}

// outgoing is a message on its way into a queue.
type outgoing struct {
	id, body, md5         string
	attrs, system         string // As JSON.
	attrsMD5, systemMD5   string
	sender, group, source string
	dedup                 string // A FIFO message's deduplication ID.
	sentAt                int64  // In milliseconds. Retention counts from here.
	delay                 int32
	seq                   int64 // Set once it's stored.
}

// sequence is a FIFO message's sequence number, as SQS writes them.
func sequence(seq int64) string { return fmt.Sprintf("%020d", seq) }

func contentHash(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// prepare validates a message being sent to a queue.
func prepare(ctx context.Context, q queue, body string, attrs map[string]gen.MessageAttributeValue, system map[string]gen.MessageAttributeValue,
	group, dedup string, delay *int32, now int64) (outgoing, *awserr.Error) {
	m := outgoing{id: rand.Text(), body: body, md5: checksum(body), sender: kernel.PrincipalFrom(ctx).ID, group: group, sentAt: now, delay: q.delay}
	if body == "" {
		return m, awsjson.MissingParameter("MessageBody")
	}
	if err := checkOrdering(q, group, dedup, delay); err != nil {
		return m, err
	}
	m.dedup = dedup
	if q.fifo && dedup == "" {
		m.dedup = contentHash(body)
	}
	if !validText(body) {
		return m, gen.NewInvalidMessageContentsError("Invalid binary character in message body.")
	}
	size, err := checkAttributes(attrs)
	if err != nil {
		return m, err
	}
	if err := checkSystemAttributes(system); err != nil {
		return m, err
	}
	if len(body)+size > int(q.maxSize) {
		return m, awsjson.InvalidParameter("One or more parameters are invalid. Reason: Message must be shorter than " + strconv.Itoa(int(q.maxSize)) + " bytes.")
	}
	if delay != nil && !q.fifo {
		if err := inRange("DelaySeconds", *delay, maxDelay); err != nil {
			return m, err
		}
		m.delay = *delay
	}
	m.attrs, m.attrsMD5 = attributesJSON(attrs), attributesMD5(attrs)
	m.system, m.systemMD5 = attributesJSON(system), attributesMD5(system)
	return m, nil
}

// checkOrdering checks a message's group and deduplication IDs. A FIFO queue needs a group,
// and a deduplication ID unless it deduplicates by content, and delays are set on the queue,
// not the message. A standard queue keeps a group for fair queueing but can't deduplicate.
func checkOrdering(q queue, group, dedup string, delay *int32) *awserr.Error {
	switch {
	case group != "" && !validToken.MatchString(group):
		return awsjson.InvalidParameter("MessageGroupId can have up to 128 letters, digits and punctuation marks.")
	case dedup != "" && !validToken.MatchString(dedup):
		return awsjson.InvalidParameter("MessageDeduplicationId can have up to 128 letters, digits and punctuation marks.")
	case !q.fifo && dedup != "":
		return awsjson.InvalidParameter("The request includes the parameter MessageDeduplicationId, which is only valid for FIFO queues.")
	case !q.fifo:
		return nil
	case group == "":
		return awsjson.MissingParameter("MessageGroupId")
	case delay != nil:
		return awsjson.InvalidParameter("Value " + strconv.Itoa(int(*delay)) + " for parameter DelaySeconds is invalid. Reason: The request include parameter that is not valid for this queue type.")
	case dedup == "" && !q.contentDedup:
		return awsjson.InvalidParameter("The queue should either have ContentBasedDeduplication enabled or MessageDeduplicationId provided explicitly")
	}
	return nil
}

// insert stores a message, which becomes visible after its delay, and returns its sequence.
func insert(ctx context.Context, db dbtx, q queue, m outgoing, now int64) (int64, error) {
	var seq int64
	err := db.QueryRowContext(ctx, `INSERT INTO messages (queue_id, id, body, md5, visible_at, expires_at, attributes, attributes_md5, system_attributes, system_md5,
		sent_at, sender, group_id, dlq_source, dedup_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING seq`,
		q.id, m.id, m.body, m.md5, now+int64(m.delay)*1000, m.sentAt+int64(q.retention)*1000, m.attrs, m.attrsMD5, m.system, m.systemMD5,
		m.sentAt, m.sender, m.group, m.source, m.dedup).Scan(&seq)
	return seq, err
}

// enqueue stores a message sent to a queue. A FIFO queue accepts but doesn't store one whose
// deduplication ID it has seen in the last five minutes, within the queue or the message
// group, and returns the original's ID and sequence instead.
func enqueue(ctx context.Context, db dbtx, q queue, m outgoing, now int64) (outgoing, error) {
	scope := ""
	if q.dedupScope == scopeGroup {
		scope = m.group
	}
	if q.fifo {
		err := db.QueryRowContext(ctx, `SELECT message_id, seq FROM dedup WHERE queue_id = ? AND scope = ? AND dedup_id = ? AND expires_at > ?`,
			q.id, scope, m.dedup, now).Scan(&m.id, &m.seq)
		if !errors.Is(err, sql.ErrNoRows) {
			return m, err
		}
	}
	var err error
	if m.seq, err = insert(ctx, db, q, m, now); err != nil || !q.fifo {
		return m, err
	}
	_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO dedup (queue_id, scope, dedup_id, message_id, seq, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		q.id, scope, m.dedup, m.id, m.seq, now+fifoWindow)
	return m, err
}

// deliver puts an event's data in the queue its subject names. An event for a queue that
// no longer exists is dropped, as AWS drops messages it can't deliver.
func (s *Service) deliver(ctx context.Context, ev events.Event) error {
	target := splitArn(ev.Subject)
	if target == nil {
		return nil
	}
	q, err := s.find(ctx, s.db, target[1], target[0], target[2])
	if isMissing(err) {
		return nil
	}
	// S3 refuses FIFO queues as destinations, so an event for one can only be stale.
	if err != nil || q.fifo {
		return err
	}
	now := s.nowMillis()
	body := string(ev.Data)
	if _, err := insert(ctx, s.db, q, outgoing{id: rand.Text(), body: body, md5: checksum(body), sentAt: now, delay: q.delay}, now); err != nil {
		return err
	}
	s.wake(q.id)
	return nil
}

// SendMessage stores a message. It's committed before the client gets its response.
func (s *Service) SendMessage(ctx context.Context, in *gen.SendMessageRequest) (*gen.SendMessageResult, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	now := s.nowMillis()
	m, invalid := prepare(ctx, q, in.MessageBody, in.MessageAttributes, systemAttributes(in.MessageSystemAttributes), in.MessageGroupId,
		in.MessageDeduplicationId, in.DelaySeconds, now)
	if invalid != nil {
		return nil, invalid
	}
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		m, err = enqueue(ctx, tx, q, m, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.wake(q.id)
	out := &gen.SendMessageResult{MessageId: m.id, MD5OfMessageBody: m.md5, MD5OfMessageAttributes: m.attrsMD5, MD5OfMessageSystemAttributes: m.systemMD5}
	if q.fifo {
		out.SequenceNumber = sequence(m.seq)
	}
	return out, nil
}

// checkBatch validates a batch's entry IDs, which must be distinct.
func checkBatch(ids []string) error {
	switch {
	case len(ids) == 0:
		return gen.NewEmptyBatchRequestError("There should be at least one entry in the request.")
	case len(ids) > maxBatchEntries:
		return gen.NewTooManyEntriesInBatchRequestError("Maximum number of entries per request are 10. You have sent " + strconv.Itoa(len(ids)) + ".")
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !validBatchID.MatchString(id) {
			return gen.NewInvalidBatchEntryIdError("A batch entry id can only contain alphanumeric characters, hyphens and underscores. It can be at most 80 letters long.")
		}
		if seen[id] {
			return gen.NewBatchEntryIdsNotDistinctError("Id " + id + " repeated.")
		}
		seen[id] = true
	}
	return nil
}

// failure turns an entry's error into a failed result. An error that isn't the client's,
// such as a database failure, fails the whole request instead.
func failure(id string, err error) (gen.BatchResultErrorEntry, error) {
	var e *awserr.Error
	if !errors.As(err, &e) {
		return gen.BatchResultErrorEntry{}, err
	}
	senderFault := e.Status < 500
	return gen.BatchResultErrorEntry{Id: id, Code: e.Code(), Message: e.Message, SenderFault: &senderFault}, nil
}

// SendMessageBatch sends up to 10 messages. Each succeeds or fails on its own, and the
// ones that succeed are stored together.
func (s *Service) SendMessageBatch(ctx context.Context, in *gen.SendMessageBatchRequest) (*gen.SendMessageBatchResult, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(in.Entries))
	total := 0
	for i, e := range in.Entries {
		ids[i] = e.Id
		size, _ := checkAttributes(e.MessageAttributes) // Invalid attributes fail the entry below.
		total += len(e.MessageBody) + size
	}
	if err := checkBatch(ids); err != nil {
		return nil, err
	}
	if total > int(q.maxSize) {
		return nil, gen.NewBatchRequestTooLongError("Batch requests can't be longer than " + strconv.Itoa(int(q.maxSize)) + " bytes.")
	}
	now := s.nowMillis()
	out := &gen.SendMessageBatchResult{Successful: []gen.SendMessageBatchResultEntry{}, Failed: []gen.BatchResultErrorEntry{}}
	var ready []outgoing
	var readyIDs []string
	for _, e := range in.Entries {
		m, invalid := prepare(ctx, q, e.MessageBody, e.MessageAttributes, systemAttributes(e.MessageSystemAttributes), e.MessageGroupId,
			e.MessageDeduplicationId, e.DelaySeconds, now)
		if invalid != nil {
			f, _ := failure(e.Id, invalid) // prepare only returns client errors.
			out.Failed = append(out.Failed, f)
			continue
		}
		ready, readyIDs = append(ready, m), append(readyIDs, e.Id)
	}
	// Entries are stored in order, so a FIFO queue deduplicates within the batch too.
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		for i := range ready {
			var err error
			if ready[i], err = enqueue(ctx, tx, q, ready[i], now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i, m := range ready {
		entry := gen.SendMessageBatchResultEntry{Id: readyIDs[i], MessageId: m.id, MD5OfMessageBody: m.md5, MD5OfMessageAttributes: m.attrsMD5,
			MD5OfMessageSystemAttributes: m.systemMD5}
		if q.fifo {
			entry.SequenceNumber = sequence(m.seq)
		}
		out.Successful = append(out.Successful, entry)
	}
	s.wake(q.id)
	return out, nil
}

// received is a stored message as a receive reads it.
type received struct {
	seq                   int64
	msg                   gen.Message
	attrs, system         string
	receiveCount          int64
	sentAt, firstReceived int64
	sender, group, source string
	dedup                 string
}

// receivedColumns are what readMessages scans, in order.
const receivedColumns = `seq, id, body, md5, coalesce(receipt, ''), attributes, system_attributes, receive_count, sent_at, first_received, sender, group_id,
	dlq_source, dedup_id`

// readMessages runs a query for receivedColumns.
func readMessages(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]received, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+receivedColumns+` FROM messages WHERE `+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []received
	for rows.Next() {
		var m received
		if err := rows.Scan(&m.seq, &m.msg.MessageId, &m.msg.Body, &m.msg.MD5OfBody, &m.msg.ReceiptHandle, &m.attrs, &m.system, &m.receiveCount, &m.sentAt,
			&m.firstReceived, &m.sender, &m.group, &m.source, &m.dedup); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// selectReady returns ready messages after a sequence number, in order. In a FIFO queue, a
// message group with a message in flight waits until it's deleted or visible again, so each
// group's messages are processed in order.
func selectReady(ctx context.Context, tx *sql.Tx, q queue, after, now int64, limit int32) ([]received, error) {
	return readMessages(ctx, tx, `queue_id = ? AND seq > ? AND visible_at <= ? AND expires_at > ?
		AND (NOT ? OR group_id NOT IN (SELECT group_id FROM messages WHERE queue_id = ? AND visible_at > ? AND receipt IS NOT NULL AND expires_at > ?))
		ORDER BY seq LIMIT ?`, q.id, after, now, now, q.fifo, q.id, now, now, limit)
}

// wake tells long polls that a queue has a new message.
func (s *Service) wake(queueID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.changed[queueID]; ok {
		close(ch)
		delete(s.changed, queueID)
	}
}

// changedSignal returns a channel that closes when the queue next gets a message.
func (s *Service) changedSignal(queueID int64) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.changed[queueID]
	if !ok {
		ch = make(chan struct{})
		s.changed[queueID] = ch
	}
	return ch
}

// wanted is which attributes a receive returns.
type wanted struct {
	attributes []string // Names, prefixes ending in .*, or All.
	system     []string
}

func wantedAttributes(in *gen.ReceiveMessageRequest) wanted {
	w := wanted{attributes: in.MessageAttributeNames}
	for _, name := range append(slices.Clone(in.AttributeNames), in.MessageSystemAttributeNames...) {
		if name == "All" {
			w.system = messageSystemAttributes
			break
		}
		w.system = append(w.system, name)
	}
	return w
}

func (w wanted) attribute(name string) bool {
	for _, pattern := range w.attributes {
		prefix, isPrefix := strings.CutSuffix(pattern, ".*")
		if pattern == "All" || pattern == ".*" || pattern == name || isPrefix && strings.HasPrefix(name, prefix+".") {
			return true
		}
	}
	return false
}

// message builds the message a receive returns, with the attributes asked for.
func (w wanted) message(m received, now int64) gen.Message {
	msg := m.msg
	all := decodeAttributes(m.attrs)
	for name, v := range all {
		if w.attribute(name) {
			if msg.MessageAttributes == nil {
				msg.MessageAttributes = map[string]gen.MessageAttributeValue{}
			}
			msg.MessageAttributes[name] = v
		}
	}
	msg.MD5OfMessageAttributes = attributesMD5(msg.MessageAttributes)
	first := m.firstReceived
	if first == 0 {
		first = now
	}
	values := map[string]string{
		"SenderId": m.sender, "SentTimestamp": strconv.FormatInt(m.sentAt, 10), "ApproximateReceiveCount": strconv.FormatInt(m.receiveCount+1, 10),
		"ApproximateFirstReceiveTimestamp": strconv.FormatInt(first, 10), "AWSTraceHeader": decodeAttributes(m.system)["AWSTraceHeader"].StringValue,
		"DeadLetterQueueSourceArn": m.source, "MessageGroupId": m.group,
	}
	if m.dedup != "" {
		values["SequenceNumber"], values["MessageDeduplicationId"] = sequence(m.seq), m.dedup
	}
	for _, name := range w.system {
		if v := values[name]; v != "" {
			if msg.Attributes == nil {
				msg.Attributes = map[string]string{}
			}
			msg.Attributes[name] = v
		}
	}
	return msg
}

// ReceiveMessage returns ready messages and hides them for the visibility timeout. If there
// are none and the caller allows a wait, it holds the request until a message arrives or
// becomes visible, the wait ends, the client leaves or NexusStack begins shutting down.
func (s *Service) ReceiveMessage(ctx context.Context, in *gen.ReceiveMessageRequest) (*gen.ReceiveMessageResult, error) {
	limit := int32(1)
	if in.MaxNumberOfMessages != nil {
		limit = *in.MaxNumberOfMessages
		if limit < 1 || limit > maxReceive {
			return nil, awsjson.InvalidParameter("MaxNumberOfMessages must be between 1 and 10")
		}
	}
	if in.WaitTimeSeconds != nil {
		if err := inRange("WaitTimeSeconds", *in.WaitTimeSeconds, maxWait); err != nil {
			return nil, err
		}
	}
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	visibility := q.visibility
	if in.VisibilityTimeout != nil {
		visibility = *in.VisibilityTimeout
		if err := inRange("VisibilityTimeout", visibility, maxVisibility); err != nil {
			return nil, err
		}
	}
	wait := q.wait
	if in.WaitTimeSeconds != nil {
		wait = *in.WaitTimeSeconds
	}
	// Receive attempts only apply to FIFO queues. Standard queues ignore them, as on AWS.
	attempt := ""
	if q.fifo {
		attempt = in.ReceiveRequestAttemptId
	}
	if attempt != "" && !validToken.MatchString(attempt) {
		return nil, awsjson.InvalidParameter("ReceiveRequestAttemptId can have up to 128 letters, digits and punctuation marks.")
	}
	w := wantedAttributes(in)
	deadline := s.clock.Now().Add(time.Duration(wait) * time.Second)
	for {
		// Taken before looking, so a message sent right after the look still wakes this call.
		changed := s.changedSignal(q.id)
		messages, err := s.receiveOnce(ctx, q, visibility, limit, w, attempt)
		if err != nil {
			return nil, err
		}
		out := &gen.ReceiveMessageResult{Messages: messages}
		remaining := deadline.Sub(s.clock.Now())
		if len(messages) > 0 || remaining <= 0 {
			return out, nil
		}
		select {
		case <-changed:
		case <-s.clock.After(s.untilNextVisible(ctx, q.id, remaining)):
		case <-ctx.Done():
			return out, nil
		case <-s.draining:
			return out, nil
		}
	}
}

// untilNextVisible returns how long to wait before a hidden message reappears, capped at
// remaining. If the lookup fails, the long poll simply waits for the whole remaining time.
func (s *Service) untilNextVisible(ctx context.Context, queueID int64, remaining time.Duration) time.Duration {
	now := s.nowMillis()
	next := now + remaining.Milliseconds()
	_ = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MIN(visible_at), ?) FROM messages WHERE queue_id = ? AND visible_at > ? AND expires_at > ?`,
		next, queueID, now, now).Scan(&next)
	return min(time.Duration(next-now)*time.Millisecond, remaining)
}

// deadLetters is where a queue's redrive policy sends messages received too often.
type deadLetters struct {
	maxReceives int64
	name        string
}

func redriveOf(q queue) deadLetters {
	if q.redrive == "" {
		return deadLetters{}
	}
	var p redrivePolicy
	_ = json.Unmarshal([]byte(q.redrive), &p) // parseRedrive wrote it.
	return deadLetters{maxReceives: int64(p.MaxReceiveCount), name: splitArn(p.DeadLetterTargetArn)[2]}
}

// receiveOnce selects and hides ready messages in one transaction, so a message can't go to
// two callers. A FIFO receive that repeats an attempt ID from the last five minutes returns
// the messages that attempt received, if they're still in flight, as SQS does for retries.
func (s *Service) receiveOnce(ctx context.Context, q queue, visibility, limit int32, w wanted, attempt string) ([]gen.Message, error) {
	var messages []gen.Message
	var dlq *queue
	now := s.nowMillis()
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		if attempt != "" {
			if messages, err = replay(ctx, tx, q.id, attempt, now, w); err != nil || len(messages) > 0 {
				return err
			}
		}
		if messages, dlq, err = s.take(ctx, tx, q, visibility, limit, w, now); err != nil || attempt == "" || len(messages) == 0 {
			return err
		}
		receipts := make([]string, len(messages))
		for i, m := range messages {
			receipts[i] = m.ReceiptHandle
		}
		text, _ := json.Marshal(receipts) // Only strings.
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO receive_attempts (queue_id, attempt_id, receipts, expires_at) VALUES (?, ?, ?, ?)`,
			q.id, attempt, string(text), now+fifoWindow)
		return err
	})
	if err == nil && dlq != nil {
		s.wake(dlq.id)
	}
	return messages, err
}

// replay returns the messages a receive attempt received that are still in flight.
func replay(ctx context.Context, tx *sql.Tx, queueID int64, attempt string, now int64, w wanted) ([]gen.Message, error) {
	var receipts string
	err := tx.QueryRowContext(ctx, `SELECT receipts FROM receive_attempts WHERE queue_id = ? AND attempt_id = ? AND expires_at > ?`, queueID, attempt, now).
		Scan(&receipts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	found, err := readMessages(ctx, tx, `queue_id = ? AND receipt IN (SELECT value FROM json_each(?)) AND visible_at > ? AND expires_at > ? ORDER BY seq`,
		queueID, receipts, now, now)
	var messages []gen.Message
	for _, m := range found {
		m.receiveCount-- // This receive was already counted.
		messages = append(messages, w.message(m, now))
	}
	return messages, err
}

// take hides up to limit ready messages and returns them. Passes continue until the limit is
// met, because messages moved to the dead-letter queue leave room. A message already
// received as often as the redrive policy allows moves to the dead-letter queue instead,
// keeping its ID, attributes and sent time. If that queue is gone, the message stays, as on
// AWS. It returns the dead-letter queue if any message moved there.
func (s *Service) take(ctx context.Context, tx *sql.Tx, q queue, visibility, limit int32, w wanted, now int64) ([]gen.Message, *queue, error) {
	var messages []gen.Message
	var dlq *queue
	dl := redriveOf(q)
	checked := false
	// Each pass starts after the last message seen, so a message received with a zero
	// visibility timeout, and so ready again at once, isn't returned twice.
	var last int64
	for int32(len(messages)) < limit {
		ready, err := selectReady(ctx, tx, q, last, now, limit-int32(len(messages)))
		if err != nil || len(ready) == 0 {
			return messages, dlq, err
		}
		for _, m := range ready {
			last = m.seq
			if dl.maxReceives > 0 && m.receiveCount >= dl.maxReceives && !checked {
				checked = true
				target, err := s.find(ctx, tx, q.account, q.region, dl.name)
				if err != nil && !isMissing(err) {
					return nil, nil, err
				}
				if err == nil {
					dlq = &target
				}
			}
			if dl.maxReceives > 0 && m.receiveCount >= dl.maxReceives && dlq != nil {
				if err := moveMessage(ctx, tx, m, *dlq, q.arn(), now); err != nil {
					return nil, nil, err
				}
				continue
			}
			m.msg.ReceiptHandle = rand.Text()
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET receipt = ?, visible_at = ?, receive_count = receive_count + 1, received_at = ?,
				first_received = CASE first_received WHEN 0 THEN ? ELSE first_received END WHERE seq = ?`,
				m.msg.ReceiptHandle, now+int64(visibility)*1000, now, now, m.seq); err != nil {
				return nil, nil, err
			}
			messages = append(messages, w.message(m, now))
		}
	}
	return messages, dlq, nil
}

// moveMessage moves a message to a dead-letter queue, where it's visible at once.
func moveMessage(ctx context.Context, tx *sql.Tx, m received, dlq queue, source string, now int64) error {
	_, err := insert(ctx, tx, dlq, outgoing{id: m.msg.MessageId, body: m.msg.Body, md5: m.msg.MD5OfBody, attrs: m.attrs, attrsMD5: attributesMD5(decodeAttributes(m.attrs)),
		system: m.system, systemMD5: attributesMD5(decodeAttributes(m.system)), sender: m.sender, group: m.group, source: source, dedup: m.dedup, sentAt: m.sentAt}, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM messages WHERE seq = ?`, m.seq)
	return err
}

// DeleteMessage deletes a received message. As on AWS, deleting one that's already
// gone succeeds, but a malformed receipt handle is an error.
func (s *Service) DeleteMessage(ctx context.Context, in *gen.DeleteMessageRequest) (*gen.Unit, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if err := s.deleteMessage(ctx, q, in.ReceiptHandle); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

func (s *Service) deleteMessage(ctx context.Context, q queue, receipt string) error {
	if !validReceipt.MatchString(receipt) {
		return gen.NewReceiptHandleIsInvalidError("The receipt handle isn't valid")
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE queue_id = ? AND receipt = ?`, q.id, receipt)
	return err
}

// DeleteMessageBatch deletes up to 10 received messages, each succeeding or failing on its own.
func (s *Service) DeleteMessageBatch(ctx context.Context, in *gen.DeleteMessageBatchRequest) (*gen.DeleteMessageBatchResult, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(in.Entries))
	for i, e := range in.Entries {
		ids[i] = e.Id
	}
	if err := checkBatch(ids); err != nil {
		return nil, err
	}
	out := &gen.DeleteMessageBatchResult{Successful: []gen.DeleteMessageBatchResultEntry{}, Failed: []gen.BatchResultErrorEntry{}}
	for _, e := range in.Entries {
		if err := s.deleteMessage(ctx, q, e.ReceiptHandle); err != nil {
			f, err := failure(e.Id, err)
			if err != nil {
				return nil, err
			}
			out.Failed = append(out.Failed, f)
			continue
		}
		out.Successful = append(out.Successful, gen.DeleteMessageBatchResultEntry{Id: e.Id})
	}
	return out, nil
}

// changeVisibility hides a received message for a new timeout, counted from now. A timeout of
// zero makes it visible at once. It must still be in flight, and can't stay hidden for more
// than 12 hours from its receive.
func (s *Service) changeVisibility(ctx context.Context, q queue, receipt string, timeout int32) error {
	if !validReceipt.MatchString(receipt) {
		return gen.NewReceiptHandleIsInvalidError("The receipt handle isn't valid")
	}
	if err := inRange("VisibilityTimeout", timeout, maxVisibility); err != nil {
		return err
	}
	now := s.nowMillis()
	var visibleAt, receivedAt int64
	err := s.db.QueryRowContext(ctx, `SELECT visible_at, received_at FROM messages WHERE queue_id = ? AND receipt = ? AND expires_at > ?`, q.id, receipt, now).
		Scan(&visibleAt, &receivedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return awsjson.InvalidParameter("Value " + receipt + " for parameter ReceiptHandle is invalid. Reason: Message does not exist or is not available for visibility timeout change.")
	case err != nil:
		return err
	case visibleAt <= now:
		return gen.NewMessageNotInflightError("The message isn't in flight: its visibility timeout has already passed.")
	case now+int64(timeout)*1000-receivedAt > maxHidden:
		return awsjson.InvalidParameter("Value " + strconv.Itoa(int(timeout)) + " for parameter VisibilityTimeout is invalid. Reason: Total VisibilityTimeout for the message is beyond the limit [43200 seconds]")
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE messages SET visible_at = ? WHERE queue_id = ? AND receipt = ?`, now+int64(timeout)*1000, q.id, receipt); err != nil {
		return err
	}
	if timeout == 0 {
		s.wake(q.id)
	}
	return nil
}

func orZero(v *int32) int32 {
	if v == nil {
		return 0
	}
	return *v
}

// ChangeMessageVisibility changes how long a received message stays hidden.
func (s *Service) ChangeMessageVisibility(ctx context.Context, in *gen.ChangeMessageVisibilityRequest) (*gen.Unit, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if err := s.changeVisibility(ctx, q, in.ReceiptHandle, orZero(in.VisibilityTimeout)); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ChangeMessageVisibilityBatch changes the visibility of up to 10 messages, each succeeding
// or failing on its own. An entry without a timeout makes its message visible at once.
func (s *Service) ChangeMessageVisibilityBatch(ctx context.Context, in *gen.ChangeMessageVisibilityBatchRequest) (*gen.ChangeMessageVisibilityBatchResult, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(in.Entries))
	for i, e := range in.Entries {
		ids[i] = e.Id
	}
	if err := checkBatch(ids); err != nil {
		return nil, err
	}
	out := &gen.ChangeMessageVisibilityBatchResult{Successful: []gen.ChangeMessageVisibilityBatchResultEntry{}, Failed: []gen.BatchResultErrorEntry{}}
	for _, e := range in.Entries {
		if err := s.changeVisibility(ctx, q, e.ReceiptHandle, orZero(e.VisibilityTimeout)); err != nil {
			f, err := failure(e.Id, err)
			if err != nil {
				return nil, err
			}
			out.Failed = append(out.Failed, f)
			continue
		}
		out.Successful = append(out.Successful, gen.ChangeMessageVisibilityBatchResultEntry{Id: e.Id})
	}
	return out, nil
}
