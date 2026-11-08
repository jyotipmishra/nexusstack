package expr

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

// item decodes an item written in DynamoDB JSON.
func item(t testing.TB, s string) attr.Item {
	t.Helper()
	var out attr.Item
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatal(err)
	}
	out, err := attr.NormalizeItem(out)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func encode(t testing.TB, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// values are the placeholders every test can use.
const values = `{
	":s":{"S":"abc"},":a":{"S":"a"},":z":{"S":"z"},":empty":{"S":""},
	":n1":{"N":"1"},":n2":{"N":"2"},":n5":{"N":"5"},":n10":{"N":"10"},":big":{"N":"9e125"},
	":b":{"B":"AQI="},":b1":{"B":"AQ=="},
	":ss":{"SS":["x","y"]},":ns":{"NS":["1","2"]},":bs":{"BS":["AQ=="]},":x":{"S":"x"},
	":l":{"L":[{"S":"new"}]},":m":{"M":{"k":{"S":"v"}}},":t":{"BOOL":true},
	":typeS":{"S":"S"},":typeBad":{"S":"Q"},":typeNum":{"N":"1"}
}`

var names = map[string]string{"#n": "name", "#o": "order", "#k": "pk"}

func newCtx(t testing.TB) *Context {
	t.Helper()
	return NewContext(names, item(t, values))
}

const sample = `{
	"pk":{"S":"p1"},"sk":{"N":"5"},"name":{"S":"abc"},"count":{"N":"5"},"data":{"B":"AQID"},
	"tags":{"SS":["x","y"]},"nums":{"NS":["1","2"]},"bins":{"BS":["AQ=="]},
	"list":{"L":[{"S":"a"},{"N":"1"}]},"order":{"M":{"lines":{"L":[{"M":{"qty":{"N":"2"}}}]}}},
	"flag":{"BOOL":true},"nothing":{"NULL":true}
}`

func TestConditions(t *testing.T) {
	it := item(t, sample)
	for src, want := range map[string]bool{
		"#n = :s":      true,
		"#n = :a":      false,
		"#n <> :a":     true,
		"#n <> :s":     false,
		"nope <> :a":   true,
		"nope = :a":    false,
		"count < :n10": true, "count <= :n5": true, "count > :n1": true, "count >= :n5": true,
		"count < :n1": false, "count > :n10": false, "nope < :n1": false, "#n < :n1": false,
		"count > :n5": false, "count < :n5": false, "count BETWEEN :n5 AND :n5": true, "zZA = :s OR AZz = :s": false,
		"count BETWEEN :n1 AND :n5":             true,
		"count BETWEEN :n1 AND :n2":             false,
		"#n IN (:a, :s)":                        true,
		"#n IN (:a)":                            false,
		"attribute_exists(#n)":                  true,
		"attribute_exists(nope)":                false,
		"attribute_not_exists(nope)":            true,
		"attribute_not_exists(#o.lines[0].qty)": false,
		"attribute_type(#n, :typeS)":            true,
		"attribute_type(count, :typeS)":         false,
		"attribute_type(nope, :typeS)":          false,
		"begins_with(#n, :a)":                   true,
		"begins_with(#n, :z)":                   false,
		"begins_with(data, :b)":                 true,
		"begins_with(count, #n)":                false,
		"contains(#n, :a)":                      true,
		"contains(#n, :z)":                      false,
		"contains(data, :b1)":                   true,
		"contains(tags, :x)":                    true,
		"contains(nums, :n1)":                   true,
		"contains(bins, :b1)":                   true,
		"contains(list, :a)":                    true,
		"contains(flag, :a)":                    false,
		"contains(tags, :n1)":                   false,
		"contains(nope, :a)":                    false,
		"size(#n) = :n1":                        false,
		"size(#n) > :n2":                        true,
		"size(data) BETWEEN :n2 AND :n5":        true,
		"size(tags) = :n2":                      true,
		"size(nums) = :n2":                      true,
		"size(bins) = :n1":                      true,
		"size(list) = :n2":                      true,
		"size(#o) = :n1":                        true,
		"size(flag) = :n1":                      false,
		"size(nope) = :n1":                      false,
		"#o.lines[0].qty = :n2":                 true,
		"NOT #n = :a":                           true,
		"not #n = :s":                           false,
		"#n = :a OR #n = :s":                    true,
		"#n = :s AND count = :n1":               false,
		"(#n = :a OR #n = :s) AND count = :n5":  true,
		"#n = :a OR #n = :s AND count = :n1":    false, // AND binds tighter than OR.
		"NOT (#n = :a)":                         true,
		"flag = :t":                             true,
	} {
		ctx := newCtx(t)
		c, err := ParseCondition(ctx, "ConditionExpression", src)
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if got := c.Eval(it); got != want {
			t.Errorf("%s = %v, want %v", src, got, want)
		}
	}
}

func TestConditionErrors(t *testing.T) {
	long := ":n1" + strings.Repeat(", :n1", maxInList)
	for src, want := range map[string]string{
		"":                             "can not be empty",
		"   ":                          "can not be empty",
		"#n =":                         `Syntax error; token: "<EOF>"`,
		"#n = :s extra":                `token: "extra"`,
		"#n == :s":                     `token: "="`,
		"# = :s":                       `token: "#"`,
		"#n = : ":                      `token: ":"`,
		"#n ! :s":                      `token: "!"`,
		"#n = :missing":                "attribute value: :missing",
		"#missing = :s":                "attribute name: #missing",
		"a.#missing = :s":              "attribute name: #missing",
		"a. = :s":                      `token: "="`,
		"a[x] = :s":                    `token: "x"`,
		"a[1 = :s":                     `token: "="`,
		"a[1":                          `token: "<EOF>"`,
		"a[99999999999999999999] = :s": `token: "99999999999999999999"`,
		"(#n = :s":                     `token: "<EOF>"`,
		"#n BETWEEN :n1 :n2":           `token: ":n2"`,
		"#n BETWEEN :n5 AND :n1":       "upper bound",
		"#n BETWEEN :x AND":            `token: "<EOF>"`,
		"#n BETWEEN ) AND :n1":         `token: ")"`,
		"#n BETWEEN AND :n1":           `token: ":n1"`, // AND is read as an attribute name.
		"#n IN :s":                     `token: ":s"`,
		"#n IN (:s":                    `token: "<EOF>"`,
		"#n IN (,)":                    `token: ","`,
		"#n IN (" + long + ")":         "too many operands",
		"attribute_exists(#n":          `token: "<EOF>"`,
		"attribute_exists(:s)":         `token: ":s"`,
		"begins_with(#n :s)":           `token: ":s"`,
		"begins_with(#n, )":            `token: ")"`,
		"begins_with(#n, :n1)":         "operand type: N",
		"attribute_type(#n, :typeBad)": "Invalid attribute type name",
		"attribute_type(#n, :typeNum)": "Invalid attribute type name",
		"size(:s) = :n1":               `token: ":s"`,
		"size(#n = :n1":                `token: "="`,
		"NOT":                          `token: "<EOF>"`,
		"#n = :s AND":                  `token: "<EOF>"`,
		"#n = :s OR":                   `token: "<EOF>"`,
		"#n = :s AND (":                `token: "<EOF>"`,
		"#n":                           `token: "<EOF>"`,
		"#n = :s OR NOT (":             `token: "<EOF>"`,
		"#n = :s AND #n = :x)":         `token: ")"`,
	} {
		_, err := ParseCondition(newCtx(t), "ConditionExpression", src)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", src, err, want)
		}
	}
}

func TestInListLimitIsInclusive(t *testing.T) {
	src := "count IN (:n1" + strings.Repeat(", :n1", maxInList-1) + ")"
	if _, err := ParseCondition(newCtx(t), "ConditionExpression", src); err != nil {
		t.Fatalf("%d operands: %v", maxInList, err)
	}
}

func TestSyntaxErrorNamesTheExpression(t *testing.T) {
	_, err := ParseCondition(newCtx(t), "FilterExpression", "a = = :s")
	if err == nil || err.Error() != `Invalid FilterExpression: Syntax error; token: "=", near: "a = ="` {
		t.Errorf("err = %v", err)
	}
}

func TestUnusedPlaceholders(t *testing.T) {
	ctx := NewContext(map[string]string{"#a": "a", "#b": "b"}, item(t, `{":x":{"S":"x"},":y":{"S":"y"}}`))
	if _, err := ParseCondition(ctx, "ConditionExpression", "#a = :x"); err != nil {
		t.Fatal(err)
	}
	if err := ctx.CheckUnused(); err == nil || !strings.Contains(err.Error(), "ExpressionAttributeNames unused in expressions: keys: {#b}") {
		t.Errorf("err = %v", err)
	}
	if _, err := ParseProjection(ctx, "#b"); err != nil {
		t.Fatal(err)
	}
	if err := ctx.CheckUnused(); err == nil || !strings.Contains(err.Error(), "ExpressionAttributeValues unused in expressions: keys: {:y}") {
		t.Errorf("err = %v", err)
	}
	if _, err := ParseCondition(ctx, "ConditionExpression", "#a = :y"); err != nil {
		t.Fatal(err)
	}
	if err := ctx.CheckUnused(); err != nil {
		t.Errorf("err = %v", err)
	}
}

func TestProjection(t *testing.T) {
	paths, err := ParseProjection(newCtx(t), "pk, #o.lines[0].qty , tags")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range paths {
		got = append(got, p.String())
	}
	if strings.Join(got, "|") != "pk|order.lines[0].qty|tags" {
		t.Errorf("got %v", got)
	}
	for src, want := range map[string]string{"": "can not be empty", "a,": `token: "<EOF>"`, "a b": `token: "b"`, "#nope": "#nope"} {
		if _, err := ParseProjection(newCtx(t), src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", src, err, want)
		}
	}
}

func TestKeyCondition(t *testing.T) {
	for src, want := range map[string]string{
		"#k = :s":                             `{"Hash":{"S":"abc"},"Range":null}`,
		"pk = :s AND sk = :n1":                `{"Hash":{"S":"abc"},"Range":{"Op":"=","Low":{"N":"1"},"High":{}}}`,
		"sk < :n5 AND pk = :s":                `{"Hash":{"S":"abc"},"Range":{"Op":"\u003c","Low":{"N":"5"},"High":{}}}`,
		"pk = :s AND sk BETWEEN :n1 AND :n5":  `{"Hash":{"S":"abc"},"Range":{"Op":"BETWEEN","Low":{"N":"1"},"High":{"N":"5"}}}`,
		"(pk = :s) AND (begins_with(sk, :a))": `{"Hash":{"S":"abc"},"Range":{"Op":"begins_with","Low":{"S":"a"},"High":{}}}`,
	} {
		kc, err := ParseKeyCondition(newCtx(t), src, "pk", "sk")
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if got := encode(t, kc); got != want {
			t.Errorf("%s = %s\nwant %s", src, got, want)
		}
	}
	for src, want := range map[string]string{
		"pk = :s OR sk = :n1":               "Invalid operator used in KeyConditionExpression: OR",
		"NOT pk = :s":                       "Invalid operator used in KeyConditionExpression: NOT",
		"sk = :n1":                          "Query condition missed key schema element: pk",
		"pk < :s":                           "Query key condition not supported",
		"pk = :s AND pk = :s":               "Query key condition not supported",
		"pk = :s AND sk = :n1 AND sk = :n2": "Query key condition not supported",
		"pk = :s AND other = :n1":           "Query key condition not supported",
		"pk = :s AND sk <> :n1":             "Query key condition not supported",
		"pk = :s AND sk = sk":               "Query key condition not supported",
		"pk = :s AND sk BETWEEN :n1 AND sk": "Query key condition not supported",
		"pk = :s AND sk IN (:n1)":           "Query key condition not supported",
		"pk = :s AND contains(sk, :a)":      "Query key condition not supported",
		"pk = :s AND begins_with(sk.x, :a)": "Query key condition not supported",
		"pk = :s AND begins_with(sk, sk)":   "Query key condition not supported",
		"pk.x = :s":                         "Query key condition not supported",
		":s = pk":                           "Query key condition not supported",
		"pk =":                              "Syntax error",
	} {
		if _, err := ParseKeyCondition(newCtx(t), src, "pk", "sk"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", src, err, want)
		}
	}
	if _, err := ParseKeyCondition(newCtx(t), "pk = :s AND sk = :n1", "pk", ""); err == nil {
		t.Error("a sort key condition on a table without one was accepted")
	}
}
