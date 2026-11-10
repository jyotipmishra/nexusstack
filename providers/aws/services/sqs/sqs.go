// Package sqs implements the behavior of Amazon SQS on top of the shared kernel.
//
// Known gaps, so the level for these operations is partial: standard queues only, no
// message attributes, and policies are kept but not enforced. Unsupported inputs return a
// clear error.
package sqs

import (
	"context"
	"crypto/md5" //nolint:gosec // SQS's API specifies MD5 for body checksums.
	"crypto/rand"
	"database/sql"
	_ "embed" // For conformance.json.
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

const (
	defaultVisibility = 30
	maxVisibility     = 43200
	maxDelay          = 900
	maxReceive        = 10
	maxListResults    = 1000
	defaultRetention  = 345600 // Four days, as on AWS.
	minRetention      = 60
	maxRetention      = 1209600
	maxWait           = 20

	expireTimerKind = "sqs.expire-messages"
	expireEvery     = time.Minute
)

var (
	validQueueName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
	validReceipt   = regexp.MustCompile(`^[A-Z2-7]{26}$`)
)

var migrations = []string{`
CREATE TABLE queues (
	id INTEGER PRIMARY KEY,
	account TEXT NOT NULL,
	region TEXT NOT NULL,
	name TEXT NOT NULL,
	visibility INTEGER NOT NULL,
	delay INTEGER NOT NULL,
	UNIQUE (account, region, name)
);
CREATE TABLE messages (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	queue_id INTEGER NOT NULL REFERENCES queues (id) ON DELETE CASCADE,
	id TEXT NOT NULL,
	body TEXT NOT NULL,
	md5 TEXT NOT NULL,
	visible_at INTEGER NOT NULL,
	receipt TEXT,
	receive_count INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX messages_ready ON messages (queue_id, visible_at, seq);
CREATE INDEX messages_receipt ON messages (queue_id, receipt);
`, scheduler.Migration + `
ALTER TABLE queues ADD COLUMN retention INTEGER NOT NULL DEFAULT 345600;
ALTER TABLE queues ADD COLUMN wait INTEGER NOT NULL DEFAULT 0;
ALTER TABLE messages ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 9223372036854775807;
CREATE INDEX messages_expiry ON messages (expires_at);
`, `
ALTER TABLE queues ADD COLUMN max_size INTEGER NOT NULL DEFAULT 1048576;
ALTER TABLE queues ADD COLUMN policy TEXT NOT NULL DEFAULT '';
ALTER TABLE queues ADD COLUMN redrive_policy TEXT NOT NULL DEFAULT '';
ALTER TABLE queues ADD COLUMN redrive_allow_policy TEXT NOT NULL DEFAULT '';
ALTER TABLE queues ADD COLUMN kms_key TEXT NOT NULL DEFAULT '';
ALTER TABLE queues ADD COLUMN kms_reuse INTEGER NOT NULL DEFAULT 300;
ALTER TABLE queues ADD COLUMN sqs_sse INTEGER NOT NULL DEFAULT 1;
ALTER TABLE queues ADD COLUMN created INTEGER NOT NULL DEFAULT 0;
ALTER TABLE queues ADD COLUMN modified INTEGER NOT NULL DEFAULT 0;
ALTER TABLE queues ADD COLUMN tags TEXT NOT NULL DEFAULT '{}';
`}

//go:embed conformance.json
var conformanceJSON []byte

// implemented holds the operations declared in conformance.json. Every other operation answers
// with a "not implemented" error from gen.Unimplemented. CI checks the file against this code.
var implemented = kernel.MustLevels(conformanceJSON)

// Service is the SQS service.
type Service struct {
	gen.Unimplemented
	db       *sql.DB
	clock    clock.Clock
	ops      map[string]awsjson.Operation
	draining <-chan struct{}
	mu       sync.Mutex
	changed  map[int64]chan struct{} // Closed to wake long polls when a queue gets a message.
	// accepted is the event type whose events are messages for a queue: the event's subject
	// is the queue's ARN and its data the message body.
	accepted string
}

// AcceptMessages makes events of a type messages for the queues they name, as S3 sends its
// notifications. Call it before Start.
func (s *Service) AcceptMessages(eventType string) { s.accepted = eventType }

// QueueExists reports whether a queue exists, for services that check a destination.
func (s *Service) QueueExists(ctx context.Context, account, region, name string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM queues WHERE account = ? AND region = ? AND name = ?)`, account, region, name).Scan(&exists)
	return exists, err
}

// deliver puts an event's data in the queue its subject names. An event for a queue that
// no longer exists is dropped, as AWS drops messages it can't deliver.
func (s *Service) deliver(ctx context.Context, ev events.Event) error {
	parts := strings.Split(ev.Subject, ":")
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "sqs" {
		return nil
	}
	var q queue
	err := s.db.QueryRowContext(ctx, `SELECT id, delay, retention FROM queues WHERE account = ? AND region = ? AND name = ?`, parts[4], parts[3], parts[5]).
		Scan(&q.id, &q.delay, &q.retention)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, _, err = s.enqueue(ctx, q, string(ev.Data), q.delay)
	return err
}

// enqueue adds a message to a queue, and wakes anyone waiting for one.
func (s *Service) enqueue(ctx context.Context, q queue, body string, delay int32) (id, sum string, err error) {
	id, sum, now := rand.Text(), checksum(body), s.nowMillis()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO messages (queue_id, id, body, md5, visible_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		q.id, id, body, sum, now+int64(delay)*1000, now+int64(q.retention)*1000)
	if err != nil {
		return "", "", err
	}
	s.wake(q.id)
	return id, sum, nil
}

// New returns an SQS service, ready to be started.
func New() *Service { return &Service{changed: map[int64]chan struct{}{}} }

// Descriptor reports the conformance level of every operation in the API.
func (s *Service) Descriptor() kernel.ServiceDescriptor {
	levels := map[string]kernel.Level{}
	for name := range gen.Operations(s) {
		levels[name] = kernel.LevelNone
		if level, ok := implemented[name]; ok {
			levels[name] = level
		}
	}
	return kernel.ServiceDescriptor{Name: gen.SigningName, Operations: levels}
}

// Start opens this service's database and brings its schema up to date.
func (s *Service) Start(ctx context.Context, k kernel.Kernel) error {
	db, err := k.Store.Open(gen.SigningName)
	if err != nil {
		return err
	}
	if err := store.Migrate(ctx, db, migrations); err != nil {
		return err
	}
	s.db, s.clock, s.ops, s.draining = db, k.Clock, gen.Operations(s), k.Draining
	k.Scheduler.Register(db)
	k.Scheduler.Handle(expireTimerKind, s.expireMessages)
	if s.accepted != "" {
		k.Events.Subscribe("sqs-queue-messages", s.accepted, s.deliver)
	}
	return store.InTx(ctx, db, func(tx *sql.Tx) error {
		return scheduler.Ensure(ctx, tx, scheduler.Timer{Kind: expireTimerKind, Key: "all", At: k.Clock.Now().Add(expireEvery), Every: expireEvery})
	})
}

// expireMessages removes messages past their retention period. ReceiveMessage already skips
// them, so this only reclaims the storage.
func (s *Service) expireMessages(ctx context.Context, _ scheduler.Timer) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE expires_at <= ?`, s.nowMillis())
	return err
}

// Stop has nothing to release, because the kernel owns the database.
func (s *Service) Stop(context.Context) error { return nil }

// Health reports whether the database is reachable.
func (s *Service) Health(ctx context.Context) error { return s.db.PingContext(ctx) }

type baseURLKey struct{}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https" // A queue URL must not send a client back to plain HTTP.
	}
	ctx := context.WithValue(r.Context(), baseURLKey{}, scheme+"://"+r.Host)
	awsjson.Serve(w, r.WithContext(ctx), gen.TargetPrefix, s.ops)
}

func scope(ctx context.Context) (account, region string) {
	p := kernel.PrincipalFrom(ctx).Scope
	return p.Get("account"), p.Get("region")
}

func queueURL(ctx context.Context, name string) string {
	base, _ := ctx.Value(baseURLKey{}).(string)
	account, _ := scope(ctx)
	return base + "/" + account + "/" + name
}

func (s *Service) nowMillis() int64 { return s.clock.Now().UnixMilli() }

type queue struct {
	id                    int64
	account, region, name string
	created, modified     int64  // In seconds since the epoch.
	tags                  string // As JSON.
	attributes
}

func (q queue) arn() string { return queueArn(q.region, q.account, q.name) }

func queueArn(region, account, name string) string {
	return "arn:aws:sqs:" + region + ":" + account + ":" + name
}

// lookup finds the queue a URL refers to, within the caller's account and region.
func (s *Service) lookup(ctx context.Context, queueURL string) (queue, error) {
	return s.lookupIn(ctx, s.db, queueURL)
}

// lookupIn is lookup within a transaction.
func (s *Service) lookupIn(ctx context.Context, q querier, queueURL string) (queue, error) {
	u, err := url.Parse(queueURL)
	if err != nil {
		return queue{}, gen.NewQueueDoesNotExistError("The queue URL isn't valid")
	}
	account, region := scope(ctx)
	return s.find(ctx, q, account, region, path.Base(u.Path))
}

// find reads a queue by name.
func (s *Service) find(ctx context.Context, q querier, account, region, name string) (queue, error) {
	found := queue{account: account, region: region, name: name}
	a := &found.attributes
	err := q.QueryRowContext(ctx, `SELECT id, created, modified, tags, `+attributeColumns+` FROM queues WHERE account = ? AND region = ? AND name = ?`,
		account, region, name).Scan(&found.id, &found.created, &found.modified, &found.tags, &a.visibility, &a.delay, &a.retention, &a.wait, &a.maxSize, &a.policy,
		&a.redrive, &a.redriveAllow, &a.kmsKey, &a.kmsReuse, &a.sqsSSE)
	if errors.Is(err, sql.ErrNoRows) {
		return found, gen.NewQueueDoesNotExistError("The specified queue does not exist")
	}
	return found, err
}

// querier is a database or a transaction.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func between(name string, value, low, high int32) error {
	if value < low || value > high {
		return awsjson.InvalidParameter(name + " must be between " + strconv.Itoa(int(low)) + " and " + strconv.Itoa(int(high)))
	}
	return nil
}

func inRange(name string, value, limit int32) error { return between(name, value, 0, limit) }

// CreateQueue creates a queue. Repeating a call with the same attributes succeeds, and its
// tags are then ignored, as on AWS.
func (s *Service) CreateQueue(ctx context.Context, in *gen.CreateQueueRequest) (*gen.CreateQueueResult, error) {
	if strings.HasSuffix(in.QueueName, ".fifo") {
		return nil, awsjson.Unsupported("FIFO queues")
	}
	if !validQueueName.MatchString(in.QueueName) {
		return nil, awsjson.InvalidParameter("Queue names can have up to 80 letters, numbers, hyphens and underscores")
	}
	want, err := parseAttributes(defaultAttributes(), in.Attributes)
	if err != nil {
		return nil, err
	}
	if err := checkTags(in.Tags, len(in.Tags)); err != nil {
		return nil, err
	}
	account, region := scope(ctx)
	if err := s.checkRedrive(ctx, account, region, in.QueueName, want.redrive); err != nil {
		return nil, err
	}
	now := s.clock.Now().Unix()
	var got queue
	a := &got.attributes
	err = s.db.QueryRowContext(ctx, `
		INSERT INTO queues (account, region, name, created, modified, tags, `+attributeColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (account, region, name) DO UPDATE SET name = excluded.name
		RETURNING `+attributeColumns,
		append([]any{account, region, in.QueueName, now, now, tagsJSON(in.Tags)}, want.values()...)...).
		Scan(&a.visibility, &a.delay, &a.retention, &a.wait, &a.maxSize, &a.policy, &a.redrive, &a.redriveAllow, &a.kmsKey, &a.kmsReuse, &a.sqsSSE)
	if err != nil {
		return nil, err
	}
	if got.attributes != want {
		return nil, gen.NewQueueNameExistsError("A queue with this name already exists with different attributes")
	}
	return &gen.CreateQueueResult{QueueUrl: queueURL(ctx, in.QueueName)}, nil
}

// GetQueueUrl returns the URL of an existing queue.
func (s *Service) GetQueueUrl(ctx context.Context, in *gen.GetQueueUrlRequest) (*gen.GetQueueUrlResult, error) {
	if _, err := s.lookup(ctx, in.QueueName); err != nil {
		return nil, err
	}
	return &gen.GetQueueUrlResult{QueueUrl: queueURL(ctx, in.QueueName)}, nil
}

// names runs a query that returns queue names as a JSON array.
func (s *Service) names(ctx context.Context, query string, args ...any) ([]string, error) {
	var encoded string
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&encoded); err != nil {
		return nil, err
	}
	var names []string
	_ = json.Unmarshal([]byte(encoded), &names) // SQLite produced this JSON from text values.
	return names, nil
}

// page cuts names fetched one past the limit down to a page. Paged lists continue from the
// last name; unpaged ones are simply cut off, as on AWS.
func page(names []string, limit int, paged bool) (next string, out []string) {
	if len(names) <= limit {
		return "", names
	}
	names = names[:limit]
	if paged {
		next = names[limit-1]
	}
	return next, names
}

// isMissing reports whether an error says a queue doesn't exist.
func isMissing(err error) bool {
	var e *awserr.Error
	return errors.As(err, &e) && e.Type == "com.amazonaws.sqs#QueueDoesNotExist"
}

// ListQueues lists queues in name order, in pages if MaxResults is set.
func (s *Service) ListQueues(ctx context.Context, in *gen.ListQueuesRequest) (*gen.ListQueuesResult, error) {
	limit := maxListResults
	if in.MaxResults != nil {
		limit = int(*in.MaxResults)
		if limit < 1 || limit > maxListResults {
			return nil, awsjson.InvalidParameter("MaxResults must be between 1 and 1000")
		}
	}
	account, region := scope(ctx)
	names, err := s.names(ctx, `SELECT json_group_array(name) FROM (SELECT name FROM queues
		WHERE account = ? AND region = ? AND substr(name, 1, length(?)) = ? AND name > ? ORDER BY name LIMIT ?)`,
		account, region, in.QueueNamePrefix, in.QueueNamePrefix, in.NextToken, limit+1)
	if err != nil {
		return nil, err
	}
	out := &gen.ListQueuesResult{}
	out.NextToken, names = page(names, limit, in.MaxResults != nil)
	for _, name := range names {
		out.QueueUrls = append(out.QueueUrls, queueURL(ctx, name))
	}
	return out, nil
}

// DeleteQueue deletes a queue and its messages.
func (s *Service) DeleteQueue(ctx context.Context, in *gen.DeleteQueueRequest) (*gen.Unit, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM queues WHERE id = ?`, q.id); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// PurgeQueue deletes all messages in a queue.
func (s *Service) PurgeQueue(ctx context.Context, in *gen.PurgeQueueRequest) (*gen.Unit, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE queue_id = ?`, q.id); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

func checksum(body string) string {
	sum := md5.Sum([]byte(body)) //nolint:gosec // Required by the SQS API, not used for security.
	return hex.EncodeToString(sum[:])
}

// SendMessage stores a message. It's committed before the client gets its response.
func (s *Service) SendMessage(ctx context.Context, in *gen.SendMessageRequest) (*gen.SendMessageResult, error) {
	switch {
	case len(in.MessageAttributes) > 0, len(in.MessageSystemAttributes) > 0:
		return nil, awsjson.Unsupported("Message attributes")
	case in.MessageGroupId != "", in.MessageDeduplicationId != "":
		return nil, awsjson.Unsupported("Message groups and deduplication")
	}
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if len(in.MessageBody) > int(q.maxSize) {
		return nil, awsjson.InvalidParameter("One or more parameters are invalid. Reason: Message must be shorter than " + strconv.Itoa(int(q.maxSize)) + " bytes.")
	}
	delay := q.delay
	if in.DelaySeconds != nil {
		delay = *in.DelaySeconds
		if err := inRange("DelaySeconds", delay, maxDelay); err != nil {
			return nil, err
		}
	}
	id, sum, err := s.enqueue(ctx, q, in.MessageBody, delay)
	if err != nil {
		return nil, err
	}
	return &gen.SendMessageResult{MessageId: id, MD5OfMessageBody: sum}, nil
}

type readyMessage struct {
	seq int64
	msg gen.Message
}

func selectReady(ctx context.Context, tx *sql.Tx, queueID, now int64, limit int32) ([]readyMessage, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq, id, body, md5 FROM messages
		WHERE queue_id = ? AND visible_at <= ? AND expires_at > ? ORDER BY seq LIMIT ?`, queueID, now, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ready []readyMessage
	for rows.Next() {
		var m readyMessage
		if err := rows.Scan(&m.seq, &m.msg.MessageId, &m.msg.Body, &m.msg.MD5OfBody); err != nil {
			return nil, err
		}
		ready = append(ready, m)
	}
	return ready, rows.Err()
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
	deadline := s.clock.Now().Add(time.Duration(wait) * time.Second)
	for {
		// Taken before looking, so a message sent right after the look still wakes this call.
		changed := s.changedSignal(q.id)
		messages, err := s.receiveOnce(ctx, q.id, visibility, limit)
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

// receiveOnce selects and hides ready messages in one transaction, so a message can't go to
// two callers.
func (s *Service) receiveOnce(ctx context.Context, queueID int64, visibility, limit int32) ([]gen.Message, error) {
	var messages []gen.Message
	now := s.nowMillis()
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		ready, err := selectReady(ctx, tx, queueID, now, limit)
		if err != nil {
			return err
		}
		for _, m := range ready {
			m.msg.ReceiptHandle = rand.Text()
			_, err := tx.ExecContext(ctx,
				`UPDATE messages SET receipt = ?, visible_at = ?, receive_count = receive_count + 1 WHERE seq = ?`,
				m.msg.ReceiptHandle, now+int64(visibility)*1000, m.seq)
			if err != nil {
				return err
			}
			messages = append(messages, m.msg)
		}
		return nil
	})
	return messages, err
}

// DeleteMessage deletes a received message. As on AWS, deleting one that's already
// gone succeeds, but a malformed receipt handle is an error.
func (s *Service) DeleteMessage(ctx context.Context, in *gen.DeleteMessageRequest) (*gen.Unit, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	if !validReceipt.MatchString(in.ReceiptHandle) {
		return nil, gen.NewReceiptHandleIsInvalidError("The receipt handle isn't valid")
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM messages WHERE queue_id = ? AND receipt = ?`, q.id, in.ReceiptHandle)
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}
