package expr

import (
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

func apply(t *testing.T, it attr.Item, src string) error {
	t.Helper()
	u, err := ParseUpdate(newCtx(t), src)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return u.Apply(it)
}

func TestUpdates(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"SET a = :s", `{"a":{"S":"abc"},"count":{"N":"5"},"list":{"L":[{"S":"a"}]},"tags":{"SS":["x","y"]}}`},
		{"set count = count + :n1", `{"count":{"N":"6"},"list":{"L":[{"S":"a"}]},"tags":{"SS":["x","y"]}}`},
		{"SET count = count - :n10, b = :n1 + :n2", `{"b":{"N":"3"},"count":{"N":"-5"},"list":{"L":[{"S":"a"}]},"tags":{"SS":["x","y"]}}`},
		{"SET a = if_not_exists(a, :n1), count = if_not_exists(count, :n10)", `{"a":{"N":"1"},"count":{"N":"5"},"list":{"L":[{"S":"a"}]},"tags":{"SS":["x","y"]}}`},
		{"SET list = list_append(list, :l)", `{"count":{"N":"5"},"list":{"L":[{"S":"a"},{"S":"new"}]},"tags":{"SS":["x","y"]}}`},
		{"SET list = list_append(:l, list)", `{"count":{"N":"5"},"list":{"L":[{"S":"new"},{"S":"a"}]},"tags":{"SS":["x","y"]}}`},
		{"SET a = count, count = :n1", `{"a":{"N":"5"},"count":{"N":"1"},"list":{"L":[{"S":"a"}]},"tags":{"SS":["x","y"]}}`},
		{"REMOVE count, list[0], nope", `{"list":{"L":[]},"tags":{"SS":["x","y"]}}`},
		{"ADD count :n2, fresh :ns, tags :ss", `{"count":{"N":"7"},"fresh":{"NS":["1","2"]},"list":{"L":[{"S":"a"}]},"tags":{"SS":["x","y"]}}`},
		{"ADD tags :ss DELETE nope :ss", `{"count":{"N":"5"},"list":{"L":[{"S":"a"}]},"tags":{"SS":["x","y"]}}`},
		{"DELETE tags :ss", `{"count":{"N":"5"},"list":{"L":[{"S":"a"}]}}`},
		{"SET a = :s REMOVE count ADD n :n1 DELETE tags :ss", `{"a":{"S":"abc"},"list":{"L":[{"S":"a"}]},"n":{"N":"1"}}`},
	} {
		it := item(t, `{"count":{"N":"5"},"list":{"L":[{"S":"a"}]},"tags":{"SS":["x","y"]}}`)
		if err := apply(t, it, tc.src); err != nil {
			t.Errorf("%s: %v", tc.src, err)
			continue
		}
		if got := encode(t, it); got != tc.want {
			t.Errorf("%s:\ngot  %s\nwant %s", tc.src, got, tc.want)
		}
	}
}

func TestSetsAddAndDelete(t *testing.T) {
	it := item(t, `{"s":{"SS":["a","b"]},"n":{"NS":["1","3"]},"b":{"BS":["AQ==","Ag=="]}}`)
	ctx := NewContext(nil, item(t, `{":s":{"SS":["b","c"]},":n":{"NS":["3","4"]},":b":{"BS":["Ag==","Aw=="]}}`))
	u, err := ParseUpdate(ctx, "ADD s :s, n :n, b :b")
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Apply(it); err != nil {
		t.Fatal(err)
	}
	if got, want := encode(t, it), `{"b":{"BS":["AQ==","Ag==","Aw=="]},"n":{"NS":["1","3","4"]},"s":{"SS":["a","b","c"]}}`; got != want {
		t.Errorf("after ADD: %s", got)
	}
	u, err = ParseUpdate(ctx, "DELETE s :s, n :n, b :b")
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Apply(it); err != nil {
		t.Fatal(err)
	}
	if got, want := encode(t, it), `{"b":{"BS":["AQ=="]},"n":{"NS":["1"]},"s":{"SS":["a"]}}`; got != want {
		t.Errorf("after DELETE: %s", got)
	}
}

func TestSetValuesComeFromTheOriginalItem(t *testing.T) {
	it := item(t, `{"m":{"M":{"x":{"N":"1"}}},"l":{"L":[{"N":"1"}]}}`)
	// Both values are read before either change is made, so swapping works.
	if err := apply(t, it, "SET m = l, l = m"); err != nil {
		t.Fatal(err)
	}
	if got := encode(t, it); got != `{"l":{"M":{"x":{"N":"1"}}},"m":{"L":[{"N":"1"}]}}` {
		t.Errorf("got %s", got)
	}
	// A nested change doesn't leak into the snapshot the values are read from.
	it = item(t, `{"m":{"M":{"x":{"N":"1"}}},"l":{"L":[{"N":"1"}]}}`)
	if err := apply(t, it, "SET m.x = :n2, l[0] = :n2, copy = m.x"); err != nil {
		t.Fatal(err)
	}
	if got := encode(t, it); got != `{"copy":{"N":"1"},"l":{"L":[{"N":"2"}]},"m":{"M":{"x":{"N":"2"}}}}` {
		t.Errorf("got %s", got)
	}
}

func TestUpdateApplyErrors(t *testing.T) {
	for src, want := range map[string]string{
		"SET a = nope":                  "does not exist in the item",
		"SET a = nope + :n1":            "does not exist in the item",
		"SET a = :n1 + nope":            "does not exist in the item",
		"SET a = word + :n1":            "incorrect data type",
		"SET a = :big + :big":           "overflow",
		"SET a = list_append(nope, :l)": "does not exist in the item",
		"SET a = list_append(:l, nope)": "does not exist in the item",
		"SET a = list_append(word, :l)": "incorrect data type",
		"SET deep.x.y = :s":             "document path provided in the update expression is invalid",
		"REMOVE deep.x.y":               "document path provided in the update expression is invalid",
		"ADD word :n1":                  "incorrect data type",
		"ADD big :big":                  "overflow",
		"ADD deep.x.y :n1":              "document path provided in the update expression is invalid",
		"DELETE word :ss":               "incorrect data type",
	} {
		it := item(t, `{"word":{"S":"w"},"big":{"N":"9e125"}}`)
		if err := apply(t, it, src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", src, err, want)
		}
	}
}

func TestUpdateParseErrors(t *testing.T) {
	for src, want := range map[string]string{
		"":                              "can not be empty",
		"SET":                           `token: "<EOF>"`,
		"SET a":                         `token: "<EOF>"`,
		"SET a = ":                      `token: "<EOF>"`,
		"SET a = :s,":                   `token: "<EOF>"`,
		"SET a = :s + ":                 `token: "<EOF>"`,
		"SET a = :nope":                 "attribute value: :nope",
		"UPSERT a = :s":                 `token: "UPSERT"`,
		":s":                            `token: ":s"`,
		"SET a = :s SET b = :s":         `The "SET" section can only be used once`,
		"SET a = :s, a = :n1":           "Two document paths overlap",
		"SET a.b = :s REMOVE a":         "path one: [a.b], path two: [a]",
		"ADD a :s":                      "operator: ADD, operand type: S",
		"DELETE a :n1":                  "operator: DELETE, operand type: N",
		"ADD a b":                       `token: "b"`,
		"SET a = if_not_exists(:s, :s)": `token: ":s"`,
		"SET a = if_not_exists(b :s)":   `token: ":s"`,
		"SET a = if_not_exists(b, )":    `token: ")"`,
		"SET a = if_not_exists(b, :s":   `token: "<EOF>"`,
		"SET a = list_append(, :l)":     `token: ","`,
		"SET a = list_append(:l :l)":    `token: ":l"`,
		"SET a = list_append(:l, )":     `token: ")"`,
		"SET a = list_append(:l, :l":    `token: "<EOF>"`,
		"SET a = :s + :nope":            "attribute value: :nope",
	} {
		if _, err := ParseUpdate(newCtx(t), src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", src, err, want)
		}
	}
}

func TestUpdatePaths(t *testing.T) {
	u, err := ParseUpdate(newCtx(t), "SET a = :s REMOVE b ADD c :n1 DELETE d :ss")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range u.Paths() {
		got = append(got, p.String())
	}
	if strings.Join(got, ",") != "a,b,c,d" {
		t.Errorf("Paths() = %v", got)
	}
}

func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		"#n = :s AND (count BETWEEN :n1 AND :n5 OR attribute_exists(a.b[1]))",
		"SET a = list_append(if_not_exists(l, :l), :l) REMOVE b ADD c :n1 DELETE d :ss",
		"pk = :s AND begins_with(sk, :a)",
		"a, b.c[0], #o",
		"size(x) IN (:n1, :n2)", "NOT NOT (a <> :s)", "", "(((", "a[", "SET a = a + :n1 - :n1",
	} {
		f.Add(seed)
	}
	it := item(f, sample)
	f.Fuzz(func(t *testing.T, src string) {
		ctx := NewContext(names, item(t, values))
		if c, err := ParseCondition(ctx, "ConditionExpression", src); err == nil {
			c.Eval(it)
		}
		if u, err := ParseUpdate(ctx, src); err == nil {
			_ = u.Apply(clone(it))
		}
		_, _ = ParseProjection(ctx, src)
		_, _ = ParseKeyCondition(ctx, src, "pk", "sk")
		_ = ctx.CheckUnused()
	})
}
