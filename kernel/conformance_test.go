package kernel

import "testing"

func TestParseConformance(t *testing.T) {
	c, err := ParseConformance([]byte(`{"operations":{"A":{"level":"partial","gaps":"g","sdkTests":["T"],"errorTests":["E"]},"B":{"level":"full","languages":{"go":"T"},"fixture":"f","parityTest":"P"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	a, b := c.Operations["A"], c.Operations["B"]
	if a.Level != LevelPartial || a.Gaps != "g" || a.SDKTests[0] != "T" || a.ErrorTests[0] != "E" {
		t.Fatalf("%+v", a)
	}
	if b.Level != LevelFull || b.Languages["go"] != "T" || b.Fixture != "f" || b.ParityTest != "P" {
		t.Fatalf("%+v", b)
	}
	if _, err := ParseConformance([]byte("{")); err == nil {
		t.Fatal("expected an error for bad data")
	}
}

func TestMustLevels(t *testing.T) {
	levels := MustLevels([]byte(`{"operations":{"A":{"level":"partial"},"B":{"level":"stub"}}}`))
	if len(levels) != 2 || levels["A"] != LevelPartial || levels["B"] != LevelStub {
		t.Fatalf("%v", levels)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("expected a panic for bad data")
		}
	}()
	MustLevels([]byte("{"))
}
