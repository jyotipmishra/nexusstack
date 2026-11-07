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
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/internal/server"
	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/secret"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/kernel/tlsca"
	"github.com/jyotipmishra/nexusstack/providers/aws"
)

// Version is set at build time with -ldflags.
var Version = "dev"

const usage = `NexusStack runs cloud APIs on your machine.

Usage:
  nexus up            Start NexusStack
  nexus healthcheck   Exit 0 if a running instance is ready
  nexus status        Show services and any failing background tasks
  nexus ca            Print the local CA certificate, to trust it in a client
  nexus version       Print the version

Settings (environment variables):
  NEXUS_PROFILE       dev (default), ci (temporary state) or durable (safest writes)
  NEXUS_BIND_MODE     loopback (default) or container
  NEXUS_DATA_DIR      Where state is stored
  NEXUS_DATA_PORT     Port for cloud APIs (default 4750)
  NEXUS_ADMIN_PORT    Port for the admin API (default 4751)
  NEXUS_TLS           on or off (default): serve cloud APIs over HTTPS
  NEXUS_AWS_CREDENTIALS
                      key:secret pairs, separated by commas. If set, requests need
                      a valid AWS signature from one of them. If not, any
                      credentials are accepted.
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
	case "status":
		err = status(ctx, env, stdout)
	case "ca":
		err = printCA(env, stdout)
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

func tlsEnabled(env Env) (bool, error) {
	switch value := env("NEXUS_TLS"); value {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, fmt.Errorf("NEXUS_TLS must be on or off, not %q", value)
	}
}

// parseCredentials reads key:secret pairs. Its errors never include the value, which holds secrets.
func parseCredentials(value string) (map[string]string, error) {
	if value == "" {
		return nil, nil
	}
	credentials := map[string]string{}
	for _, pair := range strings.Split(value, ",") {
		key, secretKey, ok := strings.Cut(pair, ":")
		if !ok || key == "" || secretKey == "" {
			return nil, errors.New("NEXUS_AWS_CREDENTIALS must hold key:secret pairs, separated by commas")
		}
		credentials[key] = secretKey
	}
	return credentials, nil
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
	cfg.TLS, err = tlsEnabled(env)
	if err != nil {
		return cfg, cleanup, err
	}
	credentials, err := parseCredentials(env("NEXUS_AWS_CREDENTIALS"))
	if err != nil {
		return cfg, cleanup, err
	}
	cfg.Providers = []kernel.Provider{aws.New(aws.Options{Credentials: credentials, Clock: cfg.Clock})}
	cfg.Ready = func(data, admin string) {
		fmt.Fprintf(stdout, "NexusStack is running\n  Cloud APIs: %s\n", data)
		if cfg.TLS {
			fmt.Fprintln(stdout, "  TLS:        on. Run: nexus ca")
		}
		if len(credentials) > 0 {
			fmt.Fprintln(stdout, "  Signatures: checked")
		}
		fmt.Fprintf(stdout, "  Admin API:  %s\n", admin)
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
	return errors.Join(server.Run(ctx, cfg), cleanup())
}

// adminGet calls the admin API of a running instance on this machine.
func adminGet(ctx context.Context, env Env, path, token string) (*http.Response, context.CancelFunc, error) {
	adminPort, err := port(env, "NEXUS_ADMIN_PORT", 4751)
	if err != nil {
		return nil, func() {}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+adminPort+path, nil) // The URL is always valid.
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	return resp, cancel, err
}

func healthcheck(ctx context.Context, env Env) error {
	resp, cancel, err := adminGet(ctx, env, "/ready", "")
	defer cancel()
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("NexusStack isn't ready: status %d", resp.StatusCode)
	}
	return nil
}

// status reads the token from the data directory, so only a user who can read that
// directory can use the command.
func status(ctx context.Context, env Env, stdout io.Writer) error {
	dir, err := dataDir(env)
	if err != nil {
		return err
	}
	token, err := secret.Read(server.TokenPath(dir))
	if err != nil {
		return fmt.Errorf("read the admin token: %w. Is NexusStack using this data directory?", err)
	}
	resp, cancel, err := adminGet(ctx, env, "/api/v1/status", strings.TrimSpace(string(token)))
	defer cancel()
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("NexusStack refused the request: status %d", resp.StatusCode)
	}
	_, err = io.Copy(stdout, resp.Body)
	return err
}

func printCA(env Env, stdout io.Writer) error {
	dir, err := dataDir(env)
	if err != nil {
		return err
	}
	cert, err := os.ReadFile(tlsca.CertPath(server.TLSDir(dir)))
	if err != nil {
		return fmt.Errorf("read the CA certificate: %w. It's created when NexusStack starts with NEXUS_TLS=on", err)
	}
	_, err = stdout.Write(cert)
	return err
}
