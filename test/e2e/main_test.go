// Package e2e drives NexusStack with the official AWS SDK and the real binaries.
package e2e

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

var (
	binDir   string
	coverDir string
)

// TestMain builds the real binaries once. With NEXUS_E2E_COVERDIR set, they're instrumented
// so that what they execute counts toward the coverage gate.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "nexus-e2e-")
	if err != nil {
		panic(err)
	}
	binDir = dir
	coverDir = os.Getenv("NEXUS_E2E_COVERDIR")
	args := []string{"build", "-o", dir + "/"}
	if coverDir != "" {
		args = append(args, "-cover", "-covermode=atomic", "-coverpkg=github.com/jyotipmishra/nexusstack/...")
	}
	args = append(args, "github.com/jyotipmishra/nexusstack/cmd/...")
	if out, err := exec.Command("go", args...).CombinedOutput(); err != nil {
		panic(fmt.Sprintf("build failed: %v\n%s", err, out))
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// nexusOutput runs a nexus command against a data directory and returns what it printed.
func nexusOutput(t *testing.T, dataDir, adminPort string, args ...string) string {
	t.Helper()
	cmd := exec.Command(filepath.Join(binDir, "nexus"), args...)
	cmd.Env = append(os.Environ(), "NEXUS_DATA_DIR="+dataDir, "NEXUS_ADMIN_PORT="+adminPort, "GOCOVERDIR="+goCoverDir(t))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("nexus %v: %v", args, err)
	}
	return string(out)
}

func stop(t *testing.T, p *process) {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Wait(); err != nil {
		t.Fatalf("graceful stop returned %v", err)
	}
}

// process is a running nexus binary.
type process struct {
	cmd       *exec.Cmd
	data      string
	adminPort string
}

func startBinary(t *testing.T, dataDir string, extraEnv ...string) *process {
	t.Helper()
	cmd := exec.Command(filepath.Join(binDir, "nexus"), "up")
	cmd.Env = append(os.Environ(), "NEXUS_DATA_DIR="+dataDir, "NEXUS_DATA_PORT=0", "NEXUS_ADMIN_PORT=0", "GOCOVERDIR="+goCoverDir(t))
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	p := &process{cmd: cmd}
	sc := bufio.NewScanner(out)
	deadline := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
	defer deadline.Stop()
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "Cloud APIs: "); ok {
			p.data = "http://" + v
		}
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "Admin API:  "); ok {
			_, port, err := net.SplitHostPort(v)
			if err != nil {
				t.Fatal(err)
			}
			p.adminPort = port
			return p
		}
	}
	t.Fatal("nexus exited before it was ready")
	return nil
}

// goCoverDir returns where instrumented binaries write. Go requires a value, so it uses a
// throwaway directory when coverage isn't being collected.
func goCoverDir(t *testing.T) string {
	if coverDir != "" {
		return coverDir
	}
	return t.TempDir()
}
