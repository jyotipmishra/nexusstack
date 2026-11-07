package covergate

import (
	"errors"
	"strings"
	"testing"
	"testing/iotest"
)

const profile = `mode: atomic
m/a.go:10.2,12.3 2 1
m/a.go:20.2,22.3 3 0
m/a.go:20.2,22.3 3 0
m/b.go:5.1,6.2 1 0
m/b.go:5.1,6.2 1 4
m/skip/c.go:1.1,2.2 9 0
`

func TestCheckFindsUncoveredBlocks(t *testing.T) {
	rep, err := Check(strings.NewReader(profile), []string{"m/skip/"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 6 || rep.Covered != 3 || len(rep.Uncovered) != 1 {
		t.Fatalf("%+v", rep)
	}
	if u := rep.Uncovered[0]; u.File != "m/a.go" || u.Line != 20 {
		t.Fatalf("uncovered = %+v", u)
	}
	if got := rep.Percent(); got != 50 {
		t.Fatalf("percent = %v", got)
	}
}

func TestUncoveredBlocksAreSorted(t *testing.T) {
	rep, err := Check(strings.NewReader("m/b.go:1.1,2.2 1 0\nm/a.go:9.1,9.2 1 0\nm/a.go:2.1,2.2 1 0\n\n"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, u := range rep.Uncovered {
		got = append(got, u.File)
	}
	if strings.Join(got, ",") != "m/a.go,m/a.go,m/b.go" || rep.Uncovered[0].Line != 2 {
		t.Fatalf("%+v", rep.Uncovered)
	}
}

func TestBlocksWithNoStatementsAreIgnored(t *testing.T) {
	rep, err := Check(strings.NewReader("m/a.go:1.1,2.2 0 0\nm/a.go:3.1,4.2 1 1\n"), nil, nil)
	if err != nil || len(rep.Uncovered) != 0 || rep.Total != 1 || rep.Covered != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
}

func TestEmptyProfileIsComplete(t *testing.T) {
	if got := (Report{}).Percent(); got != 100 {
		t.Fatalf("percent = %v", got)
	}
}

func TestExceptionsExcuseAndCannotGoStale(t *testing.T) {
	line := "m/a.go:10.2,12.3 2 0\n"
	ex := []Exception{{File: "m/a.go", Line: 10, Reason: "unreachable", Approver: "owner"}}
	rep, err := Check(strings.NewReader(line), nil, ex)
	if err != nil || rep.Excused != 2 || rep.Covered != 2 || len(rep.Uncovered) != 0 {
		t.Fatalf("%+v, %v", rep, err)
	}
	// Once a test covers the block, its exception must be removed.
	_, err = Check(strings.NewReader("m/a.go:10.2,12.3 2 1\n"), nil, ex)
	if err == nil || !strings.Contains(err.Error(), "remove it") {
		t.Fatalf("err = %v", err)
	}
}

func TestMalformedProfiles(t *testing.T) {
	for _, bad := range []string{"nonsense", "m/a.go:1.1,2.2 1", "m/a.go:x.1,2.2 1 0", "m/a.go:1.1,2.2 x 0", "m/a.go:1.1,2.2 1 x", "m/a.go 1 0", "m/a.go:12 1 0"} {
		if _, err := Check(strings.NewReader(bad), nil, nil); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestUnreadableProfile(t *testing.T) {
	boom := errors.New("boom")
	if _, err := Check(iotest.ErrReader(boom), nil, nil); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestParseExceptions(t *testing.T) {
	good := `[{"file":"a.go","line":1,"reason":"r","approver":"o"}]`
	if list, err := ParseExceptions(strings.NewReader(good)); err != nil || len(list) != 1 {
		t.Fatalf("%v, %v", list, err)
	}
	for _, bad := range []string{"{", `[{"file":"a.go","line":1,"reason":"r"}]`, `[{"line":1,"reason":"r","approver":"o"}]`, `[{"file":"a.go","reason":"r","approver":"o"}]`, `[{"file":"a.go","line":1,"approver":"o"}]`} {
		if _, err := ParseExceptions(strings.NewReader(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
