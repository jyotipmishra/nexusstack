// Package scheduler runs durable timers, for work such as expiring messages or items.
//
// A timer lives in the owning service's database, and can be written in the same
// transaction as the data it relates to, so timers survive restarts and can't drift out of
// step with that data. Firing is at least once, so handlers must tolerate repeats. Time comes
// from the kernel clock, so tests can jump ahead instead of sleeping.
package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
)

// Migration creates the timers table. Services add it to their own migrations.
const Migration = `
CREATE TABLE timers (
	kind TEXT NOT NULL,
	key TEXT NOT NULL,
	due_at INTEGER NOT NULL,
	interval_ms INTEGER NOT NULL DEFAULT 0,
	payload BLOB,
	attempts INTEGER NOT NULL DEFAULT 0,
	last_error TEXT,
	PRIMARY KEY (kind, key)
);
CREATE INDEX timers_due ON timers (due_at);
`

// Timer is one scheduled piece of work. Kind selects the handler, and Kind and Key together
// identify the timer. A timer with Every set repeats. Otherwise it fires once.
type Timer struct {
	Kind    string
	Key     string
	At      time.Time
	Every   time.Duration
	Payload []byte
}

// Schedule creates a timer, or replaces the one with the same kind and key.
func Schedule(ctx context.Context, tx *sql.Tx, t Timer) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO timers (kind, key, due_at, interval_ms, payload) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (kind, key) DO UPDATE SET
			due_at = excluded.due_at, interval_ms = excluded.interval_ms,
			payload = excluded.payload, attempts = 0, last_error = NULL`,
		t.Kind, t.Key, t.At.UnixMilli(), t.Every.Milliseconds(), t.Payload)
	return err
}

// Ensure creates a timer unless it already exists, so a recurring timer set up at startup
// keeps its existing schedule across restarts.
func Ensure(ctx context.Context, tx *sql.Tx, t Timer) error {
	_, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO timers (kind, key, due_at, interval_ms, payload) VALUES (?, ?, ?, ?, ?)`,
		t.Kind, t.Key, t.At.UnixMilli(), t.Every.Milliseconds(), t.Payload)
	return err
}

// Cancel removes a timer. Cancelling one that doesn't exist isn't an error.
func Cancel(ctx context.Context, tx *sql.Tx, kind, key string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM timers WHERE kind = ? AND key = ?`, kind, key)
	return err
}

// Handler runs when a timer is due. Returning an error retries it after a delay.
type Handler func(context.Context, Timer) error

// Options tunes the Scheduler.
type Options struct {
	Clock          clock.Clock
	PollInterval   time.Duration
	HandlerTimeout time.Duration
	BaseBackoff    time.Duration
	MaxBackoff     time.Duration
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
		BatchSize:      100,
	}
}

// Scheduler fires the due timers in every registered database.
type Scheduler struct {
	opts     Options
	mu       sync.Mutex
	sources  []*sql.DB
	handlers map[string]Handler
}

// New returns a Scheduler with no sources or handlers.
func New(o Options) *Scheduler { return &Scheduler{opts: o, handlers: map[string]Handler{}} }

// Register adds a database whose timers this Scheduler should fire.
func (s *Scheduler) Register(db *sql.DB) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sources = append(s.sources, db)
}

// Handle sets the handler for a kind of timer.
func (s *Scheduler) Handle(kind string, h Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[kind] = h
}

// Run fires timers until ctx is cancelled. It returns an error if it can't proceed, so a
// supervisor can restart it.
func (s *Scheduler) Run(ctx context.Context) error {
	tick := time.NewTicker(s.opts.PollInterval)
	defer tick.Stop()
	for {
		fired, err := s.Tick(ctx)
		if err != nil && ctx.Err() == nil {
			return err
		}
		if fired > 0 {
			continue // There may be more due, so don't sit out a poll interval.
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// Tick fires one batch of due timers from each source and reports how many succeeded. A
// failing source doesn't stop the others.
func (s *Scheduler) Tick(ctx context.Context) (int, error) {
	s.mu.Lock()
	sources := slices.Clone(s.sources)
	s.mu.Unlock()
	fired := 0
	var errs []error
	for _, db := range sources {
		n, err := s.tickSource(ctx, db)
		fired += n
		errs = append(errs, err)
	}
	return fired, errors.Join(errs...)
}

type due struct {
	timer    Timer
	dueAt    int64
	attempts int
}

type outcome struct {
	due   due
	cause error
}

func (s *Scheduler) tickSource(ctx context.Context, db *sql.DB) (int, error) {
	batch, err := s.dueTimers(ctx, db)
	if err != nil || len(batch) == 0 {
		return 0, err
	}
	var outcomes []outcome
	var interrupted error
	for _, d := range batch {
		cause := s.call(ctx, d.timer)
		if ctx.Err() != nil {
			// Shutting down isn't the handler's fault, so this timer simply stays due.
			interrupted = ctx.Err()
			break
		}
		outcomes = append(outcomes, outcome{due: d, cause: cause})
	}
	// Save what finished even when shutting down, to limit repeats after a restart.
	if err := s.save(context.WithoutCancel(ctx), db, outcomes); err != nil {
		return 0, errors.Join(interrupted, err)
	}
	fired := 0
	for _, o := range outcomes {
		if o.cause == nil {
			fired++
		}
	}
	return fired, interrupted
}

func (s *Scheduler) dueTimers(ctx context.Context, db *sql.DB) ([]due, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT kind, key, due_at, interval_ms, payload, attempts FROM timers
		WHERE due_at <= ? ORDER BY due_at, kind, key LIMIT ?`,
		s.opts.Clock.Now().UnixMilli(), s.opts.BatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []due
	for rows.Next() {
		var d due
		var intervalMillis int64
		if err := rows.Scan(&d.timer.Kind, &d.timer.Key, &d.dueAt, &intervalMillis, &d.timer.Payload, &d.attempts); err != nil {
			return nil, err
		}
		d.timer.At = time.UnixMilli(d.dueAt).UTC()
		d.timer.Every = time.Duration(intervalMillis) * time.Millisecond
		batch = append(batch, d)
	}
	return batch, rows.Err()
}

// call runs a handler with a deadline. A panic counts as a failure, so one bad timer can't
// take the Scheduler down.
func (s *Scheduler) call(ctx context.Context, t Timer) (err error) {
	s.mu.Lock()
	h, ok := s.handlers[t.Kind]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("no handler for timer kind %q", t.Kind)
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.HandlerTimeout)
	defer cancel()
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("panic: %v", v)
		}
	}()
	return h(ctx, t)
}

func (s *Scheduler) backoff(attempts int) time.Duration {
	return min(s.opts.BaseBackoff<<min(attempts-1, 30), s.opts.MaxBackoff)
}

// save applies a batch's results in one transaction. Each statement checks due_at, so a
// timer that was rescheduled while its handler ran keeps the new schedule.
func (s *Scheduler) save(ctx context.Context, db *sql.DB, outcomes []outcome) error {
	now := s.opts.Clock.Now()
	return store.InTx(ctx, db, func(tx *sql.Tx) error {
		for _, o := range outcomes {
			if err := s.saveOne(ctx, tx, o, now); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Scheduler) saveOne(ctx context.Context, tx *sql.Tx, o outcome, now time.Time) error {
	t, d := o.due.timer, o.due
	var err error
	switch {
	case o.cause != nil:
		attempts := d.attempts + 1
		_, err = tx.ExecContext(ctx,
			`UPDATE timers SET attempts = ?, due_at = ?, last_error = ? WHERE kind = ? AND key = ? AND due_at = ?`,
			attempts, now.Add(s.backoff(attempts)).UnixMilli(), o.cause.Error(), t.Kind, t.Key, d.dueAt)
	case t.Every > 0:
		// The next run counts from now, so a long outage fires once, not once per missed run.
		_, err = tx.ExecContext(ctx,
			`UPDATE timers SET attempts = 0, due_at = ?, last_error = NULL WHERE kind = ? AND key = ? AND due_at = ?`,
			now.Add(t.Every).UnixMilli(), t.Kind, t.Key, d.dueAt)
	default:
		_, err = tx.ExecContext(ctx, `DELETE FROM timers WHERE kind = ? AND key = ? AND due_at = ?`, t.Kind, t.Key, d.dueAt)
	}
	return err
}
