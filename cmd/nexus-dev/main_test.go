package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixture builds a small project with one operation, which isn't implemented.
func fixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for path, content := range map[string]string{
		"go.mod":                                 "module example.test/m\n",
		"Makefile":                               "\n",
		"kernel/plain.go":                        "package kernel\n",
		"test/e2e/e_test.go":                     "package e2e\n",
		"docs/.keep":                             "",
		"providers/aws/generated/svc/ops_gen.go": "package svc\n\ntype Handler interface {\n\tDo(context.Context, *In) (*Out, error)\n}\n",
		"providers/aws/services/svc/svc.go":      "package svc\n",
		"providers/aws/services/svc/conformance.json": `{"operations":{}}`,
	} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func invoke(root string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, root, &out, &errb)
	return code, out.String(), errb.String()
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"bogus"}, {"new"}, {"new", "thing", "a", "b"}, {"check", "extra"}, {"coverage", "extra"}} {
		if code, _, errs := invoke(".", args...); code != 2 || !strings.Contains(errs, "usage") {
			t.Errorf("%v: %d %q", args, code, errs)
		}
	}
}

func TestWorkflow(t *testing.T) {
	root := fixture(t)

	code, _, errs := invoke(root, "check")
	if code != 1 || !strings.Contains(errs, "COVERAGE.md is out of date") || !strings.Contains(errs, "1 feature gate problems") {
		t.Fatalf("before coverage: %d %q", code, errs)
	}
	if code, _, errs := invoke(root, "coverage"); code != 0 {
		t.Fatalf("coverage: %d %q", code, errs)
	}
	code, out, errs := invoke(root, "check")
	if code != 0 || !strings.Contains(out, "feature gates passed") {
		t.Fatalf("after coverage: %d %q %q", code, out, errs)
	}
	code, out, errs = invoke(root, "new", "operation", "svc", "Do")
	if code != 0 || !strings.Contains(out, "created") || !strings.Contains(out, "conformance.json") {
		t.Fatalf("new: %d %q %q", code, out, errs)
	}
	if code, _, errs := invoke(root, "new", "operation", "svc", "Do"); code != 1 || !strings.Contains(errs, "already has a handler") {
		t.Fatalf("second new: %d %q", code, errs)
	}
}

func TestCommandsReportFailures(t *testing.T) {
	empty := t.TempDir()
	for _, args := range [][]string{{"check"}, {"coverage"}, {"new", "operation", "svc", "Do"}} {
		if code, _, errs := invoke(empty, args...); code != 1 || !strings.Contains(errs, "nexus-dev:") {
			t.Errorf("%v: %d %q", args, code, errs)
		}
	}
}
