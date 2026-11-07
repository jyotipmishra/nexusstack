// Package cli implements the nexus command line.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/jyotipmishra/nexusstack/internal/server"
	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws"
)

// Version is set at build time with -ldflags.
var Version = "dev"

const usage = `NexusStack runs cloud APIs on your machine.

Usage:
  nexus up            Start NexusStack
  nexus healthcheck   Exit 0 if a running instance is ready
  nexus version       Print the version

Settings (environment variables):
  NEXUS_PROFILE       dev (default), ci (temporary state) or durable (safest writes)
  NEXUS_BIND_MODE     loopback (default) or container
  NEXUS_DATA_DIR      Where state is stored
  NEXUS_DATA_PORT     Port for cloud APIs (default 4750)
  NEXUS_ADMIN_PORT    Port for the admin API (default 4751)
`

// Env reads an environment variable.
type Env func(string) string

// Run executes a command and returns its exit code.
func Run(ctx context.Context, args []string, env Env, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "up":
		err = up(ctx, env, stdout)
	case "healthcheck":
		err = healthcheck(ctx, env)
	case "version":
		fmt.Fprintln(stdout, "nexus", Version)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
	default:
		fmt.Fprintf(stderr, "nexus: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "nexus:", err)
		return 1
	}
	return 0
}

func port(env Env, name string, fallback int) (string, error) {
	value := env(name)
	if value == "" {
		return strconv.Itoa(fallback), nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 || n > 65535 {
		return "", fmt.Errorf("%s must be a port number, not %q", name, value)
	}
	return value, nil
}

// bindHost returns the listen address. It stays on loopback unless told it's in a
// container, where Compose limits the published port to loopback on the host.
func bindHost(env Env) (string, error) {
	switch mode := env("NEXUS_BIND_MODE"); mode {
	case "", "loopback":
		return "127.0.0.1", nil
	case "container":
		return "0.0.0.0", nil
	default:
		return "", fmt.Errorf("NEXUS_BIND_MODE must be loopback or container, not %q", mode)
	}
}

func dataDir(env Env) (string, error) {
	if dir := env("NEXUS_DATA_DIR"); dir != "" {
		return dir, nil
	}
	if env("NEXUS_BIND_MODE") == "container" {
		return "/var/lib/nexus", nil
	}
	home := env("HOME")
	if home == "" {
		return "", errors.New("set NEXUS_DATA_DIR or HOME so NexusStack knows where to store data")
	}
	return filepath.Join(home, ".nexusstack", "data"), nil
}

// config builds the server settings. The cleanup function removes temporary state.
func config(env Env, stdout io.Writer) (server.Config, func() error, error) {
	cfg := server.Config{Clock: clock.Real{}, Listen: net.Listen, Durability: store.Normal}
	cleanup := func() error { return nil }
	host, err := bindHost(env)
	if err != nil {
		return cfg, cleanup, err
	}
	dataPort, err := port(env, "NEXUS_DATA_PORT", 4750)
	if err != nil {
		return cfg, cleanup, err
	}
	adminPort, err := port(env, "NEXUS_ADMIN_PORT", 4751)
	if err != nil {
		return cfg, cleanup, err
	}
	cfg.DataAddr, cfg.AdminAddr = net.JoinHostPort(host, dataPort), net.JoinHostPort(host, adminPort)
	cfg.Ready = func(data, admin string) {
		fmt.Fprintf(stdout, "NexusStack is running\n  Cloud APIs: %s\n  Admin API:  %s\n", data, admin)
	}

	switch profile := env("NEXUS_PROFILE"); profile {
	case "", "dev":
	case "durable":
		cfg.Durability = store.Full
	case "ci":
		dir, err := os.MkdirTemp("", "nexus-ci-")
		if err != nil {
			return cfg, cleanup, fmt.Errorf("create temporary state: %w", err)
		}
		cfg.DataDir = dir
		return cfg, func() error { return os.RemoveAll(dir) }, nil
	default:
		return cfg, cleanup, fmt.Errorf("NEXUS_PROFILE must be dev, ci or durable, not %q", profile)
	}
	cfg.DataDir, err = dataDir(env)
	return cfg, cleanup, err
}

func up(ctx context.Context, env Env, stdout io.Writer) error {
	cfg, cleanup, err := config(env, stdout)
	if err != nil {
		return err
	}
	cfg.Providers = []kernel.Provider{aws.New()}
	return errors.Join(server.Run(ctx, cfg), cleanup())
}

func healthcheck(ctx context.Context, env Env) error {
	adminPort, err := port(env, "NEXUS_ADMIN_PORT", 4751)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+adminPort+"/ready", nil) // The URL is always valid.
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("NexusStack isn't ready: status %d", resp.StatusCode)
	}
	return nil
}
