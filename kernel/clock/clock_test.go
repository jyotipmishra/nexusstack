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

func TestRealAfter(t *testing.T) {
	select {
	case <-(Real{}).After(time.Millisecond):
	case <-time.After(5 * time.Second):
		t.Fatal("never fired")
	}
}

func TestFakeAfter(t *testing.T) {
	f := NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	fired := func(ch <-chan time.Time) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	if !fired(f.After(0)) || !fired(f.After(-time.Second)) {
		t.Fatal("a wait with nothing left should fire at once")
	}
	if f.Waiters() != 0 {
		t.Fatalf("waiters = %d", f.Waiters())
	}
	short, long := f.After(time.Second), f.After(time.Minute)
	if f.Waiters() != 2 {
		t.Fatalf("waiters = %d", f.Waiters())
	}
	f.Advance(time.Second - time.Nanosecond)
	if fired(short) {
		t.Fatal("fired early")
	}
	f.Advance(time.Nanosecond)
	if !fired(short) {
		t.Fatal("should fire exactly when its time arrives")
	}
	if fired(long) {
		t.Fatal("the longer wait fired early")
	}
	if f.Waiters() != 1 {
		t.Fatalf("waiters = %d", f.Waiters())
	}
	f.Advance(time.Hour)
	if !fired(long) {
		t.Fatal("the longer wait should have been kept")
	}
}
