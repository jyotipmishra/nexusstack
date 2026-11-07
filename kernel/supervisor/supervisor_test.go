package supervisor

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

type env struct {
	sup   *Supervisor
	clock *clock.Fake
	slept []time.Duration
}

func newEnv() *env {
	e := &env{clock: clock.NewFake(start)}
	e.sup = New(Options{
		Clock: e.clock, BaseBackoff: time.Second, MaxBackoff: 4 * time.Second,
		MaxFailures: 5, HealthyAfter: time.Minute,
		Sleep: func(_ context.Context, d time.Duration) { e.slept = append(e.slept, d) },
	})
	return e
}

func TestTaskThatFinishesIsNotRestarted(t *testing.T) {
	e := newEnv()
	runs := 0
	e.sup.Add(Task{Name: "a", Run: func(context.Context) error { runs++; return nil }})
	if got := e.sup.Status()["a"].State; got != Pending {
		t.Fatalf("before Run: %s", got)
	}
	e.sup.Run(context.Background())
	if st := e.sup.Status()["a"]; runs != 1 || st.State != Finished || st.Restarts != 0 {
		t.Fatalf("runs %d, %+v", runs, st)
	}
}

func TestFailedTaskRestartsWithIncreasingDelays(t *testing.T) {
	e := newEnv()
	runs := 0
	e.sup.Add(Task{Name: "a", Run: func(context.Context) error {
		runs++
		if runs < 5 {
			return errors.New("not yet")
		}
		return nil
	}})
	e.sup.opts.MaxFailures = 100
	e.sup.Run(context.Background())
	st := e.sup.Status()["a"]
	if runs != 5 || st.State != Finished || st.Restarts != 4 || st.LastError != "not yet" {
		t.Fatalf("runs %d, %+v", runs, st)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second}
	if !slices.Equal(e.slept, want) {
		t.Fatalf("delays %v, want %v", e.slept, want)
	}
}

func TestTaskThatKeepsFailingBecomesDegraded(t *testing.T) {
	e := newEnv()
	runs := 0
	e.sup.Add(Task{Name: "a", Run: func(context.Context) error { runs++; return errors.New("broken") }})
	e.sup.Add(Task{Name: "fine", Run: func(context.Context) error { return nil }})
	e.sup.Run(context.Background())
	st := e.sup.Status()["a"]
	if runs != 5 || st.State != Degraded || st.Restarts != 4 || st.LastError != "broken" {
		t.Fatalf("runs %d, %+v", runs, st)
	}
	if got := e.sup.Degraded(); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("degraded = %v", got)
	}
}

func TestDegradedNamesAreSorted(t *testing.T) {
	e := newEnv()
	for _, name := range []string{"c", "a", "b"} {
		e.sup.Add(Task{Name: name, Run: func(context.Context) error { return errors.New("x") }})
	}
	e.sup.opts.MaxFailures = 1
	e.sup.Run(context.Background())
	if got := e.sup.Degraded(); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("degraded = %v", got)
	}
}

func TestLongHealthyRunResetsFailures(t *testing.T) {
	e := newEnv()
	e.sup.opts.MaxFailures = 2
	runs := 0
	e.sup.Add(Task{Name: "a", Run: func(context.Context) error {
		runs++
		if runs >= 4 {
			return nil
		}
		// Each run lasts exactly HealthyAfter, so failures never accumulate.
		e.clock.Advance(time.Minute)
		return errors.New("occasional")
	}})
	e.sup.Run(context.Background())
	if st := e.sup.Status()["a"]; runs != 4 || st.State != Finished {
		t.Fatalf("runs %d, %+v", runs, st)
	}
	if !slices.Equal(e.slept, []time.Duration{time.Second, time.Second, time.Second}) {
		t.Fatalf("delays %v: the first-failure delay should repeat after a reset", e.slept)
	}
}

func TestShortRunsDoNotResetFailures(t *testing.T) {
	e := newEnv()
	e.sup.opts.MaxFailures = 2
	runs := 0
	e.sup.Add(Task{Name: "a", Run: func(context.Context) error {
		runs++
		e.clock.Advance(time.Minute - time.Millisecond)
		return errors.New("flapping")
	}})
	e.sup.Run(context.Background())
	if runs != 2 || e.sup.Status()["a"].State != Degraded {
		t.Fatalf("runs %d, %+v", runs, e.sup.Status()["a"])
	}
}

func TestPanicIsContainedAndRestarted(t *testing.T) {
	e := newEnv()
	runs := 0
	e.sup.Add(Task{Name: "a", Run: func(context.Context) error {
		runs++
		if runs == 1 {
			panic("boom")
		}
		return nil
	}})
	e.sup.Run(context.Background())
	if st := e.sup.Status()["a"]; runs != 2 || st.State != Finished || st.LastError != "panic: boom" {
		t.Fatalf("runs %d, %+v", runs, st)
	}
}

func TestOneTaskFailingDoesNotAffectAnother(t *testing.T) {
	e := newEnv()
	e.sup.opts.Sleep = func(context.Context, time.Duration) {}
	e.sup.opts.MaxFailures = 1
	e.sup.Add(Task{Name: "bad", Run: func(context.Context) error { panic("boom") }})
	e.sup.Add(Task{Name: "good", Run: func(context.Context) error { return nil }})
	e.sup.Run(context.Background())
	if e.sup.Status()["good"].State != Finished {
		t.Fatalf("%+v", e.sup.Status())
	}
}

func TestShutdownStopsARunningTask(t *testing.T) {
	e := newEnv()
	ctx, cancel := context.WithCancel(context.Background())
	e.sup.Add(Task{Name: "a", Run: func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		return ctx.Err() // An error caused by shutdown isn't a failure.
	}})
	e.sup.Run(ctx)
	if st := e.sup.Status()["a"]; st.State != Stopped || st.Restarts != 0 || st.LastError != "" {
		t.Fatalf("%+v", st)
	}
}

func TestShutdownDuringBackoffStopsTheTask(t *testing.T) {
	e := newEnv()
	ctx, cancel := context.WithCancel(context.Background())
	e.sup.opts.Sleep = func(context.Context, time.Duration) { cancel() }
	runs := 0
	e.sup.Add(Task{Name: "a", Run: func(context.Context) error { runs++; return errors.New("x") }})
	e.sup.Run(ctx)
	if st := e.sup.Status()["a"]; runs != 1 || st.State != Stopped {
		t.Fatalf("runs %d, %+v", runs, st)
	}
}

func TestStatusIsASnapshot(t *testing.T) {
	e := newEnv()
	e.sup.Add(Task{Name: "a"})
	snap := e.sup.Status()
	snap["a"] = Status{State: Degraded}
	delete(snap, "a")
	if e.sup.Status()["a"].State != Pending {
		t.Fatal("changing a snapshot changed the supervisor")
	}
}

func TestBackoffStaysBounded(t *testing.T) {
	if got := newEnv().sup.backoff(1000); got != 4*time.Second {
		t.Fatalf("backoff = %v", got)
	}
}

func TestDefaultOptionsRestartARealTask(t *testing.T) {
	o := DefaultOptions(clock.Real{})
	if o.BaseBackoff <= 0 || o.MaxBackoff < o.BaseBackoff || o.MaxFailures < 1 || o.HealthyAfter <= 0 {
		t.Fatalf("%+v", o)
	}
	o.BaseBackoff = time.Millisecond
	s := New(o)
	runs := 0
	s.Add(Task{Name: "a", Run: func(context.Context) error {
		runs++
		if runs < 3 {
			return errors.New("x")
		}
		return nil
	}})
	s.Run(context.Background())
	if runs != 3 {
		t.Fatalf("runs = %d", runs)
	}
}

func TestSleepWaitsOrStopsEarly(t *testing.T) {
	before := time.Now()
	sleep(context.Background(), 5*time.Millisecond)
	if time.Since(before) < 5*time.Millisecond {
		t.Fatal("returned too early")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before = time.Now()
	sleep(ctx, time.Hour)
	if time.Since(before) > time.Minute {
		t.Fatal("ignored cancellation")
	}
}
