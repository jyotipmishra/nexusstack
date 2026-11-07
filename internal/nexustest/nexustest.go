// Package nexustest starts isolated NexusStack instances for tests. Each one gets
// temporary state and random ports, so tests can run in parallel in any order.
package nexustest

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/internal/server"
	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws"
)

// Instance is a running NexusStack for one test.
type Instance struct {
	Endpoint string // Cloud APIs, such as http://127.0.0.1:53124.
	AdminURL string
	Clock    *clock.Fake
}

// Start runs an instance until the test ends, with a fake clock the test controls.
func Start(t testing.TB) *Instance {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	fake := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	type addrs struct{ data, admin string }
	ready := make(chan addrs, 1)
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx, server.Config{
			DataDir:    t.TempDir(),
			Durability: store.Normal,
			DataAddr:   "127.0.0.1:0",
			AdminAddr:  "127.0.0.1:0",
			Providers:  []kernel.Provider{aws.New(aws.Options{Clock: fake})},
			Clock:      fake,
			Listen:     net.Listen,
			Ready:      func(data, admin string) { ready <- addrs{data, admin} },
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("instance stopped with an error: %v", err)
		}
	})
	select {
	case a := <-ready:
		return &Instance{Endpoint: "http://" + a.data, AdminURL: "http://" + a.admin, Clock: fake}
	case err := <-done:
		done <- err
		t.Fatalf("instance failed to start: %v", err)
		return nil
	}
}
