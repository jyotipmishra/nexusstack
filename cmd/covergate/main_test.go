package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRun(t *testing.T) {
	none := write(t, "e.json", "[]")
	full := write(t, "full", "mode: atomic\nm/a.go:1.1,2.2 1 1\n")
	gap := write(t, "gap", "mode: atomic\nm/a.go:1.1,2.2 1 0\n")
	for _, tc := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"usage", nil, 2, "usage"},
		{"complete", []string{full, none}, 0, "100.00%"},
		{"gap fails", []string{gap, none}, 1, "not covered: m/a.go:1"},
		{"excluded", []string{gap, none, "m/"}, 0, "100.00%"},
		{"no exceptions file", []string{full, "/does/not/exist"}, 1, "covergate:"},
		{"bad exceptions", []string{full, write(t, "bad.json", "{")}, 1, "covergate:"},
		{"no profile", []string{"/does/not/exist", none}, 1, "covergate:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			code := run(tc.args, &out, &errb)
			if code != tc.code || !strings.Contains(out.String()+errb.String(), tc.want) {
				t.Fatalf("code %d, out %q, err %q", code, out.String(), errb.String())
			}
		})
	}
}
