// Package sqs implements the behavior of Amazon SQS on top of the shared kernel.
//
// Known gaps, so the level for these operations is partial: standard queues only, and
// policies are kept but not enforced. Unsupported inputs return a clear error.
package sqs

import (
	"context"
	"database/sql"
	_ "embed" // For conformance.json.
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
	// validQueueName matches a standard queue's name, or a FIFO queue's, which ends in .fifo.
	validQueueName = regexp.MustCompile(`^([A-Za-z0-9_-]{1,80}|[A-Za-z0-9_-]{1,75}\.fifo)$`)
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
`, `
ALTER TABLE messages ADD COLUMN attributes TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN attributes_md5 TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN system_attributes TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN system_md5 TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN sent_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE messages ADD COLUMN first_received INTEGER NOT NULL DEFAULT 0;
ALTER TABLE messages ADD COLUMN received_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE messages ADD COLUMN sender TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN group_id TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN dlq_source TEXT NOT NULL DEFAULT '';
`, `
ALTER TABLE queues ADD COLUMN fifo INTEGER NOT NULL DEFAULT 0;
ALTER TABLE queues ADD COLUMN content_dedup INTEGER NOT NULL DEFAULT 0;
ALTER TABLE queues ADD COLUMN dedup_scope TEXT NOT NULL DEFAULT 'queue';
ALTER TABLE queues ADD COLUMN throughput TEXT NOT NULL DEFAULT 'perQueue';
ALTER TABLE messages ADD COLUMN dedup_id TEXT NOT NULL DEFAULT '';
CREATE INDEX messages_group ON messages (queue_id, group_id, visible_at);
CREATE TABLE dedup (
	queue_id INTEGER NOT NULL REFERENCES queues (id) ON DELETE CASCADE,
	scope TEXT NOT NULL,
	dedup_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	PRIMARY KEY (queue_id, scope, dedup_id)
);
CREATE TABLE receive_attempts (
	queue_id INTEGER NOT NULL REFERENCES queues (id) ON DELETE CASCADE,
	attempt_id TEXT NOT NULL,
	receipts TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	PRIMARY KEY (queue_id, attempt_id)
);
`, `
CREATE TABLE move_tasks (
	handle TEXT PRIMARY KEY,
	queue_id INTEGER NOT NULL REFERENCES queues (id) ON DELETE CASCADE,
	source_arn TEXT NOT NULL,
	destination_arn TEXT NOT NULL,
	rate INTEGER NOT NULL,
	status TEXT NOT NULL,
	to_move INTEGER NOT NULL,
	moved INTEGER NOT NULL,
	last_seq INTEGER NOT NULL,
	started INTEGER NOT NULL,
	failure TEXT NOT NULL
);
CREATE INDEX move_tasks_queue ON move_tasks (queue_id, started);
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
	k.Scheduler.Handle(moveTimerKind, s.moveMessages)
	if s.accepted != "" {
		k.Events.Subscribe("sqs-queue-messages", s.accepted, s.deliver)
	}
	return store.InTx(ctx, db, func(tx *sql.Tx) error {
		return scheduler.Ensure(ctx, tx, scheduler.Timer{Kind: expireTimerKind, Key: "all", At: k.Clock.Now().Add(expireEvery), Every: expireEvery})
	})
}

// expireMessages removes messages past their retention period, and FIFO deduplication and
// receive attempt records past their five minutes. Reads already skip them, so this only
// reclaims the storage.
func (s *Service) expireMessages(ctx context.Context, _ scheduler.Timer) error {
	now := s.nowMillis()
	return store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, table := range []string{"messages", "dedup", "receive_attempts"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE expires_at <= ?`, now); err != nil {
				return err
			}
		}
		return nil
	})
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
	err := q.QueryRowContext(ctx, `SELECT id, created, modified, tags, `+attributeColumns+` FROM queues WHERE account = ? AND region = ? AND name = ?`,
		account, region, name).Scan(append([]any{&found.id, &found.created, &found.modified, &found.tags}, found.attributes.targets()...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return found, gen.NewQueueDoesNotExistError("The specified queue does not exist")
	}
	return found, err
}

// querier is a database or a transaction.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func invalidQueueName() *awserr.Error {
	return awsjson.InvalidParameter("Queue names can have up to 80 letters, numbers, hyphens and underscores. A FIFO queue's name ends in .fifo, " +
		"which counts towards the 80, and the queue needs the FifoQueue attribute set to true")
}

// placeholders returns n comma-separated SQL parameters.
func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

func between(name string, value, low, high int32) *awserr.Error {
	if value < low || value > high {
		return awsjson.InvalidParameter(name + " must be between " + strconv.Itoa(int(low)) + " and " + strconv.Itoa(int(high)))
	}
	return nil
}

func inRange(name string, value, limit int32) *awserr.Error { return between(name, value, 0, limit) }

// CreateQueue creates a queue. Repeating a call with the same attributes succeeds, and its
// tags are then ignored, as on AWS.
func (s *Service) CreateQueue(ctx context.Context, in *gen.CreateQueueRequest) (*gen.CreateQueueResult, error) {
	if !validQueueName.MatchString(in.QueueName) {
		return nil, invalidQueueName()
	}
	want, err := parseAttributes(defaultAttributes(), in.Attributes)
	if err != nil {
		return nil, err
	}
	// A FIFO queue's name ends in .fifo, and only a FIFO queue's does.
	if want.fifo != strings.HasSuffix(in.QueueName, ".fifo") {
		return nil, invalidQueueName()
	}
	if err := checkFIFOAttributes(want, in.Attributes); err != nil {
		return nil, err
	}
	if err := checkTags(in.Tags, len(in.Tags)); err != nil {
		return nil, err
	}
	account, region := scope(ctx)
	if err := s.checkRedrive(ctx, account, region, in.QueueName, want); err != nil {
		return nil, err
	}
	now := s.clock.Now().Unix()
	var got attributes
	err = s.db.QueryRowContext(ctx, `
		INSERT INTO queues (account, region, name, created, modified, tags, `+attributeColumns+`) VALUES (?, ?, ?, ?, ?, ?, `+placeholders(len(want.values()))+`)
		ON CONFLICT (account, region, name) DO UPDATE SET name = excluded.name
		RETURNING `+attributeColumns,
		append([]any{account, region, in.QueueName, now, now, tagsJSON(in.Tags)}, want.values()...)...).Scan(got.targets()...)
	if err != nil {
		return nil, err
	}
	if got != want {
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
