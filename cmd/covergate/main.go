// Command covergate exits non-zero unless a coverage profile is at 100%.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jyotipmishra/nexusstack/internal/tools/covergate"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run takes: <profile> <exceptions.json> [comma-separated excluded prefixes].
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || len(args) > 3 {
		fmt.Fprintln(stderr, "usage: covergate <profile> <exceptions.json> [excluded,prefixes]")
		return 2
	}
	var exclude []string
	if len(args) == 3 {
		exclude = strings.Split(args[2], ",")
	}
	rep, err := check(args[0], args[1], exclude)
	if err != nil {
		fmt.Fprintln(stderr, "covergate:", err)
		return 1
	}
	fmt.Fprintf(stdout, "coverage: %.2f%% of %d statements, %d excused by exceptions\n", rep.Percent(), rep.Total, rep.Excused)
	for _, b := range rep.Uncovered {
		fmt.Fprintf(stdout, "  not covered: %s:%d (%d statements)\n", b.File, b.Line, b.Stmts)
	}
	if len(rep.Uncovered) > 0 {
		fmt.Fprintln(stderr, "covergate: code must reach 100% coverage")
		return 1
	}
	return 0
}

func check(profilePath, exceptionsPath string, exclude []string) (covergate.Report, error) {
	var rep covergate.Report
	exFile, err := os.Open(exceptionsPath)
	if err != nil {
		return rep, err
	}
	defer exFile.Close()
	exceptions, err := covergate.ParseExceptions(exFile)
	if err != nil {
		return rep, err
	}
	profile, err := os.Open(profilePath)
	if err != nil {
		return rep, err
	}
	defer profile.Close()
	return covergate.Check(profile, exclude, exceptions)
}
