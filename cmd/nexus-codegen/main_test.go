package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const minimalModel = `{"shapes":{"a.b#S":{"type":"service","operations":[],"traits":{"aws.protocols#awsJson1_0":{},"aws.auth#sigv4":{"name":"s"}}}}}`

func TestRun(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "m.json")
	if err := os.WriteFile(model, []byte(minimalModel), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	blockedFile := filepath.Join(dir, "file")
	if err := os.WriteFile(blockedFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(dir, "ro")
	if err := os.MkdirAll(filepath.Join(readOnly, "types_gen.go"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"usage", []string{"x"}, 2},
		{"success", []string{model, "svc", filepath.Join(dir, "out")}, 0},
		{"missing model", []string{filepath.Join(dir, "none"), "svc", dir}, 1},
		{"bad model", []string{bad, "svc", dir}, 1},
		{"unusable directory", []string{model, "svc", filepath.Join(blockedFile, "sub")}, 1},
		{"unwritable file", []string{model, "svc", readOnly}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var errb bytes.Buffer
			if code := run(tc.args, &errb); code != tc.code {
				t.Fatalf("code %d: %s", code, errb.String())
			}
			if tc.code != 0 && !strings.Contains(errb.String(), "nexus-codegen") {
				t.Fatalf("no message: %q", errb.String())
			}
		})
	}
}
