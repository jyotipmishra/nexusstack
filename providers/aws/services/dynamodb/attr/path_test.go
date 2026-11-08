package attr

import (
	"encoding/json"
	"testing"
)

func name(n string) Step { return Step{Name: n} }
func index(i int) Step   { return Step{Index: i, List: true} }

func doc() Item {
	return Item{
		"id": str("1"),
		"order": {M: Item{
			"lines": {L: []Value{
				{M: Item{"sku": str("a"), "qty": num("1")}},
				{M: Item{"sku": str("b"), "qty": num("2")}},
				{M: Item{"sku": str("c"), "qty": num("3")}},
			}},
			"note": str("hi"),
		}},
		"tags": {L: []Value{str("x"), str("y")}},
	}
}

func encode(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestPathString(t *testing.T) {
	p := Path{name("order"), name("lines"), index(2), name("sku")}
	if got := p.String(); got != "order.lines[2].sku" {
		t.Errorf("String() = %q", got)
	}
}

func TestPathOverlaps(t *testing.T) {
	a := Path{name("a"), name("b")}
	for _, tc := range []struct {
		p, q Path
		want bool
	}{
		{a, a, true}, {a, Path{name("a")}, true}, {Path{name("a")}, a, true},
		{a, Path{name("a"), name("c")}, false}, {a, Path{name("b")}, false},
		{Path{name("l"), index(0)}, Path{name("l"), index(1)}, false},
	} {
		if got := tc.p.Overlaps(tc.q); got != tc.want {
			t.Errorf("%s overlaps %s = %v", tc.p, tc.q, got)
		}
	}
}

func TestGet(t *testing.T) {
	item := doc()
	if v, ok := Get(item, Path{name("order"), name("lines"), index(1), name("sku")}); !ok || *v.S != "b" {
		t.Errorf("got %+v, %v", v, ok)
	}
	for _, p := range []Path{
		{name("missing")},
		{name("order"), name("missing")},
		{name("order"), name("lines"), index(9)},
		{name("id"), name("x")},
		{name("tags"), name("x")},
		{name("order"), index(0)},
	} {
		if v, ok := Get(item, p); ok {
			t.Errorf("Get(%s) = %+v", p, v)
		}
	}
}

func TestSet(t *testing.T) {
	item := doc()
	for _, tc := range []struct {
		p Path
		v Value
	}{
		{Path{name("new")}, str("n")},
		{Path{name("order"), name("note")}, str("bye")},
		{Path{name("order"), name("lines"), index(0), name("qty")}, num("9")},
		{Path{name("tags"), index(1)}, str("z")},
		{Path{name("tags"), index(2)}, str("end")}, // The index just past the end appends too.
		{Path{name("tags"), index(7)}, str("appended")},
	} {
		if err := Set(item, tc.p, tc.v); err != nil {
			t.Fatalf("Set(%s): %v", tc.p, err)
		}
	}
	checks := map[string]string{"new": `{"S":"n"}`, "tags": `{"L":[{"S":"x"},{"S":"z"},{"S":"end"},{"S":"appended"}]}`}
	for attr, want := range checks {
		if got := encode(t, item[attr]); got != want {
			t.Errorf("%s = %s, want %s", attr, got, want)
		}
	}
	if v, _ := Get(item, Path{name("order"), name("lines"), index(0), name("qty")}); *v.N != "9" {
		t.Errorf("qty = %s", *v.N)
	}
	if v, _ := Get(item, Path{name("order"), name("note")}); *v.S != "bye" {
		t.Errorf("note = %s", *v.S)
	}
	for _, p := range []Path{
		{name("missing"), name("x")},
		{name("tags"), index(9), name("x")},
		{name("id"), name("x")},
		{name("order"), index(0)},
		{name("order"), name("lines"), index(0), name("sku"), name("x")},
	} {
		if err := Set(item, p, str("v")); err != errBadPath {
			t.Errorf("Set(%s): err = %v", p, err)
		}
	}
}

func TestRemove(t *testing.T) {
	item := doc()
	for _, p := range []Path{
		{name("id")},
		{name("missing")},
		{name("order"), name("lines"), index(0)},
		{name("order"), name("lines"), index(0), name("qty")},
		{name("tags"), index(5)},
	} {
		if err := Remove(item, p); err != nil {
			t.Fatalf("Remove(%s): %v", p, err)
		}
	}
	want := `{"order":{"M":{"lines":{"L":[{"M":{"sku":{"S":"b"}}},{"M":{"qty":{"N":"3"},"sku":{"S":"c"}}}]},"note":{"S":"hi"}}},"tags":{"L":[{"S":"x"},{"S":"y"}]}}`
	if got := encode(t, item); got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	for _, p := range []Path{
		{name("missing"), name("x")},
		{name("tags"), index(9), name("x")},
		{name("tags"), name("x")},
		{name("order"), name("lines"), index(0), name("sku"), name("x")},
	} {
		if err := Remove(item, p); err != errBadPath {
			t.Errorf("Remove(%s): err = %v", p, err)
		}
	}
}

func TestProject(t *testing.T) {
	item := doc()
	got := Project(item, []Path{
		{name("id")},
		{name("order"), name("lines"), index(2), name("sku")},
		{name("order"), name("lines"), index(0)},
		{name("order"), name("lines"), index(0), name("qty")}, // Inside a path already taken whole.
		{name("tags")},
		{name("tags"), index(0)}, // Likewise, listed after the whole.
		{name("missing")},
	})
	want := `{"id":{"S":"1"},"order":{"M":{"lines":{"L":[{"M":{"qty":{"N":"1"},"sku":{"S":"a"}}},{"M":{"sku":{"S":"c"}}}]}}},"tags":{"L":[{"S":"x"},{"S":"y"}]}}`
	if raw := encode(t, got); raw != want {
		t.Errorf("got %s\nwant %s", raw, want)
	}
	// A broader path given after a narrower one still takes the whole value.
	got = Project(item, []Path{{name("order"), name("note")}, {name("order")}})
	if raw := encode(t, got["order"]); raw != encode(t, item["order"]) {
		t.Errorf("got %s", raw)
	}
}
