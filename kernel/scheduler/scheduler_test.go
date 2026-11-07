package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
	"pgregory.net/rapid"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

var (
	ctx   = context.Background()
	start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

type env struct {
	db    *sql.DB
	clock *clock.Fake
	sched *Scheduler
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

func options(c clock.Clock) Options {
	return Options{Clock: c, PollInterval: time.Millisecond, HandlerTimeout: time.Minute, BaseBackoff: time.Second, MaxBackoff: 4 * time.Second, BatchSize: 10}
}

func newEnv(t testing.TB) *env {
	t.Helper()
	fake := clock.NewFake(start)
	s := New(options(fake))
	db := openDB(t, t.TempDir())
	s.Register(db)
	return &env{db: db, clock: fake, sched: s}
}

func (e *env) schedule(t testing.TB, tm Timer) {
	t.Helper()
	if err := store.InTx(ctx, e.db, func(tx *sql.Tx) error { return Schedule(ctx, tx, tm) }); err != nil {
		t.Fatal(err)
	}
}

func (e *env) tick(t testing.TB) int {
	t.Helper()
	n, err := e.sched.Tick(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) count(t testing.TB) int {
	t.Helper()
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM timers`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func execAll(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, q := range statements {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDefaultOptionsAreUsable(t *testing.T) {
	o := DefaultOptions(clock.Real{})
	if o.PollInterval <= 0 || o.HandlerTimeout <= 0 || o.BaseBackoff <= 0 || o.MaxBackoff < o.BaseBackoff || o.BatchSize < 1 {
		t.Fatalf("%+v", o)
	}
}

func TestOneShotFiresExactlyWhenDueThenIsRemoved(t *testing.T) {
	e := newEnv(t)
	var got []Timer
	e.sched.Handle("k", func(_ context.Context, tm Timer) error { got = append(got, tm); return nil })
	at := start.Add(time.Minute)
	e.schedule(t, Timer{Kind: "k", Key: "a", At: at, Payload: []byte("p")})

	e.clock.Advance(time.Minute - time.Millisecond)
	if n := e.tick(t); n != 0 || len(got) != 0 {
		t.Fatalf("fired early: %d", n)
	}
	e.clock.Advance(time.Millisecond)
	if n := e.tick(t); n != 1 || len(got) != 1 {
		t.Fatalf("didn't fire when due: %d", n)
	}
	if g := got[0]; g.Kind != "k" || g.Key != "a" || !g.At.Equal(at) || string(g.Payload) != "p" || g.Every != 0 {
		t.Fatalf("%+v", g)
	}
	if e.count(t) != 0 {
		t.Fatal("a one-shot timer should be removed")
	}
	if n := e.tick(t); n != 0 || len(got) != 1 {
		t.Fatal("fired twice")
	}
}

func TestRecurringFiresRepeatedly(t *testing.T) {
	e := newEnv(t)
	fires := 0
	var every time.Duration
	e.sched.Handle("k", func(_ context.Context, tm Timer) error { fires++; every = tm.Every; return nil })
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start, Every: time.Minute})
	for want := 1; want <= 3; want++ {
		e.tick(t)
		if fires != want {
			t.Fatalf("fires = %d, want %d", fires, want)
		}
		e.tick(t) // Not due again until a minute passes.
		if fires != want {
			t.Fatal("fired before its interval passed")
		}
		e.clock.Advance(time.Minute)
	}
	if every != time.Minute || e.count(t) != 1 {
		t.Fatalf("every %v, count %d", every, e.count(t))
	}
}

func TestLongOutageFiresRecurringOnce(t *testing.T) {
	e := newEnv(t)
	fires := 0
	e.sched.Handle("k", func(context.Context, Timer) error { fires++; return nil })
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start, Every: time.Minute})
	e.clock.Advance(24 * time.Hour)
	e.tick(t)
	e.tick(t)
	if fires != 1 {
		t.Fatalf("fires = %d: missed runs shouldn't pile up", fires)
	}
}

func TestScheduleIsPartOfTheTransaction(t *testing.T) {
	e := newEnv(t)
	boom := errors.New("boom")
	err := store.InTx(ctx, e.db, func(tx *sql.Tx) error {
		if err := Schedule(ctx, tx, Timer{Kind: "k", Key: "a", At: start}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) || e.count(t) != 0 {
		t.Fatalf("%v, %d", err, e.count(t))
	}
}

func TestTimersSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	fake := clock.NewFake(start)
	first := New(options(fake))
	m := store.New(dir, store.Normal)
	db, err := m.Open("svc")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db, []string{Migration}); err != nil {
		t.Fatal(err)
	}
	first.Register(db)
	if err := store.InTx(ctx, db, func(tx *sql.Tx) error {
		return Schedule(ctx, tx, Timer{Kind: "k", Key: "a", At: start.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	m2 := store.New(dir, store.Normal)
	defer m2.Close()
	db2, err := m2.Open("svc")
	if err != nil {
		t.Fatal(err)
	}
	second := New(options(fake))
	second.Register(db2)
	fires := 0
	second.Handle("k", func(context.Context, Timer) error { fires++; return nil })
	fake.Advance(time.Hour)
	if n, err := second.Tick(ctx); err != nil || n != 1 || fires != 1 {
		t.Fatalf("n %d, fires %d, %v", n, fires, err)
	}
}

func TestScheduleReplacesAndResets(t *testing.T) {
	e := newEnv(t)
	var payload string
	fail := true
	e.sched.Handle("k", func(_ context.Context, tm Timer) error {
		payload = string(tm.Payload)
		if fail {
			return errors.New("no")
		}
		return nil
	})
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start, Payload: []byte("old")})
	e.tick(t)
	var attempts int
	var lastError sql.NullString
	if err := e.db.QueryRow(`SELECT attempts, last_error FROM timers`).Scan(&attempts, &lastError); err != nil || attempts != 1 || !lastError.Valid {
		t.Fatalf("%d, %v, %v", attempts, lastError, err)
	}
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start, Every: time.Minute, Payload: []byte("new")})
	if err := e.db.QueryRow(`SELECT attempts, last_error FROM timers`).Scan(&attempts, &lastError); err != nil || attempts != 0 || lastError.Valid {
		t.Fatalf("not reset: %d, %v, %v", attempts, lastError, err)
	}
	fail = false
	e.tick(t)
	if payload != "new" || e.count(t) != 1 {
		t.Fatalf("payload %q, count %d", payload, e.count(t))
	}
}

func TestEnsureKeepsAnExistingTimer(t *testing.T) {
	e := newEnv(t)
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start.Add(time.Hour), Payload: []byte("first")})
	if err := store.InTx(ctx, e.db, func(tx *sql.Tx) error {
		return Ensure(ctx, tx, Timer{Kind: "k", Key: "a", At: start, Every: time.Minute, Payload: []byte("second")})
	}); err != nil {
		t.Fatal(err)
	}
	var due int64
	var payload string
	if err := e.db.QueryRow(`SELECT due_at, payload FROM timers`).Scan(&due, &payload); err != nil {
		t.Fatal(err)
	}
	if due != start.Add(time.Hour).UnixMilli() || payload != "first" {
		t.Fatalf("%d, %q", due, payload)
	}
	if err := store.InTx(ctx, e.db, func(tx *sql.Tx) error {
		return Ensure(ctx, tx, Timer{Kind: "k", Key: "b", At: start, Every: time.Minute})
	}); err != nil || e.count(t) != 2 {
		t.Fatalf("%v, %d", err, e.count(t))
	}
}

func TestCancel(t *testing.T) {
	e := newEnv(t)
	fires := 0
	e.sched.Handle("k", func(context.Context, Timer) error { fires++; return nil })
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start})
	e.schedule(t, Timer{Kind: "k", Key: "b", At: start})
	for range 2 { // Cancelling twice is fine.
		if err := store.InTx(ctx, e.db, func(tx *sql.Tx) error { return Cancel(ctx, tx, "k", "a") }); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.tick(t); n != 1 || fires != 1 {
		t.Fatalf("n %d, fires %d", n, fires)
	}
}

func TestFailureRetriesWithIncreasingDelays(t *testing.T) {
	e := newEnv(t)
	calls := 0
	e.sched.Handle("k", func(context.Context, Timer) error { calls++; return errors.New("not yet") })
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start})
	for i, wait := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second} {
		if n := e.tick(t); n != 0 || calls != i+1 {
			t.Fatalf("attempt %d: n %d, calls %d", i, n, calls)
		}
		e.clock.Advance(wait - time.Millisecond)
		e.tick(t)
		if calls != i+1 {
			t.Fatalf("retried before its %v delay", wait)
		}
		e.clock.Advance(time.Millisecond)
	}
	var lastError string
	var attempts int
	if err := e.db.QueryRow(`SELECT last_error, attempts FROM timers`).Scan(&lastError, &attempts); err != nil || lastError != "not yet" || attempts != 4 {
		t.Fatalf("%q, %d, %v", lastError, attempts, err)
	}
}

func TestRecurringFailureRetriesThenResumes(t *testing.T) {
	e := newEnv(t)
	fail := true
	e.sched.Handle("k", func(context.Context, Timer) error {
		if fail {
			return errors.New("no")
		}
		return nil
	})
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start, Every: time.Minute})
	e.tick(t)
	fail = false
	e.clock.Advance(time.Second)
	if n := e.tick(t); n != 1 {
		t.Fatalf("n = %d", n)
	}
	var attempts int
	var lastError sql.NullString
	if err := e.db.QueryRow(`SELECT attempts, last_error FROM timers`).Scan(&attempts, &lastError); err != nil || attempts != 0 || lastError.Valid {
		t.Fatalf("not reset after success: %d, %v, %v", attempts, lastError, err)
	}
}

func TestBackoffStaysBounded(t *testing.T) {
	s := New(options(clock.NewFake(start)))
	if got := s.backoff(1000); got != 4*time.Second {
		t.Fatalf("backoff = %v", got)
	}
}

func TestPanicCountsAsAFailure(t *testing.T) {
	e := newEnv(t)
	e.sched.Handle("k", func(context.Context, Timer) error { panic("boom") })
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start})
	if n := e.tick(t); n != 0 {
		t.Fatalf("n = %d", n)
	}
	var lastError string
	if err := e.db.QueryRow(`SELECT last_error FROM timers`).Scan(&lastError); err != nil || !strings.Contains(lastError, "panic: boom") {
		t.Fatalf("%q, %v", lastError, err)
	}
}

func TestUnknownKindRetriesInsteadOfDisappearing(t *testing.T) {
	e := newEnv(t)
	e.schedule(t, Timer{Kind: "unknown", Key: "a", At: start})
	if n := e.tick(t); n != 0 || e.count(t) != 1 {
		t.Fatalf("n %d, count %d", n, e.count(t))
	}
	var lastError string
	if err := e.db.QueryRow(`SELECT last_error FROM timers`).Scan(&lastError); err != nil || !strings.Contains(lastError, "no handler") {
		t.Fatalf("%q, %v", lastError, err)
	}
}

func TestHandlerGetsADeadline(t *testing.T) {
	e := newEnv(t)
	var deadline time.Time
	e.sched.Handle("k", func(c context.Context, _ Timer) error { deadline, _ = c.Deadline(); return nil })
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start})
	before := time.Now()
	e.tick(t)
	if deadline.Before(before.Add(30 * time.Second)) {
		t.Fatalf("deadline = %v", deadline)
	}
}

func TestReschedulingDuringHandlerKeepsTheNewSchedule(t *testing.T) {
	for name, tc := range map[string]struct {
		every time.Duration
		cause error
	}{"one-shot": {0, nil}, "recurring": {time.Minute, nil}, "failure": {0, errors.New("no")}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			later := start.Add(time.Hour)
			e.sched.Handle("k", func(context.Context, Timer) error {
				e.schedule(t, Timer{Kind: "k", Key: "a", At: later})
				return tc.cause
			})
			e.schedule(t, Timer{Kind: "k", Key: "a", At: start, Every: tc.every})
			e.tick(t)
			var due int64
			if err := e.db.QueryRow(`SELECT due_at FROM timers`).Scan(&due); err != nil || due != later.UnixMilli() {
				t.Fatalf("due %d, %v", due, err)
			}
		})
	}
}

func TestBatchSizeAndOrder(t *testing.T) {
	e := newEnv(t)
	var keys []string
	e.sched.Handle("k", func(_ context.Context, tm Timer) error { keys = append(keys, tm.Key); return nil })
	for i := 11; i > 0; i-- {
		e.schedule(t, Timer{Kind: "k", Key: string(rune('a' + i)), At: start.Add(time.Duration(i) * time.Millisecond)})
	}
	e.clock.Advance(time.Second)
	if n := e.tick(t); n != 10 {
		t.Fatalf("n = %d", n)
	}
	if keys[0] != "b" || keys[9] != "k" {
		t.Fatalf("not in due order: %v", keys)
	}
	if n := e.tick(t); n != 1 {
		t.Fatalf("n = %d", n)
	}
}

func TestShutdownLeavesTheCurrentTimerDueAndSavesEarlierOnes(t *testing.T) {
	e := newEnv(t)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.sched.Handle("first", func(context.Context, Timer) error { return nil })
	e.sched.Handle("second", func(context.Context, Timer) error { cancel(); return errors.New("interrupted") })
	e.schedule(t, Timer{Kind: "first", Key: "a", At: start})
	e.schedule(t, Timer{Kind: "second", Key: "a", At: start})
	n, err := e.sched.Tick(cctx)
	if !errors.Is(err, context.Canceled) || n != 1 {
		t.Fatalf("n %d, err %v", n, err)
	}
	var attempts int
	if err := e.db.QueryRow(`SELECT attempts FROM timers WHERE kind = 'second'`).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("attempts %d, %v", attempts, err)
	}
	if e.count(t) != 1 {
		t.Fatalf("count %d", e.count(t))
	}
}

func TestBrokenSourceDoesNotStopOthers(t *testing.T) {
	e := newEnv(t)
	broken := openDB(t, t.TempDir())
	execAll(t, broken, "DROP TABLE timers")
	s := New(options(e.clock))
	s.Register(broken)
	s.Register(e.db)
	fires := 0
	s.Handle("k", func(context.Context, Timer) error { fires++; return nil })
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start})
	n, err := s.Tick(ctx)
	if err == nil || n != 1 || fires != 1 {
		t.Fatalf("n %d, fires %d, err %v", n, fires, err)
	}
}

func TestDatabaseFailuresAreReported(t *testing.T) {
	const fail = "SELECT RAISE(ABORT, 'injected')"
	for name, setup := range map[string][]string{
		"reading":  {"DROP TABLE timers"},
		"scanning": {"DROP TABLE timers", "CREATE TABLE timers (kind TEXT, key TEXT, due_at INT, interval_ms INT, payload BLOB, attempts INT, last_error TEXT)", "INSERT INTO timers (key, due_at, interval_ms, attempts) VALUES ('a', 0, 0, 0)"},
		"removing": {"CREATE TRIGGER f BEFORE DELETE ON timers BEGIN " + fail + "; END"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.sched.Handle("k", func(context.Context, Timer) error { return nil })
			e.schedule(t, Timer{Kind: "k", Key: "a", At: start})
			execAll(t, e.db, setup...)
			if n, err := e.sched.Tick(ctx); err == nil || n != 0 {
				t.Fatalf("n %d, err %v", n, err)
			}
		})
	}
}

func TestUpdateFailuresAreReported(t *testing.T) {
	for name, tm := range map[string]struct {
		every time.Duration
		cause error
	}{"recurring": {time.Minute, nil}, "failure": {0, errors.New("no")}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.sched.Handle("k", func(context.Context, Timer) error { return tm.cause })
			e.schedule(t, Timer{Kind: "k", Key: "a", At: start, Every: tm.every})
			execAll(t, e.db, "CREATE TRIGGER f BEFORE UPDATE ON timers BEGIN SELECT RAISE(ABORT, 'injected'); END")
			if _, err := e.sched.Tick(ctx); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestWriteHelpersReportFailures(t *testing.T) {
	e := newEnv(t)
	execAll(t, e.db, "DROP TABLE timers")
	for name, fn := range map[string]func(*sql.Tx) error{
		"schedule": func(tx *sql.Tx) error { return Schedule(ctx, tx, Timer{Kind: "k", Key: "a", At: start}) },
		"ensure":   func(tx *sql.Tx) error { return Ensure(ctx, tx, Timer{Kind: "k", Key: "a", At: start}) },
		"cancel":   func(tx *sql.Tx) error { return Cancel(ctx, tx, "k", "a") },
	} {
		if err := store.InTx(ctx, e.db, fn); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestRunFiresDueTimersAndStops(t *testing.T) {
	e := newEnv(t)
	var fires atomic.Int64
	e.sched.Handle("k", func(context.Context, Timer) error { fires.Add(1); return nil })
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- e.sched.Run(cctx) }()
	time.Sleep(5 * time.Millisecond) // Lets Run go idle, so the timer is found by its next poll.
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start})
	deadline := time.Now().Add(5 * time.Second)
	for fires.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the timer never fired")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunEmptiesABacklogWithoutWaitingToPoll(t *testing.T) {
	e := newEnv(t)
	e.sched.opts.PollInterval = time.Hour
	var fires atomic.Int64
	e.sched.Handle("k", func(context.Context, Timer) error { fires.Add(1); return nil })
	for i := range 25 {
		e.schedule(t, Timer{Kind: "k", Key: string(rune('a' + i)), At: start})
	}
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- e.sched.Run(cctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for fires.Load() < 25 {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("stopped after %d of 25 timers", fires.Load())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunReturnsAnErrorForASupervisor(t *testing.T) {
	e := newEnv(t)
	execAll(t, e.db, "DROP TABLE timers")
	if err := e.sched.Run(ctx); err == nil {
		t.Fatal("expected an error")
	}
}

func TestRunStopsCleanlyWhenCancelledDuringAHandler(t *testing.T) {
	e := newEnv(t)
	cctx, cancel := context.WithCancel(ctx)
	e.sched.Handle("k", func(context.Context, Timer) error { cancel(); return nil })
	e.schedule(t, Timer{Kind: "k", Key: "a", At: start})
	if err := e.sched.Run(cctx); err != nil {
		t.Fatalf("err = %v", err)
	}
}

// TestPropertyTimersFollowTheModel compares random scheduling and time passing against a
// simple model: a timer fires only once it's due, and every due timer eventually fires.
func TestPropertyTimersFollowTheModel(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		e := newEnv(t)
		model := map[string]time.Time{}
		e.sched.Handle("k", func(_ context.Context, tm Timer) error {
			at, ok := model[tm.Key]
			if !ok {
				rt.Fatalf("fired cancelled or unknown timer %q", tm.Key)
			}
			if at.After(e.clock.Now()) {
				rt.Fatalf("timer %q fired early", tm.Key)
			}
			delete(model, tm.Key)
			return nil
		})
		keys := rapid.SampledFrom([]string{"a", "b", "c", "d"})
		rt.Repeat(map[string]func(*rapid.T){
			"schedule": func(rt *rapid.T) {
				key := keys.Draw(rt, "key")
				at := e.clock.Now().Add(time.Duration(rapid.IntRange(0, 10).Draw(rt, "seconds")) * time.Second)
				e.schedule(t, Timer{Kind: "k", Key: key, At: at})
				model[key] = at
			},
			"cancel": func(rt *rapid.T) {
				key := keys.Draw(rt, "key")
				if err := store.InTx(ctx, e.db, func(tx *sql.Tx) error { return Cancel(ctx, tx, "k", key) }); err != nil {
					rt.Fatal(err)
				}
				delete(model, key)
			},
			"wait": func(rt *rapid.T) {
				e.clock.Advance(time.Duration(rapid.IntRange(1, 5).Draw(rt, "seconds")) * time.Second)
			},
			"tick": func(*rapid.T) { e.tick(t) },
		})
		e.clock.Advance(time.Hour)
		e.tick(t)
		if len(model) != 0 {
			rt.Fatalf("timers never fired: %v", model)
		}
	})
}
