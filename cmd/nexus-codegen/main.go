// Command nexus-codegen generates a service package from a Smithy JSON model.
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/jyotipmishra/nexusstack/providers/aws/codegen"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	if len(args) != 3 {
		fmt.Fprintln(stderr, "usage: nexus-codegen <model.json> <package> <output-dir>")
		return 2
	}
	if err := generate(args[0], args[1], args[2]); err != nil {
		fmt.Fprintln(stderr, "nexus-codegen:", err)
		return 1
	}
	return 0
}

func generate(modelPath, pkg, dir string) error {
	model, err := os.ReadFile(modelPath)
	if err != nil {
		return err
	}
	files, err := codegen.Generate(model, pkg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), src, 0o644); err != nil {
			return err
		}
	}
	return nil
}
