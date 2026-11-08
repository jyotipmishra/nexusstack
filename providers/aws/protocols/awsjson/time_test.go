package awsjson

import (
	"encoding/json"
	"testing"
	"time"
)

func TestTimeIsEpochSeconds(t *testing.T) {
	for _, tc := range []struct {
		at   time.Time
		wire string
	}{
		{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "1767323045"},
		{time.Date(2026, 1, 2, 3, 4, 5, 120_000_000, time.UTC), "1767323045.120"},
		{time.Unix(0, 0).UTC(), "0"},
	} {
		got, err := json.Marshal(Time{tc.at})
		if err != nil || string(got) != tc.wire {
			t.Errorf("Marshal(%v) = %s, %v, want %s", tc.at, got, err, tc.wire)
		}
		var back Time
		if err := json.Unmarshal(got, &back); err != nil || !back.Equal(tc.at) || back.Location() != time.UTC {
			t.Errorf("Unmarshal(%s) = %v, %v, want %v in UTC", got, back.Time, err, tc.at)
		}
	}
}

func TestTimeRoundsToTheMillisecond(t *testing.T) {
	var got Time
	if err := json.Unmarshal([]byte("1767323045.1236"), &got); err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 1, 2, 3, 4, 5, 124_000_000, time.UTC); !got.Equal(want) {
		t.Errorf("got %v, want %v", got.Time, want)
	}
	// Scientific notation, as some clients send, is a number too.
	if err := json.Unmarshal([]byte("1.767323045E9"), &got); err != nil || got.Unix() != 1767323045 {
		t.Errorf("got %v, %v", got.Time, err)
	}
}

func TestTimeNullLeavesItUnchanged(t *testing.T) {
	at := Time{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	got := at
	if err := got.UnmarshalJSON([]byte("null")); err != nil || got != at {
		t.Errorf("got %v, %v", got.Time, err)
	}
}

func TestTimeRejectsWhatIsntSeconds(t *testing.T) {
	for _, wire := range []string{`"2026-01-02T03:04:05Z"`, "true", "1e306"} {
		var got Time
		if err := json.Unmarshal([]byte(wire), &got); err == nil {
			t.Errorf("Unmarshal(%s) = %v, want an error", wire, got.Time)
		}
	}
}
