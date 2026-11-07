// Package supervisor keeps background tasks running. It contains their panics, restarts
// them with increasing delays, and reports a task as degraded if it keeps failing, so a
// problem shows up in the health check instead of looping forever unnoticed.
package supervisor

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
)

// State is where a task is in its lifecycle.
type State string

// Task states.
const (
	Pending    State = "pending"
	Running    State = "running"
	Restarting State = "restarting"
	Degraded   State = "degraded" // It kept failing, so it's no longer restarted.
	Finished   State = "finished" // It returned without an error.
	Stopped    State = "stopped"  // It ended because the supervisor shut down.
)

// Task is a long-running function. It should return when its context is cancelled.
type Task struct {
	Name string
	Run  func(context.Context) error
}

// Status is a snapshot of one task.
type Status struct {
	State     State
	Restarts  int
	LastError string
}

// Options tunes restart behavior.
type Options struct {
	Clock        clock.Clock
	BaseBackoff  time.Duration
	MaxBackoff   time.Duration
	MaxFailures  int           // Consecutive failures before a task is degraded.
	HealthyAfter time.Duration // A run this long resets the failure count.
	Sleep        func(context.Context, time.Duration)
}

// DefaultOptions returns the settings used in production.
func DefaultOptions(c clock.Clock) Options {
	return Options{
		Clock:        c,
		BaseBackoff:  100 * time.Millisecond,
		MaxBackoff:   30 * time.Second,
		MaxFailures:  10,
		HealthyAfter: time.Minute,
		Sleep:        sleep,
	}
}

// sleep waits for d, or until ctx is cancelled.
func sleep(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// Supervisor runs a fixed set of tasks.
type Supervisor struct {
	opts   Options
	tasks  []Task
	mu     sync.Mutex
	status map[string]Status
}

// New returns a Supervisor with no tasks.
func New(o Options) *Supervisor { return &Supervisor{opts: o, status: map[string]Status{}} }

// Add registers a task. Call it before Run.
func (s *Supervisor) Add(t Task) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks = append(s.tasks, t)
	s.status[t.Name] = Status{State: Pending}
}

// Run starts every task and blocks until they've all ended.
func (s *Supervisor) Run(ctx context.Context) {
	s.mu.Lock()
	tasks := s.tasks
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, t := range tasks {
		wg.Go(func() { s.supervise(ctx, t) })
	}
	wg.Wait()
}

// Status returns a snapshot of every task.
func (s *Supervisor) Status() map[string]Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]Status, len(s.status))
	for name, st := range s.status {
		out[name] = st
	}
	return out
}

// Degraded returns the names of tasks that kept failing, in name order.
func (s *Supervisor) Degraded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for name, st := range s.status {
		if st.State == Degraded {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func (s *Supervisor) update(name string, change func(*Status)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status[name]
	change(&st)
	s.status[name] = st
}

func setState(state State) func(*Status) {
	return func(st *Status) { st.State = state }
}

func (s *Supervisor) backoff(failures int) time.Duration {
	return min(s.opts.BaseBackoff<<min(failures-1, 30), s.opts.MaxBackoff)
}

func (s *Supervisor) supervise(ctx context.Context, t Task) {
	failures := 0
	for {
		s.update(t.Name, setState(Running))
		started := s.opts.Clock.Now()
		err := call(ctx, t)
		if ctx.Err() != nil {
			s.update(t.Name, setState(Stopped))
			return
		}
		if err == nil {
			s.update(t.Name, setState(Finished))
			return
		}
		if s.opts.Clock.Now().Sub(started) >= s.opts.HealthyAfter {
			failures = 0
		}
		failures++
		message := err.Error()
		if failures >= s.opts.MaxFailures {
			s.update(t.Name, func(st *Status) { st.State, st.LastError = Degraded, message })
			return
		}
		s.update(t.Name, func(st *Status) { st.State, st.LastError = Restarting, message; st.Restarts++ })
		s.opts.Sleep(ctx, s.backoff(failures))
		if ctx.Err() != nil {
			s.update(t.Name, setState(Stopped))
			return
		}
	}
}

// call runs a task and turns a panic into an error.
func call(ctx context.Context, t Task) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("panic: %v", v)
		}
	}()
	return t.Run(ctx)
}
