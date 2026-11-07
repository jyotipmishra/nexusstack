// Package server wires the kernel, providers and listeners together.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/jyotipmishra/nexusstack/admin"
	"github.com/jyotipmishra/nexusstack/ingress"
	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/blob"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/kernel/supervisor"
	"github.com/jyotipmishra/nexusstack/kernel/tlsca"
)

const (
	maxBodyBytes    = 64 << 20
	shutdownTimeout = 10 * time.Second
	readHeaderLimit = 10 * time.Second
)

// Config describes one NexusStack instance.
type Config struct {
	DataDir    string
	Durability store.Durability
	DataAddr   string
	AdminAddr  string
	Providers  []kernel.Provider
	Clock      clock.Clock
	// Listen opens a listener. It's replaceable so tests can simulate network failures.
	Listen func(network, addr string) (net.Listener, error)
	// TLS serves cloud APIs over HTTPS, using a local CA kept in the data directory.
	TLS bool
	// Ready is called with the bound addresses once the instance accepts requests.
	Ready func(dataAddr, adminAddr string)
}

// TokenPath returns where the admin token is kept.
func TokenPath(dataDir string) string { return filepath.Join(dataDir, "admin-token") }

// TLSDir returns where the local CA is kept.
func TLSDir(dataDir string) string { return filepath.Join(dataDir, "tls") }

// Run starts the instance and blocks until ctx is cancelled or a listener fails.
func Run(ctx context.Context, cfg Config) (err error) {
	stores := store.New(cfg.DataDir, cfg.Durability)
	defer func() { err = errors.Join(err, stores.Close()) }()

	var services []kernel.Service
	for _, p := range cfg.Providers {
		services = append(services, p.Services()...)
	}
	blobs := blob.New(filepath.Join(cfg.DataDir, "blobs"), cfg.Clock)
	if err := blobs.Init(); err != nil {
		return fmt.Errorf("prepare the blob store: %w", err)
	}
	token, err := admin.LoadOrCreateToken(TokenPath(cfg.DataDir))
	if err != nil {
		return fmt.Errorf("prepare the admin token: %w", err)
	}
	var tlsConfig *tls.Config
	if cfg.TLS {
		ca, err := tlsca.Load(TLSDir(cfg.DataDir), cfg.Clock)
		if err != nil {
			return fmt.Errorf("prepare the local CA: %w", err)
		}
		tlsConfig = ca.ServerConfig()
	}
	bus := events.NewBus(events.DefaultOptions(cfg.Clock))
	sched := scheduler.New(scheduler.DefaultOptions(cfg.Clock))
	draining := make(chan struct{})
	k := kernel.Kernel{Store: stores, Clock: cfg.Clock, Events: bus, Scheduler: sched, Blobs: blobs, Draining: draining}
	for i, s := range services {
		if startErr := s.Start(ctx, k); startErr != nil {
			return errors.Join(fmt.Errorf("start %s: %w", s.Descriptor().Name, startErr), stopAll(services[:i]))
		}
	}
	defer func() { err = errors.Join(err, stopAll(services)) }()

	dataLn, err := cfg.Listen("tcp", cfg.DataAddr)
	if err != nil {
		return fmt.Errorf("listen for AWS APIs: %w", err)
	}
	adminLn, err := cfg.Listen("tcp", cfg.AdminAddr)
	if err != nil {
		return errors.Join(fmt.Errorf("listen for the admin API: %w", err), dataLn.Close())
	}

	dataSrv := &http.Server{Handler: ingress.New(cfg.Providers, maxBodyBytes), ReadHeaderTimeout: readHeaderLimit, TLSConfig: tlsConfig}
	sup := supervisor.New(supervisor.DefaultOptions(cfg.Clock))
	sup.Add(supervisor.Task{Name: "event-dispatcher", Run: bus.Run})
	sup.Add(supervisor.Task{Name: "scheduler", Run: sched.Run})
	adminSrv := &http.Server{Handler: admin.New(admin.Options{Services: services, Degraded: sup.Degraded, Token: token}), ReadHeaderTimeout: readHeaderLimit}
	// Background work outlives the HTTP servers, so requests in flight can still publish.
	supCtx, stopSup := context.WithCancel(context.WithoutCancel(ctx))
	supDone := make(chan struct{})
	go func() {
		sup.Run(supCtx)
		close(supDone)
	}()
	failed := make(chan error, 2)
	go func() {
		if tlsConfig != nil {
			failed <- dataSrv.ServeTLS(dataLn, "", "") // The certificate comes from tlsConfig.
			return
		}
		failed <- dataSrv.Serve(dataLn)
	}()
	go func() { failed <- adminSrv.Serve(adminLn) }()
	cfg.Ready(dataLn.Addr().String(), adminLn.Addr().String())

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-failed:
		serveErr = fmt.Errorf("server stopped: %w", serveErr)
	}
	close(draining)
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	err = errors.Join(serveErr, dataSrv.Shutdown(shutdown), adminSrv.Shutdown(shutdown))
	stopSup()
	<-supDone
	return err
}

func stopAll(services []kernel.Service) error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	var errs []error
	for _, s := range services {
		if err := s.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("stop %s: %w", s.Descriptor().Name, err))
		}
	}
	return errors.Join(errs...)
}
