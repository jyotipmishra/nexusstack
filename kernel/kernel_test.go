package kernel

import (
	"context"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopeGet(t *testing.T) {
	s := Scope{Provider: "aws", Path: []ScopeSegment{{"account", "1"}, {"region", "us-east-1"}}}
	if got := s.Get("region"); got != "us-east-1" {
		t.Fatalf("region = %q", got)
	}
	if got := s.Get("project"); got != "" {
		t.Fatalf("absent segment = %q", got)
	}
}

func TestPrincipalRoundTrip(t *testing.T) {
	if got := PrincipalFrom(context.Background()); got.ID != "" {
		t.Fatalf("empty context returned %+v", got)
	}
	ctx := WithPrincipal(context.Background(), Principal{ID: "me"})
	if got := PrincipalFrom(ctx); got.ID != "me" {
		t.Fatalf("principal = %+v", got)
	}
}

// TestKernelImportsNoProviders keeps the shared kernel free of cloud-specific code.
func TestKernelImportsNoProviders(t *testing.T) {
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			if strings.Contains(imp.Path.Value, "/providers") {
				t.Errorf("%s imports %s", path, imp.Path.Value)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
