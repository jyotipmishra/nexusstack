package attr

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func str(s string) Value   { return Value{S: &s} }
func num(s string) Value   { return Value{N: &s} }
func bin(s string) Value   { return Value{B: []byte(s)} }
func boolean(b bool) Value { return Value{BOOL: &b} }

var null = Value{NULL: ptr(true)}

func TestKindNamesEveryMember(t *testing.T) {
	for want, v := range map[string]Value{
		S: str(""), N: num("1"), B: bin(""), SS: {SS: []string{"a"}}, NS: {NS: []string{"1"}}, BS: {BS: [][]byte{{1}}},
		M: {M: Item{}}, L: {L: []Value{}}, Null: null, Bool: boolean(false), "": {},
	} {
		if got := Kind(v); got != want {
			t.Errorf("Kind(%+v) = %q, want %q", v, got, want)
		}
	}
}

func TestNormalizeAcceptsAndCanonicalizes(t *testing.T) {
	in := Value{M: Item{
		"n":     num("01.50"),
		"ns":    {NS: []string{"1e2", "3"}},
		"l":     {L: []Value{num("2.0"), str(""), {L: []Value{}}}},
		"empty": {M: Item{}},
		"ss":    {SS: []string{"a", "b"}},
		"bs":    {BS: [][]byte{{1}, {2}}},
		"b":     bin(""),
		"null":  null,
		"bool":  boolean(false),
	}}
	got, err := Normalize(in)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"M":{"b":{"B":""},"bool":{"BOOL":false},"bs":{"BS":["AQ==","Ag=="]},"empty":{"M":{}},"l":{"L":[{"N":"2"},{"S":""},{"L":[]}]},"n":{"N":"1.5"},"ns":{"NS":["100","3"]},"null":{"NULL":true},"ss":{"SS":["a","b"]}}}`
	if raw, _ := json.Marshal(got); string(raw) != want {
		t.Errorf("got %s\nwant %s", raw, want)
	}
	if *in.M["n"].N != "01.50" {
		t.Error("Normalize changed its input")
	}
}

func TestNormalizeRejects(t *testing.T) {
	deep := str("x")
	for range maxDepth + 1 {
		deep = Value{L: []Value{deep}}
	}
	for name, tc := range map[string]struct {
		v    Value
		want string
	}{
		"empty":            {Value{}, "is empty"},
		"two members":      {Value{S: ptr("a"), N: ptr("1")}, "more than one datatypes"},
		"bad number":       {num("x"), "cannot be converted"},
		"bad number in NS": {Value{NS: []string{"1", "x"}}, "cannot be converted"},
		"bad UTF-8":        {str("\xff"), "UTF-8"},
		"empty SS":         {Value{SS: []string{}}, "An string set  may not be empty"},
		"empty NS":         {Value{NS: []string{}}, "An number set  may not be empty"},
		"empty BS":         {Value{BS: [][]byte{}}, "An binary set  may not be empty"},
		"duplicate SS":     {Value{SS: []string{"a", "a"}}, "duplicates"},
		"duplicate NS":     {Value{NS: []string{"1", "1.0"}}, "duplicates"},
		"duplicate BS":     {Value{BS: [][]byte{{1}, {1}}}, "duplicates"},
		"false NULL":       {Value{NULL: ptr(false)}, "must have the value of true"},
		"bad in map":       {Value{M: Item{"a": {}}}, "is empty"},
		"bad in list":      {Value{L: []Value{{}}}, "is empty"},
		"too deep":         {deep, "Nesting Levels"},
	} {
		_, err := Normalize(tc.v)
		e, ok := err.(*Error)
		if !ok || e.Error() != e.Message || !strings.Contains(e.Message, tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestNestingLimitIsInclusive(t *testing.T) {
	v := str("x")
	for range maxDepth {
		v = Value{M: Item{"m": v}}
	}
	if _, err := Normalize(v); err != nil {
		t.Fatalf("%d levels: %v", maxDepth, err)
	}
	if _, err := Normalize(Value{L: []Value{v}}); err == nil {
		t.Fatalf("%d levels were accepted", maxDepth+1)
	}
}

func TestNormalizeItem(t *testing.T) {
	got, err := NormalizeItem(Item{"a": num("1.0")})
	if err != nil || *got["a"].N != "1" {
		t.Fatalf("got %+v, %v", got, err)
	}
	for name, item := range map[string]Item{
		"empty name": {"": str("x")},
		"long name":  {strings.Repeat("n", maxNameLen+1): str("x")},
		"bad value":  {"a": {}},
	} {
		if _, err := NormalizeItem(item); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if err := CheckName(strings.Repeat("n", maxNameLen)); err != nil {
		t.Errorf("longest name: %v", err)
	}
}

func TestEqual(t *testing.T) {
	same := [][2]Value{
		{str("a"), str("a")}, {num("1"), num("1")}, {bin("a"), bin("a")},
		{{SS: []string{"a", "b"}}, {SS: []string{"b", "a"}}},
		{{NS: []string{"1", "2"}}, {NS: []string{"2", "1"}}},
		{{BS: [][]byte{{1}, {2}}}, {BS: [][]byte{{2}, {1}}}},
		{{M: Item{"a": num("1")}}, {M: Item{"a": num("1")}}},
		{{L: []Value{str("a")}}, {L: []Value{str("a")}}},
		{null, null}, {boolean(true), boolean(true)},
	}
	for _, p := range same {
		if !Equal(p[0], p[1]) {
			t.Errorf("Equal(%+v, %+v) = false", p[0], p[1])
		}
	}
	different := [][2]Value{
		{str("a"), str("b")}, {str("1"), num("1")}, {num("1"), num("2")}, {bin("a"), bin("b")},
		{{SS: []string{"a"}}, {SS: []string{"a", "b"}}}, {{SS: []string{"a", "c"}}, {SS: []string{"a", "b"}}},
		{{NS: []string{"1"}}, {NS: []string{"2"}}}, {{BS: [][]byte{{1}}}, {BS: [][]byte{{2}}}},
		{{M: Item{"a": num("1")}}, {M: Item{"a": num("2")}}}, {{M: Item{"a": num("1")}}, {M: Item{"b": num("1")}}},
		{{M: Item{"a": num("1")}}, {M: Item{}}},
		{{L: []Value{str("a")}}, {L: []Value{str("b")}}}, {boolean(true), boolean(false)},
	}
	for _, p := range different {
		if Equal(p[0], p[1]) {
			t.Errorf("Equal(%+v, %+v) = true", p[0], p[1])
		}
	}
}

func TestCompare(t *testing.T) {
	for _, tc := range []struct {
		a, b Value
		want int
	}{
		{str("a"), str("b"), -1}, {str("b"), str("a"), 1}, {str("a"), str("a"), 0},
		{num("9"), num("10"), -1}, {num("-1"), num("-2"), 1},
		{bin("\x01"), bin("\x02"), -1},
	} {
		if got, ok := Compare(tc.a, tc.b); !ok || got != tc.want {
			t.Errorf("Compare(%+v, %+v) = %d, %v, want %d", tc.a, tc.b, got, ok, tc.want)
		}
	}
	for _, p := range [][2]Value{{str("1"), num("1")}, {boolean(true), boolean(false)}, {null, null}} {
		if _, ok := Compare(p[0], p[1]); ok {
			t.Errorf("Compare(%+v, %+v) is ok", p[0], p[1])
		}
	}
}

func TestKeyBytesOrderLikeKeys(t *testing.T) {
	if got := KeyBytes(str("abc")); string(got) != "abc" {
		t.Errorf("string key = %q", got)
	}
	if got := KeyBytes(bin("\x00\x01")); !bytes.Equal(got, []byte{0, 1}) {
		t.Errorf("binary key = %v", got)
	}
	if bytes.Compare(KeyBytes(num("9")), KeyBytes(num("10"))) >= 0 {
		t.Error("9 doesn't sort before 10")
	}
}

func TestSizes(t *testing.T) {
	for _, tc := range []struct {
		v    Value
		want int
	}{
		{str("héllo"), 6}, {num("12345"), 4}, {num("0"), 1}, {bin("abc"), 3},
		{Value{SS: []string{"ab", "c"}}, 3}, {Value{NS: []string{"1", "22"}}, 4}, {Value{BS: [][]byte{{1, 2}, {3}}}, 3},
		{Value{M: Item{"k": str("v")}}, 3 + 1 + 1 + 1}, {Value{L: []Value{str("ab"), null}}, 3 + 3 + 2},
		{null, 1}, {boolean(true), 1},
	} {
		if got := Size(tc.v); got != tc.want {
			t.Errorf("Size(%+v) = %d, want %d", tc.v, got, tc.want)
		}
	}
	if got := ItemSize(Item{"id": str("abc"), "n": num("1")}); got != 2+3+1+2 {
		t.Errorf("ItemSize = %d", got)
	}
	if ErrTooLarge.Error() == "" {
		t.Error("ErrTooLarge has no message")
	}
}
