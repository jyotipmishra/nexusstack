// Package covergate fails the build unless every counted statement ran.
package covergate

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// Exception excuses a block that truly can't run. Each one needs a reason and an approver.
type Exception struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Reason   string `json:"reason"`
	Approver string `json:"approver"`
}

// Block is a contiguous run of statements in a coverage profile.
type Block struct {
	File  string
	Line  int
	Stmts int
	Count int
}

// Report is the result of checking a profile.
type Report struct {
	Total, Covered, Excused int
	Uncovered               []Block
}

// Percent returns the share of counted statements that ran.
func (r Report) Percent() float64 {
	if r.Total == 0 {
		return 100
	}
	return float64(r.Covered) / float64(r.Total) * 100
}

// ParseExceptions reads an exceptions file and rejects entries with no accountability.
func ParseExceptions(r io.Reader) ([]Exception, error) {
	var list []Exception
	if err := json.NewDecoder(r).Decode(&list); err != nil {
		return nil, fmt.Errorf("read exceptions: %w", err)
	}
	for _, e := range list {
		if e.File == "" || e.Line == 0 || e.Reason == "" || e.Approver == "" {
			return nil, fmt.Errorf("exception %+v needs a file, line, reason and approver", e)
		}
	}
	return list, nil
}

func parseLine(line string) (Block, string, error) {
	var b Block
	loc, rest, ok := strings.Cut(line, " ")
	file, span, ok2 := strings.Cut(loc, ":")
	fields := strings.Fields(rest)
	startLine, _, ok3 := strings.Cut(span, ".")
	if !ok || !ok2 || !ok3 || len(fields) != 2 {
		return b, "", fmt.Errorf("malformed profile line %q", line)
	}
	start, err1 := strconv.Atoi(startLine)
	stmts, err2 := strconv.Atoi(fields[0])
	count, err3 := strconv.Atoi(fields[1])
	if err := errors.Join(err1, err2, err3); err != nil {
		return b, "", fmt.Errorf("malformed profile line %q: %w", line, err)
	}
	return Block{File: file, Line: start, Stmts: stmts, Count: count}, loc, nil
}

func excluded(file string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(file, p) {
			return true
		}
	}
	return false
}

// Check reads a text coverage profile. Files under an excluded prefix aren't counted.
// An exception that no longer matches uncovered code is an error, so the list can't go stale.
func Check(profile io.Reader, exclude []string, exceptions []Exception) (Report, error) {
	var rep Report
	merged := map[string]*Block{}
	sc := bufio.NewScanner(profile)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "mode:") || line == "" {
			continue
		}
		b, loc, err := parseLine(line)
		if err != nil {
			return rep, err
		}
		// A block with no statements, such as an empty select case, has nothing to test. Counting
		// it would make the gate depend on which branch a timing-sensitive test happened to take.
		if excluded(b.File, exclude) || b.Stmts == 0 {
			continue
		}
		if existing, ok := merged[loc]; ok {
			existing.Count += b.Count
			continue
		}
		merged[loc] = &b
	}

	excuses := map[string]bool{}
	for _, e := range exceptions {
		excuses[e.File+":"+strconv.Itoa(e.Line)] = false
	}
	for _, b := range merged {
		rep.Total += b.Stmts
		key := b.File + ":" + strconv.Itoa(b.Line)
		switch _, excused := excuses[key]; {
		case b.Count > 0:
			rep.Covered += b.Stmts
		case excused:
			excuses[key] = true
			rep.Excused += b.Stmts
			rep.Covered += b.Stmts
		default:
			rep.Uncovered = append(rep.Uncovered, *b)
		}
	}
	sort.Slice(rep.Uncovered, func(i, j int) bool {
		a, b := rep.Uncovered[i], rep.Uncovered[j]
		if a.File != b.File {
			return a.File < b.File
		}
		return a.Line < b.Line
	})
	for key, used := range excuses {
		if !used {
			return rep, fmt.Errorf("exception %s no longer matches uncovered code: remove it", key)
		}
	}
	return rep, sc.Err()
}
