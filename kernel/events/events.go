// Package events delivers events between services without losing them in a crash.
//
// A service writes its data and its event in one database transaction (the outbox
// pattern), so either both are saved or neither is. A Bus then reads each outbox and calls
// its subscribers. Delivery is at least once, so subscribers must tolerate duplicates.
package events

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
)

// Migration creates the outbox tables. Services add it to their own migrations.
const Migration = `
CREATE TABLE outbox (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL,
	source TEXT NOT NULL,
	type TEXT NOT NULL,
	subject TEXT NOT NULL,
	time INTEGER NOT NULL,
	data BLOB,
	attempts INTEGER NOT NULL DEFAULT 0,
	next_attempt_at INTEGER NOT NULL,
	dead INTEGER NOT NULL DEFAULT 0,
	last_error TEXT
);
CREATE INDEX outbox_ready ON outbox (dead, next_attempt_at, seq);
CREATE TABLE outbox_delivered (
	seq INTEGER NOT NULL REFERENCES outbox (seq) ON DELETE CASCADE,
	subscriber TEXT NOT NULL,
	PRIMARY KEY (seq, subscriber)
);
`

// Event follows the CloudEvents 1.0 attributes, so every provider shares one envelope.
// Data holds the provider's native payload.
type Event struct {
	SpecVersion string    `json:"specversion"`
	ID          string    `json:"id"`
	Source      string    `json:"source"`
	Type        string    `json:"type"`
	Subject     string    `json:"subject,omitempty"`
	Time        time.Time `json:"time"`
	Data        []byte    `json:"data_base64,omitempty"`
}

const specVersion = "1.0"

// New returns an event with a fresh ID.
func New(source, eventType, subject string, data []byte, now time.Time) Event {
	return Event{SpecVersion: specVersion, ID: rand.Text(), Source: source, Type: eventType, Subject: subject, Time: now, Data: data}
}

// Append adds an event to the outbox as part of the caller's transaction.
func Append(ctx context.Context, tx *sql.Tx, ev Event) error {
	millis := ev.Time.UnixMilli()
	_, err := tx.ExecContext(ctx,
		`INSERT INTO outbox (id, source, type, subject, time, data, next_attempt_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		ev.ID, ev.Source, ev.Type, ev.Subject, millis, ev.Data, millis)
	return err
}

// Handler processes one event. Returning an error schedules a retry.
type Handler func(context.Context, Event) error

// AllTypes subscribes to every event type.
const AllTypes = "*"

type subscription struct {
	name      string
	eventType string
	handler   Handler
}

func (s subscription) matches(eventType string) bool {
	return s.eventType == AllTypes || s.eventType == eventType
}

// Options tunes delivery.
type Options struct {
	Clock          clock.Clock
	PollInterval   time.Duration
	HandlerTimeout time.Duration
	BaseBackoff    time.Duration
	MaxBackoff     time.Duration
	MaxAttempts    int
	BatchSize      int
}

// DefaultOptions returns the settings used in production.
func DefaultOptions(c clock.Clock) Options {
	return Options{
		Clock:          c,
		PollInterval:   100 * time.Millisecond,
		HandlerTimeout: 30 * time.Second,
		BaseBackoff:    time.Second,
		MaxBackoff:     5 * time.Minute,
		MaxAttempts:    8,
		BatchSize:      100,
	}
}

// Bus delivers the events in every registered outbox to its subscribers.
type Bus struct {
	opts    Options
	wake    chan struct{}
	mu      sync.Mutex
	sources []*sql.DB
	subs    []subscription
}

// NewBus returns a Bus with no sources or subscribers.
func NewBus(o Options) *Bus { return &Bus{opts: o, wake: make(chan struct{}, 1)} }

// Register adds a database whose outbox this Bus should deliver.
func (b *Bus) Register(db *sql.DB) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sources = append(b.sources, db)
}

// Subscribe adds a handler. The name identifies it across restarts, so a subscriber
// that already handled an event isn't called again when another subscriber fails.
func (b *Bus) Subscribe(name, eventType string, h Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subs = append(b.subs, subscription{name: name, eventType: eventType, handler: h})
}

// Notify asks the Bus to look for work now rather than at its next poll.
func (b *Bus) Notify() {
	select {
	case b.wake <- struct{}{}:
	default: // A wake-up is already pending.
	}
}

// Run delivers events until ctx is cancelled. It returns an error if delivery can't
// proceed, so a supervisor can restart it.
func (b *Bus) Run(ctx context.Context) error {
	tick := time.NewTicker(b.opts.PollInterval)
	defer tick.Stop()
	for {
		finished, err := b.Drain(ctx)
		if err != nil && ctx.Err() == nil {
			return err
		}
		if finished > 0 {
			continue // There may be more waiting, so don't sit out a poll interval.
		}
		select {
		case <-ctx.Done():
			return nil
		case <-b.wake:
		case <-tick.C:
		}
	}
}

// Drain handles one batch from each source and reports how many events finished.
// A failing source doesn't stop the others.
func (b *Bus) Drain(ctx context.Context) (int, error) {
	b.mu.Lock()
	sources, subs := slices.Clone(b.sources), slices.Clone(b.subs)
	b.mu.Unlock()
	finished := 0
	var errs []error
	for _, db := range sources {
		n, err := b.drainSource(ctx, db, subs)
		finished += n
		errs = append(errs, err)
	}
	return finished, errors.Join(errs...)
}

// Stats counts the events waiting for delivery and those given up on.
func (b *Bus) Stats(ctx context.Context, db *sql.DB) (pending, dead int, err error) {
	err = db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(dead = 0), 0), COALESCE(SUM(dead = 1), 0) FROM outbox`).Scan(&pending, &dead)
	return pending, dead, err
}

type record struct {
	seq      int64
	attempts int
	event    Event
}

// drainSource runs the handlers for one batch, then saves all the results in a single
// transaction. One write per batch keeps the Bus from losing the race for SQLite's write
// lock when services are publishing heavily. If the process crashes before that write, the
// whole batch is delivered again, which at-least-once delivery allows.
func (b *Bus) drainSource(ctx context.Context, db *sql.DB, subs []subscription) (int, error) {
	batch, err := b.ready(ctx, db)
	if err != nil || len(batch) == 0 {
		return 0, err
	}
	var results results
	var interrupted error
	for _, rec := range batch {
		if interrupted = b.process(ctx, db, rec, subs, &results); interrupted != nil {
			break
		}
	}
	// Save what finished even when shutting down, to limit repeats after a restart.
	if err := b.save(context.WithoutCancel(ctx), db, results); err != nil {
		return 0, errors.Join(interrupted, err)
	}
	return len(results.finished), interrupted
}

// ready reads the events due for delivery, oldest first.
func (b *Bus) ready(ctx context.Context, db *sql.DB) ([]record, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT seq, attempts, id, source, type, subject, time, data FROM outbox
		WHERE dead = 0 AND next_attempt_at <= ? ORDER BY seq LIMIT ?`,
		b.opts.Clock.Now().UnixMilli(), b.opts.BatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []record
	for rows.Next() {
		var r record
		var millis int64
		if err := rows.Scan(&r.seq, &r.attempts, &r.event.ID, &r.event.Source, &r.event.Type, &r.event.Subject, &millis, &r.event.Data); err != nil {
			return nil, err
		}
		r.event.SpecVersion, r.event.Time = specVersion, time.UnixMilli(millis).UTC()
		batch = append(batch, r)
	}
	return batch, rows.Err()
}

func deliveredTo(ctx context.Context, db *sql.DB, seq int64) ([]string, error) {
	var encoded string
	err := db.QueryRowContext(ctx,
		`SELECT json_group_array(subscriber) FROM outbox_delivered WHERE seq = ?`, seq).Scan(&encoded)
	if err != nil {
		return nil, err
	}
	var names []string
	_ = json.Unmarshal([]byte(encoded), &names) // SQLite produced this JSON from text values.
	return names, nil
}

// results collects what a batch's handlers did, until it's saved.
type results struct {
	finished []int64
	marks    []mark
	failures []failedEvent
}

// mark records that a subscriber handled an event that isn't finished yet, so it isn't
// called again when the event is retried for another subscriber.
type mark struct {
	seq        int64
	subscriber string
}

type failedEvent struct {
	rec   record
	cause error
}

// process offers one event to every matching subscriber that hasn't handled it yet.
// Handlers run outside any transaction, because they can be slow and may write to other
// databases.
func (b *Bus) process(ctx context.Context, db *sql.DB, rec record, subs []subscription, out *results) error {
	delivered, err := deliveredTo(ctx, db, rec.seq)
	if err != nil {
		return err
	}
	var failure error
	var marks []mark
	for _, sub := range subs {
		if !sub.matches(rec.event.Type) || slices.Contains(delivered, sub.name) {
			continue
		}
		handlerErr := b.call(ctx, sub, rec.event)
		if ctx.Err() != nil {
			// Shutting down isn't the handler's fault, so it doesn't use up an attempt.
			return ctx.Err()
		}
		if handlerErr != nil {
			failure = errors.Join(failure, fmt.Errorf("%s: %w", sub.name, handlerErr))
			continue
		}
		marks = append(marks, mark{seq: rec.seq, subscriber: sub.name})
	}
	if failure != nil {
		out.marks = append(out.marks, marks...)
		out.failures = append(out.failures, failedEvent{rec: rec, cause: failure})
		return nil
	}
	out.finished = append(out.finished, rec.seq)
	return nil
}

// save applies a batch's results in one transaction.
func (b *Bus) save(ctx context.Context, db *sql.DB, r results) error {
	return store.InTx(ctx, db, func(tx *sql.Tx) error {
		for _, m := range r.marks {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO outbox_delivered (seq, subscriber) VALUES (?, ?)`, m.seq, m.subscriber); err != nil {
				return err
			}
		}
		for _, f := range r.failures {
			if err := b.recordFailure(ctx, tx, f.rec, f.cause); err != nil {
				return err
			}
		}
		for _, seq := range r.finished {
			if _, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE seq = ?`, seq); err != nil {
				return err
			}
		}
		return nil
	})
}

// call runs a handler with a deadline. A panic counts as a failed delivery, so one bad
// event can't take the Bus down.
func (b *Bus) call(ctx context.Context, sub subscription, ev Event) (err error) {
	ctx, cancel := context.WithTimeout(ctx, b.opts.HandlerTimeout)
	defer cancel()
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("panic: %v", v)
		}
	}()
	return sub.handler(ctx, ev)
}

func (b *Bus) backoff(attempts int) time.Duration {
	return min(b.opts.BaseBackoff<<min(attempts-1, 30), b.opts.MaxBackoff)
}

// recordFailure schedules a retry, or sets the event aside once it runs out of attempts.
func (b *Bus) recordFailure(ctx context.Context, tx *sql.Tx, rec record, failure error) error {
	attempts := rec.attempts + 1
	dead := 0
	if attempts >= b.opts.MaxAttempts {
		dead = 1
	}
	next := b.opts.Clock.Now().Add(b.backoff(attempts)).UnixMilli()
	_, err := tx.ExecContext(ctx,
		`UPDATE outbox SET attempts = ?, next_attempt_at = ?, dead = ?, last_error = ? WHERE seq = ?`,
		attempts, next, dead, failure.Error(), rec.seq)
	return err
}
