// Command nexus-dev helps build NexusStack: it scaffolds new operations and runs the feature
// gates that CI enforces.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/jyotipmishra/nexusstack/internal/tools/devtool"
)

const usage = `usage:
  nexus-dev new operation <service> <Operation>   Create a handler and test
  nexus-dev check                                 Run the feature gates
  nexus-dev coverage                              Regenerate docs/COVERAGE.md
`

func main() {
	os.Exit(run(os.Args[1:], ".", os.Stdout, os.Stderr))
}

func run(args []string, root string, stdout, stderr io.Writer) int {
	repo := devtool.Repo{Root: root}
	var err error
	switch {
	case len(args) == 4 && args[0] == "new" && args[1] == "operation":
		var files []string
		files, err = repo.NewOperation(args[2], args[3])
		for _, f := range files {
			fmt.Fprintln(stdout, "created", f)
		}
		if err == nil {
			fmt.Fprintf(stdout, "\nThe operation still answers \"not implemented\". When you've written its behavior:\n  1. Add it to conformance.json, with its level, gaps and the tests that prove it.\n  2. Run nexus-dev coverage.\n  3. Run make.\n")
		}
	case len(args) == 1 && args[0] == "check":
		var problems []string
		problems, err = repo.Check()
		if err == nil && len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintln(stderr, "  "+p)
			}
			fmt.Fprintf(stderr, "nexus-dev: %d feature gate problems\n", len(problems))
			return 1
		}
		if err == nil {
			fmt.Fprintln(stdout, "feature gates passed")
		}
	case len(args) == 1 && args[0] == "coverage":
		err = repo.WriteCoverage()
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "nexus-dev:", err)
		return 1
	}
	return 0
}
