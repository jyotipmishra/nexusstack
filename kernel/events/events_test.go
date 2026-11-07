package events

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
	"pgregory.net/rapid"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
)

const crashDirEnv = "NEXUS_EVENTS_CRASH_DIR"

func TestMain(m *testing.M) {
	if os.Getenv(crashDirEnv) != "" {
		os.Exit(m.Run()) // The crash helper is killed on purpose, so leak checks don't apply.
	}
	goleak.VerifyTestMain(m)
}

var (
	ctx   = context.Background()
	start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

type env struct {
	db    *sql.DB
	clock *clock.Fake
	bus   *Bus
}

func options(c clock.Clock) Options {
	return Options{Clock: c, PollInterval: time.Millisecond, HandlerTimeout: time.Minute, BaseBackoff: time.Second, MaxBackoff: 4 * time.Second, MaxAttempts: 3, BatchSize: 10}
}

func openDB(t testing.TB, dir string) *sql.DB {
	t.Helper()
	m := store.New(dir, store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	db, err := m.Open("svc")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db, []string{Migration, "CREATE TABLE app (v TEXT)"}); err != nil {
		t.Fatal(err)
	}
	return db
}

func newEnv(t testing.TB) *env {
	t.Helper()
	fake := clock.NewFake(start)
	bus := NewBus(options(fake))
	db := openDB(t, t.TempDir())
	bus.Register(db)
	return &env{db: db, clock: fake, bus: bus}
}

func (e *env) publish(t testing.TB, eventType, subject string) Event {
	t.Helper()
	ev := New("test/source", eventType, subject, []byte("payload"), e.clock.Now())
	err := store.InTx(ctx, e.db, func(tx *sql.Tx) error { return Append(ctx, tx, ev) })
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func (e *env) drain(t testing.TB) int {
	t.Helper()
	n, err := e.bus.Drain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) stats(t testing.TB) (int, int) {
	t.Helper()
	pending, dead, err := e.bus.Stats(ctx, e.db)
	if err != nil {
		t.Fatal(err)
	}
	return pending, dead
}

func execAll(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, q := range statements {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func ok(context.Context, Event) error { return nil }

func TestNewBuildsACloudEvent(t *testing.T) {
	ev := New("src", "type", "subj", []byte("d"), start)
	if ev.SpecVersion != "1.0" || ev.ID == "" || ev.Source != "src" || ev.Type != "type" || ev.Subject != "subj" || string(ev.Data) != "d" || !ev.Time.Equal(start) {
		t.Fatalf("%+v", ev)
	}
	if other := New("src", "type", "subj", nil, start); other.ID == ev.ID {
		t.Fatal("IDs must be unique")
	}
}

func TestDefaultOptionsAreUsable(t *testing.T) {
	o := DefaultOptions(clock.Real{})
	if o.PollInterval <= 0 || o.HandlerTimeout <= 0 || o.BaseBackoff <= 0 || o.MaxBackoff < o.BaseBackoff || o.MaxAttempts < 1 || o.BatchSize < 1 {
		t.Fatalf("%+v", o)
	}
}

func TestDeliversAndRemovesAnEvent(t *testing.T) {
	e := newEnv(t)
	var got []Event
	e.bus.Subscribe("sub", "created", func(_ context.Context, ev Event) error { got = append(got, ev); return nil })
	want := e.publish(t, "created", "a")
	if n := e.drain(t); n != 1 {
		t.Fatalf("finished %d", n)
	}
	if len(got) != 1 || got[0].ID != want.ID || got[0].Source != want.Source || got[0].Type != "created" || got[0].Subject != "a" || string(got[0].Data) != "payload" || got[0].SpecVersion != "1.0" || !got[0].Time.Equal(start) {
		t.Fatalf("%+v", got)
	}
	if pending, dead := e.stats(t); pending != 0 || dead != 0 {
		t.Fatalf("pending %d, dead %d", pending, dead)
	}
	if n := e.drain(t); n != 0 || len(got) != 1 {
		t.Fatalf("delivered again: %d, %d", n, len(got))
	}
}

func TestRolledBackEventIsNeverDelivered(t *testing.T) {
	e := newEnv(t)
	called := false
	e.bus.Subscribe("sub", AllTypes, func(context.Context, Event) error { called = true; return nil })
	boom := errors.New("boom")
	err := store.InTx(ctx, e.db, func(tx *sql.Tx) error {
		if err := Append(ctx, tx, New("s", "t", "", nil, start)); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if e.drain(t); called {
		t.Fatal("an event from a failed transaction was delivered")
	}
}

func TestDataAndEventCommitTogether(t *testing.T) {
	e := newEnv(t)
	err := store.InTx(ctx, e.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO app VALUES ('row')`); err != nil {
			return err
		}
		return Append(ctx, tx, New("s", "t", "", nil, start))
	})
	if err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM app`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows %d, %v", rows, err)
	}
	if pending, _ := e.stats(t); pending != 1 {
		t.Fatalf("pending %d", pending)
	}
}

func TestSubscriptionsFilterByType(t *testing.T) {
	e := newEnv(t)
	var exact, all int
	e.bus.Subscribe("exact", "wanted", func(context.Context, Event) error { exact++; return nil })
	e.bus.Subscribe("all", AllTypes, func(context.Context, Event) error { all++; return nil })
	e.publish(t, "wanted", "")
	e.publish(t, "other", "")
	if n := e.drain(t); n != 2 || exact != 1 || all != 2 {
		t.Fatalf("finished %d, exact %d, all %d", n, exact, all)
	}
}

func TestEventWithNoSubscribersIsRemoved(t *testing.T) {
	e := newEnv(t)
	e.publish(t, "nobody", "")
	if n := e.drain(t); n != 1 {
		t.Fatalf("finished %d", n)
	}
	if pending, _ := e.stats(t); pending != 0 {
		t.Fatalf("pending %d", pending)
	}
}

func TestDeliversInOrder(t *testing.T) {
	e := newEnv(t)
	var got []string
	e.bus.Subscribe("sub", AllTypes, func(_ context.Context, ev Event) error { got = append(got, ev.Subject); return nil })
	for _, s := range []string{"1", "2", "3"} {
		e.publish(t, "t", s)
	}
	e.drain(t)
	if strings.Join(got, "") != "123" {
		t.Fatalf("%v", got)
	}
}

func TestBatchSizeLimitsOneDrain(t *testing.T) {
	e := newEnv(t)
	for range 11 {
		e.publish(t, "t", "")
	}
	if n := e.drain(t); n != 10 {
		t.Fatalf("first drain finished %d", n)
	}
	if n := e.drain(t); n != 1 {
		t.Fatalf("second drain finished %d", n)
	}
}

func TestOnlyTheFailedSubscriberIsRetried(t *testing.T) {
	e := newEnv(t)
	var good, bad int
	fail := true
	e.bus.Subscribe("good", AllTypes, func(context.Context, Event) error { good++; return nil })
	e.bus.Subscribe("bad", AllTypes, func(context.Context, Event) error {
		bad++
		if fail {
			return errors.New("not yet")
		}
		return nil
	})
	e.publish(t, "t", "")
	if n := e.drain(t); n != 0 || good != 1 || bad != 1 {
		t.Fatalf("finished %d, good %d, bad %d", n, good, bad)
	}
	if n := e.drain(t); n != 0 || bad != 1 {
		t.Fatalf("retried before its backoff: finished %d, bad %d", n, bad)
	}
	fail = false
	e.clock.Advance(time.Second)
	if n := e.drain(t); n != 1 || good != 1 || bad != 2 {
		t.Fatalf("after backoff: finished %d, good %d, bad %d", n, good, bad)
	}
}

func TestSuccessfulRedeliveryDoesNotRepeatAcrossRestart(t *testing.T) {
	e := newEnv(t)
	good := 0
	e.bus.Subscribe("good", AllTypes, func(context.Context, Event) error { good++; return nil })
	e.bus.Subscribe("bad", AllTypes, func(context.Context, Event) error { return errors.New("no") })
	e.publish(t, "t", "")
	e.drain(t)

	restarted := NewBus(options(e.clock))
	restarted.Register(e.db)
	restarted.Subscribe("good", AllTypes, func(context.Context, Event) error { good++; return nil })
	restarted.Subscribe("bad", AllTypes, ok)
	e.clock.Advance(time.Second)
	if n, err := restarted.Drain(ctx); err != nil || n != 1 {
		t.Fatalf("finished %d, %v", n, err)
	}
	if good != 1 {
		t.Fatalf("good ran %d times; the stored record should have prevented the repeat", good)
	}
}

func TestBackoffDoublesUpToTheCap(t *testing.T) {
	e := newEnv(t)
	e.bus.opts.MaxAttempts = 100
	e.bus.Subscribe("bad", AllTypes, func(context.Context, Event) error { return errors.New("no") })
	e.publish(t, "t", "")
	for _, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second} {
		e.drain(t)
		e.clock.Advance(want - time.Millisecond)
		batch, err := e.bus.ready(ctx, e.db)
		if err != nil || len(batch) != 0 {
			t.Fatalf("due before a %v backoff ended: %d, %v", want, len(batch), err)
		}
		e.clock.Advance(time.Millisecond)
		batch, err = e.bus.ready(ctx, e.db)
		if err != nil || len(batch) != 1 {
			t.Fatalf("not due after a %v backoff: %d, %v", want, len(batch), err)
		}
	}
}

func TestBackoffStaysBoundedAfterManyAttempts(t *testing.T) {
	b := NewBus(options(clock.NewFake(start)))
	if got := b.backoff(1000); got != b.opts.MaxBackoff {
		t.Fatalf("backoff = %v", got)
	}
	if got := b.backoff(1); got != b.opts.BaseBackoff {
		t.Fatalf("backoff = %v", got)
	}
}

func TestEventIsSetAsideAfterMaxAttempts(t *testing.T) {
	e := newEnv(t)
	calls := 0
	e.bus.Subscribe("bad", AllTypes, func(context.Context, Event) error { calls++; return errors.New("always fails") })
	e.publish(t, "t", "")
	for range 2 {
		e.drain(t)
		if pending, dead := e.stats(t); pending != 1 || dead != 0 {
			t.Fatalf("before the limit: pending %d, dead %d", pending, dead)
		}
		e.clock.Advance(time.Hour)
	}
	e.drain(t)
	if pending, dead := e.stats(t); pending != 0 || dead != 1 {
		t.Fatalf("at the limit: pending %d, dead %d", pending, dead)
	}
	e.clock.Advance(time.Hour)
	e.drain(t)
	if calls != 3 {
		t.Fatalf("handler ran %d times", calls)
	}
	var lastError string
	var attempts int
	if err := e.db.QueryRow(`SELECT last_error, attempts FROM outbox`).Scan(&lastError, &attempts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lastError, "bad: always fails") || attempts != 3 {
		t.Fatalf("%q, %d", lastError, attempts)
	}
}

func TestPanicCountsAsAFailedDelivery(t *testing.T) {
	e := newEnv(t)
	e.bus.Subscribe("bad", AllTypes, func(context.Context, Event) error { panic("boom") })
	e.publish(t, "t", "")
	if n := e.drain(t); n != 0 {
		t.Fatalf("finished %d", n)
	}
	var lastError string
	if err := e.db.QueryRow(`SELECT last_error FROM outbox`).Scan(&lastError); err != nil || !strings.Contains(lastError, "panic: boom") {
		t.Fatalf("%q, %v", lastError, err)
	}
}

func TestHandlerGetsADeadline(t *testing.T) {
	e := newEnv(t)
	var deadline time.Time
	e.bus.Subscribe("sub", AllTypes, func(c context.Context, _ Event) error { deadline, _ = c.Deadline(); return nil })
	e.publish(t, "t", "")
	before := time.Now()
	e.drain(t)
	if deadline.Before(before.Add(30 * time.Second)) {
		t.Fatalf("deadline = %v", deadline)
	}
}

func TestShutdownDoesNotUseUpAnAttempt(t *testing.T) {
	e := newEnv(t)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.bus.Subscribe("sub", AllTypes, func(context.Context, Event) error { cancel(); return errors.New("interrupted") })
	e.publish(t, "t", "")
	if _, err := e.bus.Drain(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	var attempts int
	if err := e.db.QueryRow(`SELECT attempts FROM outbox`).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("attempts %d, %v", attempts, err)
	}
}

func TestBrokenSourceDoesNotStopOthers(t *testing.T) {
	e := newEnv(t)
	broken := openDB(t, t.TempDir())
	execAll(t, broken, "DROP TABLE outbox_delivered", "DROP TABLE outbox")
	bus := NewBus(options(e.clock))
	bus.Register(broken)
	bus.Register(e.db)
	got := 0
	bus.Subscribe("sub", AllTypes, func(context.Context, Event) error { got++; return nil })
	e.publish(t, "t", "")
	n, err := bus.Drain(ctx)
	if err == nil || n != 1 || got != 1 {
		t.Fatalf("finished %d, got %d, err %v", n, got, err)
	}
}

func TestDatabaseFailuresAreReported(t *testing.T) {
	const fails = "SELECT RAISE(ABORT, 'injected')"
	for name, setup := range map[string][]string{
		"reading":       {"DROP TABLE outbox_delivered", "DROP TABLE outbox"},
		"scanning":      {"DROP TABLE outbox_delivered", "DROP TABLE outbox", "CREATE TABLE outbox (seq INTEGER PRIMARY KEY, id TEXT, source TEXT, type TEXT, subject TEXT, time INT, data BLOB, attempts INT, next_attempt_at INT, dead INT, last_error TEXT)", "INSERT INTO outbox (seq, attempts, next_attempt_at, dead) VALUES (1, 0, 0, 0)"},
		"recordKeeping": {"DROP TABLE outbox_delivered"},
		"finishing":     {"CREATE TRIGGER f BEFORE DELETE ON outbox BEGIN " + fails + "; END"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.bus.Subscribe("sub", AllTypes, ok)
			e.publish(t, "t", "")
			execAll(t, e.db, setup...)
			n, err := e.bus.Drain(ctx)
			if err == nil || n != 0 {
				t.Fatalf("finished %d, err %v", n, err)
			}
		})
	}
}

func TestMarkingErrorIsReported(t *testing.T) {
	e := newEnv(t)
	e.bus.Subscribe("good", AllTypes, ok)
	e.bus.Subscribe("bad", AllTypes, func(context.Context, Event) error { return errors.New("no") })
	e.publish(t, "t", "")
	execAll(t, e.db, "CREATE TRIGGER f BEFORE INSERT ON outbox_delivered BEGIN SELECT RAISE(ABORT, 'injected'); END")
	if _, err := e.bus.Drain(ctx); err == nil {
		t.Fatal("expected an error")
	}
}

// TestBatchResultsSaveTogether checks that a failure to save loses no progress silently:
// nothing in the batch counts as finished, and all of it is retried.
func TestBatchResultsSaveTogether(t *testing.T) {
	e := newEnv(t)
	calls := 0
	e.bus.Subscribe("sub", AllTypes, func(context.Context, Event) error { calls++; return nil })
	e.publish(t, "t", "")
	e.publish(t, "t", "")
	execAll(t, e.db, "CREATE TRIGGER f BEFORE DELETE ON outbox WHEN old.seq = 2 BEGIN SELECT RAISE(ABORT, 'injected'); END")
	if n, err := e.bus.Drain(ctx); err == nil || n != 0 {
		t.Fatalf("finished %d, err %v", n, err)
	}
	if pending, _ := e.stats(t); pending != 2 {
		t.Fatalf("pending %d: the first delete should have rolled back", pending)
	}
	execAll(t, e.db, "DROP TRIGGER f")
	if n := e.drain(t); n != 2 || calls != 4 {
		t.Fatalf("finished %d, calls %d", n, calls)
	}
}

// TestRunEmptiesABacklogWithoutWaitingToPoll guards against a bug found by measurement:
// sitting out a poll interval after each full batch capped delivery at a low rate.
func TestRunEmptiesABacklogWithoutWaitingToPoll(t *testing.T) {
	e := newEnv(t)
	e.bus.opts.PollInterval = time.Hour
	for range 25 { // More than two batches.
		e.publish(t, "t", "")
	}
	cctx, cancel := context.WithCancel(ctx)
	got := make(chan struct{}, 25)
	e.bus.Subscribe("sub", AllTypes, func(context.Context, Event) error { got <- struct{}{}; return nil })
	done := make(chan error, 1)
	go func() { done <- e.bus.Run(cctx) }()
	for i := range 25 {
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatalf("stopped after %d of 25 events", i)
		}
	}
	waitFor(t, "the outbox to empty", func() bool {
		pending, _ := e.stats(t)
		return pending == 0
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestShutdownSavesCompletedWork checks that events finished before a shutdown aren't
// delivered again afterwards.
func TestShutdownSavesCompletedWork(t *testing.T) {
	e := newEnv(t)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	calls := 0
	e.bus.Subscribe("sub", AllTypes, func(context.Context, Event) error {
		calls++
		if calls == 2 {
			cancel()
		}
		return nil
	})
	e.publish(t, "t", "first")
	e.publish(t, "t", "second")
	n, err := e.bus.Drain(cctx)
	if !errors.Is(err, context.Canceled) || n != 1 {
		t.Fatalf("finished %d, err %v", n, err)
	}
	if pending, _ := e.stats(t); pending != 1 {
		t.Fatalf("pending %d", pending)
	}
}

func TestFailureRecordingErrorIsReported(t *testing.T) {
	e := newEnv(t)
	e.bus.Subscribe("bad", AllTypes, func(context.Context, Event) error { return errors.New("no") })
	e.publish(t, "t", "")
	execAll(t, e.db, "CREATE TRIGGER f BEFORE UPDATE ON outbox BEGIN SELECT RAISE(ABORT, 'injected'); END")
	if _, err := e.bus.Drain(ctx); err == nil {
		t.Fatal("expected an error")
	}
}

func TestAppendAndStatsReportFailures(t *testing.T) {
	e := newEnv(t)
	execAll(t, e.db, "DROP TABLE outbox_delivered", "DROP TABLE outbox")
	err := store.InTx(ctx, e.db, func(tx *sql.Tx) error { return Append(ctx, tx, New("s", "t", "", nil, start)) })
	if err == nil {
		t.Fatal("expected Append to fail")
	}
	if _, _, err := e.bus.Stats(ctx, e.db); err == nil {
		t.Fatal("expected Stats to fail")
	}
}

func TestNotifyNeverBlocks(t *testing.T) {
	b := NewBus(options(clock.NewFake(start)))
	b.Notify()
	b.Notify() // The second has nowhere to go, and must not block.
	if len(b.wake) != 1 {
		t.Fatalf("pending wake-ups = %d", len(b.wake))
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRunDeliversOnNotifyAndOnPoll(t *testing.T) {
	for name, opts := range map[string]struct {
		poll   time.Duration
		notify bool
	}{"notify": {time.Hour, true}, "poll": {time.Millisecond, false}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.bus.opts.PollInterval = opts.poll
			var mu sync.Mutex
			got := 0
			e.bus.Subscribe("sub", AllTypes, func(context.Context, Event) error {
				mu.Lock()
				defer mu.Unlock()
				got++
				return nil
			})
			cctx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- e.bus.Run(cctx) }()
			time.Sleep(5 * time.Millisecond) // Lets the first drain finish, so delivery depends on the wake-up.
			e.publish(t, "t", "")
			if opts.notify {
				e.bus.Notify()
			}
			waitFor(t, "delivery", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return got == 1
			})
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRunReturnsAnErrorForASupervisor(t *testing.T) {
	e := newEnv(t)
	execAll(t, e.db, "DROP TABLE outbox_delivered", "DROP TABLE outbox")
	if err := e.bus.Run(ctx); err == nil {
		t.Fatal("expected an error")
	}
}

func TestRunStopsCleanlyWhenCancelledDuringAFailure(t *testing.T) {
	e := newEnv(t)
	cctx, cancel := context.WithCancel(ctx)
	e.bus.Subscribe("sub", AllTypes, func(context.Context, Event) error { cancel(); return nil })
	e.publish(t, "t", "")
	if err := e.bus.Run(cctx); err != nil {
		t.Fatalf("err = %v", err)
	}
}

// TestPropertyNoEventIsLost runs random publishes, failures and time passing, and checks
// that every committed event is eventually delivered.
func TestPropertyNoEventIsLost(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		e := newEnv(t)
		e.bus.opts.MaxAttempts = 1 << 20
		published := map[string]bool{}
		delivered := map[string]int{}
		fail := false
		e.bus.Subscribe("sub", AllTypes, func(_ context.Context, ev Event) error {
			if !published[ev.ID] {
				rt.Fatalf("delivered unknown event %s", ev.ID)
			}
			if fail {
				return errors.New("failing")
			}
			delivered[ev.ID]++
			return nil
		})
		rt.Repeat(map[string]func(*rapid.T){
			"publish": func(*rapid.T) { published[e.publish(t, "t", "").ID] = true },
			"drain":   func(*rapid.T) { e.drain(t) },
			"toggle":  func(*rapid.T) { fail = !fail },
			"wait": func(rt *rapid.T) {
				e.clock.Advance(time.Duration(rapid.IntRange(1, 5).Draw(rt, "seconds")) * time.Second)
			},
		})
		fail = false
		for {
			pending, _ := e.stats(t)
			if pending == 0 {
				break
			}
			e.clock.Advance(time.Minute)
			e.drain(t)
		}
		for id := range published {
			if delivered[id] != 1 {
				rt.Fatalf("event %s delivered %d times", id, delivered[id])
			}
		}
	})
}

// TestCrashHelper isn't a real test. It's the process TestEventsSurviveACrash kills.
func TestCrashHelper(t *testing.T) {
	dir := os.Getenv(crashDirEnv)
	if dir == "" {
		t.Skip("only runs as a child of TestEventsSurviveACrash")
	}
	db := openDB(t, dir)
	log, err := os.OpenFile(filepath.Join(dir, "delivered.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	bus := NewBus(options(clock.Real{}))
	bus.Register(db)
	bus.Subscribe("sub", AllTypes, func(_ context.Context, ev Event) error {
		_, err := log.WriteString(ev.ID + "\n")
		return err
	})
	go func() { _ = bus.Run(ctx) }()
	for {
		ev := New("s", "t", "", nil, time.Now())
		err := store.InTx(ctx, db, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`INSERT INTO app VALUES (?)`, ev.ID); err != nil {
				return err
			}
			return Append(ctx, tx, ev)
		})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println("ACK", ev.ID)
		bus.Notify()
	}
}

// TestEventsSurviveACrash force-kills a process that's publishing and delivering, several
// times, then checks that every event it committed is delivered after recovery.
func TestEventsSurviveACrash(t *testing.T) {
	dir := t.TempDir()
	acked := map[string]bool{}
	for range 3 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelper$")
		cmd.Env = append(os.Environ(), crashDirEnv+"="+dir)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(out)
		for round := 0; round < 200 && sc.Scan(); {
			if id, found := strings.CutPrefix(sc.Text(), "ACK "); found {
				acked[id] = true
				round++
			}
		}
		if err := cmd.Process.Kill(); err != nil { // SIGKILL: no cleanup runs.
			t.Fatal(err)
		}
		_ = cmd.Wait()
	}
	if len(acked) < 600 {
		t.Fatalf("helper only acknowledged %d events", len(acked))
	}

	db := openDB(t, dir)
	seen := map[string]bool{}
	logged, err := os.ReadFile(filepath.Join(dir, "delivered.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range strings.Fields(string(logged)) {
		seen[id] = true
	}
	bus := NewBus(options(clock.NewFake(time.Now().Add(time.Hour))))
	bus.Register(db)
	bus.Subscribe("sub", AllTypes, func(_ context.Context, ev Event) error { seen[ev.ID] = true; return nil })
	inFlight, _, err := bus.Stats(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d events acknowledged, %d still undelivered when the process died", len(acked), inFlight)
	for {
		pending, _, err := bus.Stats(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if pending == 0 {
			break
		}
		if _, err := bus.Drain(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for id := range acked {
		if !seen[id] {
			t.Fatalf("acknowledged event %s was never delivered", id)
		}
	}
	rows, err := db.Query(`SELECT v FROM app`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	saved := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		saved++
		if !seen[id] {
			t.Fatalf("data for %s was saved, but its event was lost", id)
		}
	}
	if saved < len(acked) {
		t.Fatalf("saved %d rows, but %d were acknowledged", saved, len(acked))
	}
}

func BenchmarkPublishAndDeliver(b *testing.B) {
	e := newEnv(b)
	e.bus.Subscribe("sub", AllTypes, ok)
	for b.Loop() {
		e.publish(b, "t", "")
		e.drain(b)
	}
}
