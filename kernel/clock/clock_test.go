package clock

import (
	"testing"
	"time"
)

func TestReal(t *testing.T) {
	before := time.Now()
	if got := (Real{}).Now(); got.Before(before) {
		t.Fatalf("Now() = %v, before %v", got, before)
	}
}

func TestFake(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := NewFake(start)
	if !f.Now().Equal(start) {
		t.Fatalf("Now() = %v", f.Now())
	}
	f.Advance(time.Minute)
	if want := start.Add(time.Minute); !f.Now().Equal(want) {
		t.Fatalf("after Advance, Now() = %v, want %v", f.Now(), want)
	}
}
