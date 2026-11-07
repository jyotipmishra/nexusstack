// Package perf guards against large performance regressions. Coverage can't catch these: an
// early version of the event bus passed every other test while delivering far too slowly.
//
// CI machines vary, so the limits are floors set well below measured results. They catch a
// serious regression, not a small drift. Run with: make perf
package perf

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"github.com/jyotipmishra/nexusstack/internal/nexustest"
	"github.com/jyotipmishra/nexusstack/kernel/blob"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/store"
)

// Floors, well below the results on a development machine and on CI.
const (
	minBacklogEventsPerSecond = 2000
	maxKeepUpBacklog          = 200
	minSQSSendsPerSecond      = 200
	minBlobMBPerSecond        = 5 // Each write is flushed to disk, which is slow on macOS.
	maxStartup                = 2 * time.Second
)

func enabled(t *testing.T) {
	t.Helper()
	if os.Getenv("NEXUS_PERF") == "" {
		t.Skip("set NEXUS_PERF=1, or run make perf")
	}
}

func openBus(t *testing.T) (*sql.DB, *events.Bus) {
	t.Helper()
	m := store.New(t.TempDir(), store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	db, err := m.Open("perf")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background(), db, []string{events.Migration}); err != nil {
		t.Fatal(err)
	}
	bus := events.NewBus(events.DefaultOptions(clock.Real{}))
	bus.Register(db)
	return db, bus
}

// TestEventBacklogClearsQuickly catches the original regression, where the dispatcher sat
// out a poll interval after every batch.
func TestEventBacklogClearsQuickly(t *testing.T) {
	enabled(t)
	ctx := context.Background()
	db, bus := openBus(t)
	var delivered atomic.Int64
	bus.Subscribe("sub", events.AllTypes, func(context.Context, events.Event) error { delivered.Add(1); return nil })
	const total = 20000
	err := store.InTx(ctx, db, func(tx *sql.Tx) error {
		for range total {
			if err := events.Append(ctx, tx, events.New("s", "t", "", nil, time.Now())); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	began := time.Now()
	go func() { done <- bus.Run(runCtx) }()
	limit := time.Duration(total/minBacklogEventsPerSecond+1) * time.Second
	for delivered.Load() < total && time.Since(began) < limit {
		time.Sleep(5 * time.Millisecond)
	}
	took := time.Since(began)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	rate := float64(delivered.Load()) / took.Seconds()
	t.Logf("PERF event backlog: %d delivered in %v, %.0f per second (floor %d)", delivered.Load(), took.Round(time.Millisecond), rate, minBacklogEventsPerSecond)
	if rate < minBacklogEventsPerSecond {
		t.Errorf("delivered %.0f events per second, below the floor of %d", rate, minBacklogEventsPerSecond)
	}
}

// TestDeliveryKeepsUpWithSteadyPublishing catches the dispatcher losing the write lock to
// publishers, as it did when it made one database write per event.
func TestDeliveryKeepsUpWithSteadyPublishing(t *testing.T) {
	enabled(t)
	ctx := context.Background()
	db, bus := openBus(t)
	bus.Subscribe("sub", events.AllTypes, func(context.Context, events.Event) error { return nil })
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- bus.Run(runCtx) }()
	published := 0
	end := time.Now().Add(2 * time.Second)
	for time.Now().Before(end) {
		err := store.InTx(ctx, db, func(tx *sql.Tx) error {
			return events.Append(ctx, tx, events.New("s", "t", "", nil, time.Now()))
		})
		if err != nil {
			t.Fatal(err)
		}
		published++
		bus.Notify()
		time.Sleep(time.Millisecond)
	}
	backlog, _, err := bus.Stats(ctx, db)
	cancel()
	if doneErr := <-done; doneErr != nil {
		t.Fatal(doneErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("PERF steady publishing: %d published, backlog %d at the end (limit %d)", published, backlog, maxKeepUpBacklog)
	if backlog > maxKeepUpBacklog {
		t.Errorf("backlog of %d events, above the limit of %d", backlog, maxKeepUpBacklog)
	}
}

// TestSQSThroughTheRealStack measures a real SDK client through HTTP, ingress and SQLite.
func TestSQSThroughTheRealStack(t *testing.T) {
	enabled(t)
	ctx := context.Background()
	nx := nexustest.Start(t)
	c := sqs.New(sqs.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(nx.Endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
	q, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("perf")})
	if err != nil {
		t.Fatal(err)
	}
	var latencies []time.Duration
	began := time.Now()
	for time.Since(began) < 2*time.Second {
		one := time.Now()
		if _, err := c.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: q.QueueUrl, MessageBody: aws.String("payload")}); err != nil {
			t.Fatal(err)
		}
		latencies = append(latencies, time.Since(one))
	}
	rate := float64(len(latencies)) / time.Since(began).Seconds()
	slices.Sort(latencies)
	p50, p99 := latencies[len(latencies)/2], latencies[len(latencies)*99/100]
	t.Logf("PERF SQS SendMessage via SDK: %.0f per second, p50 %v, p99 %v (floor %d)", rate, p50.Round(time.Microsecond), p99.Round(time.Microsecond), minSQSSendsPerSecond)
	if rate < minSQSSendsPerSecond {
		t.Errorf("%.0f sends per second, below the floor of %d", rate, minSQSSendsPerSecond)
	}
}

func TestBlobWriteThroughput(t *testing.T) {
	enabled(t)
	s := blob.New(t.TempDir(), clock.Real{})
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte("x"), 1<<20)
	written := 0
	began := time.Now()
	for i := 0; time.Since(began) < 2*time.Second; i++ {
		copy(content, fmt.Sprintf("%d;", i)) // Unique, so each write is real.
		if _, err := s.Put(bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}
		written++
	}
	rate := float64(written) / time.Since(began).Seconds()
	t.Logf("PERF blob writes, 1 MB each, with fsync: %.0f MB per second (floor %d)", rate, minBlobMBPerSecond)
	if rate < minBlobMBPerSecond {
		t.Errorf("%.0f MB per second, below the floor of %d", rate, minBlobMBPerSecond)
	}
}

func TestStartupIsFast(t *testing.T) {
	enabled(t)
	var slowest time.Duration
	for range 5 {
		t.Run("start", func(t *testing.T) {
			began := time.Now()
			nexustest.Start(t)
			slowest = max(slowest, time.Since(began))
		})
	}
	t.Logf("PERF startup: slowest of 5 runs %v (limit %v)", slowest.Round(time.Millisecond), maxStartup)
	if slowest > maxStartup {
		t.Errorf("startup took %v, above the limit of %v", slowest, maxStartup)
	}
}
