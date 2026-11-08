package partiql

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

func encode(t testing.TB, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func sv(s string) attr.Value { return attr.Value{S: &s} }

func mustParse(t *testing.T, src string, params ...attr.Value) *Statement {
	t.Helper()
	st, err := Parse(src, params)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return st
}

// item is what conditions are evaluated against.
var item = attr.Item{
	"pk": sv("a"), "n": {N: ptr("5")}, "s": sv("abc"), "flag": {BOOL: ptr(true)}, "none": {NULL: ptr(true)},
	"tags": {SS: []string{"x"}}, "m": {M: attr.Item{"k": sv("v")}}, "l": {L: []attr.Value{sv("first")}},
}

func TestSelect(t *testing.T) {
	st := mustParse(t, `SELECT "pk", m.k, l[0] FROM "tbl"."byS"`)
	if st.Kind != "SELECT" || st.Table != "tbl" || st.Index != "byS" || len(st.Projection) != 3 || st.Projection[2].String() != "l[0]" || st.Where != nil {
		t.Fatalf("got %+v", st)
	}
	st = mustParse(t, `select * from tbl`)
	if st.Projection != nil || st.Table != "tbl" {
		t.Fatalf("got %+v", st)
	}
	for where, want := range map[string]bool{
		`pk = 'a'`: true, `'a' = pk`: true, `pk = 'b'`: false, `pk != 'b'`: true, `pk <> 'a'`: false,
		`n < 6`: true, `n <= 5`: true, `n > 5`: false, `n >= 5.0`: true, `n = -5`: false, `n BETWEEN 1 AND 9`: true,
		`n IN [1, 5]`: true, `n IN (1, 2)`: false, `s IN []`: false,
		`begins_with(s, 'ab')`: true, `contains(tags, 'x')`: true, `attribute_type(n, 'N')`: true,
		`size(s) = 3`: true, `missing IS MISSING`: true, `pk IS NOT MISSING`: true, `none IS NULL`: true, `n IS NOT NULL`: true,
		`flag = TRUE`: true, `flag = false`: false, `none = NULL`: true,
		`m.k = 'v'`: true, `"m"."k" = 'v'`: true, `l[0] = 'first'`: true,
		`pk = 'a' AND n = 5`: true, `pk = 'b' OR n = 5`: true, `NOT pk = 'b'`: true, `(pk = 'b' OR n = 5) AND s = 'abc'`: true,
		`m = {'k': 'v'}`: true, `l = ['first']`: true, `tags = <<'x'>>`: true, `n = ?`: true,
	} {
		st := mustParse(t, `SELECT * FROM tbl WHERE `+where, append([]attr.Value{}, paramFor(where)...)...)
		if got := st.Where.Eval(item); got != want {
			t.Errorf("%s = %v, want %v", where, got, want)
		}
	}
}

func paramFor(where string) []attr.Value {
	if strings.Contains(where, "?") {
		return []attr.Value{{N: ptr("5")}}
	}
	return nil
}

func TestInsert(t *testing.T) {
	st := mustParse(t, `INSERT INTO "tbl" VALUE {'pk': 'a', 'n': 1e2, 'b': true, 'nil': null, 'nums': <<1, 2>>, 'bins': ?, 'l': [], 'm': {}, 'q': 'it''s'}`, attr.Value{BS: [][]byte{{1}}})
	want := `{"b":{"BOOL":true},"bins":{"BS":["AQ=="]},"l":{"L":[]},"m":{"M":{}},"n":{"N":"100"},"nil":{"NULL":true},"nums":{"NS":["1","2"]},"pk":{"S":"a"},"q":{"S":"it's"}}`
	if st.Kind != "INSERT" || st.Table != "tbl" || encode(t, st.Item) != want {
		t.Fatalf("got %s %s", st.Kind, encode(t, st.Item))
	}
	st = mustParse(t, `insert into tbl value {'b': ?}`, attr.Value{B: []byte{1}})
	if encode(t, st.Item) != `{"b":{"B":"AQ=="}}` {
		t.Errorf("got %s", encode(t, st.Item))
	}
	st = mustParse(t, `INSERT INTO tbl VALUE {'s': <<?, ?>>}`, attr.Value{B: []byte{1}}, attr.Value{B: []byte{2}})
	if encode(t, st.Item) != `{"s":{"BS":["AQ==","Ag=="]}}` {
		t.Errorf("binary set = %s", encode(t, st.Item))
	}
}

func TestUpdateAndDelete(t *testing.T) {
	st := mustParse(t, `UPDATE "tbl" SET n = n + 1 SET a.b = 'x' SET c = list_append(c, [1]) - 2 SET s = set_add(s, <<'y'>>) REMOVE old REMOVE l[1] WHERE pk = 'a' RETURNING MODIFIED NEW *`)
	if st.Kind != "UPDATE" || len(st.Set) != 4 || len(st.Remove) != 2 || st.Returning != "MODIFIED NEW" || st.Where == nil {
		t.Fatalf("got %+v", st)
	}
	if v := st.Set[0].Value; v.Op != "+" || v.Args[0].Path.String() != "n" || *v.Args[1].Literal.N != "1" {
		t.Errorf("n + 1 = %+v", v)
	}
	if v := st.Set[2].Value; v.Op != "-" || v.Args[0].Func != "list_append" {
		t.Errorf("list_append - 2 = %+v", v)
	}
	if v := st.Set[1].Value; *v.Literal.S != "x" || st.Set[1].Path.String() != "a.b" {
		t.Errorf("a.b = %+v", st.Set[1])
	}
	for _, r := range []string{"ALL OLD", "ALL NEW", "MODIFIED OLD"} {
		if st := mustParse(t, `DELETE FROM tbl WHERE pk = 'a' RETURNING `+r+` *`); st.Returning != r || st.Kind != "DELETE" {
			t.Errorf("%s = %+v", r, st)
		}
	}
	if st := mustParse(t, `UPDATE tbl SET flag = TRUE SET x = if_not_exists(x, 0) WHERE pk = 'a'`); *st.Set[0].Value.Literal.BOOL != true || st.Set[1].Value.Func != "if_not_exists" {
		t.Errorf("got %+v", st.Set)
	}
}

func TestEdges(t *testing.T) {
	// The second half of an AND counts.
	if st := mustParse(t, `SELECT * FROM tbl WHERE pk = 'a' AND n = 6`); st.Where.Eval(item) {
		t.Error("pk = 'a' AND n = 6 held")
	}
	// A minus after a number is subtraction, not part of the number; after an exponent it's a sign.
	st := mustParse(t, `UPDATE tbl SET n = 5-1 SET e = 1e-3 SET f = 2E+2 REMOVE gone WHERE pk = 'a'`)
	if v := st.Set[0].Value; v.Op != "-" || *v.Args[0].Literal.N != "5" || *v.Args[1].Literal.N != "1" {
		t.Errorf("5-1 = %+v", v)
	}
	if *st.Set[1].Value.Literal.N != "0.001" || *st.Set[2].Value.Literal.N != "200" || len(st.Remove) != 1 {
		t.Errorf("exponents = %+v", st)
	}
	// Identifiers can start with any letter or an underscore.
	st = mustParse(t, `SELECT aA, zZ, Az, Za, _x FROM _t`)
	if len(st.Projection) != 5 || st.Table != "_t" {
		t.Errorf("identifiers = %+v", st)
	}
	if _, err := Parse(`UPDATE tbl SET a = 1 WHERE pk = 'a' RETURNING`, nil); err == nil || !strings.Contains(err.Error(), "unexpected end") {
		t.Errorf("RETURNING at the end: err = %v", err)
	}
}

func TestErrors(t *testing.T) {
	for src, want := range map[string]string{
		``:                                                          "unexpected end of statement",
		`MERGE INTO tbl`:                                            `unexpected token "MERGE"`,
		`SELECT * FROM tbl extra`:                                   `unexpected token "extra"`,
		`SELECT * tbl`:                                              `unexpected token "tbl"`,
		`SELECT FROM tbl`:                                           `unexpected token "tbl"`,
		`SELECT * FROM 'tbl'`:                                       `unexpected token "tbl"`,
		`SELECT * FROM "tbl`:                                        "unterminated quote",
		`SELECT * FROM tbl WHERE a = 'x`:                            "unterminated quote",
		`SELECT * FROM tbl WHERE a = #`:                             `unexpected character "#"`,
		`SELECT * FROM tbl WHERE a.`:                                "unexpected end of statement",
		`SELECT * FROM tbl WHERE a[x] = 1`:                          `unexpected token "x"`,
		`SELECT * FROM tbl WHERE a[1 = 1`:                           `unexpected token "="`,
		`SELECT * FROM tbl WHERE a[-1] = 1`:                         `unexpected token "-"`,
		`SELECT * FROM tbl WHERE a ==`:                              `unexpected token "="`,
		`SELECT * FROM tbl WHERE a`:                                 "unexpected end of statement",
		`SELECT * FROM tbl WHERE a = 1e999`:                         "Number overflow",
		`SELECT * FROM tbl WHERE a = ?`:                             "Number of parameters in request and statement don't match.",
		`SELECT * FROM tbl WHERE (a = 1`:                            "unexpected end of statement",
		`SELECT * FROM tbl WHERE NOT`:                               "unexpected end of statement",
		`SELECT * FROM tbl WHERE a = 1 AND`:                         "unexpected end of statement",
		`SELECT * FROM tbl WHERE a = 1 OR`:                          "unexpected end of statement",
		`SELECT * FROM tbl WHERE a BETWEEN 1 2`:                     `unexpected token "2"`,
		`SELECT * FROM tbl WHERE a BETWEEN AND 2`:                   `unexpected token "2"`,
		`SELECT * FROM tbl WHERE a BETWEEN 1 AND`:                   "unexpected end of statement",
		`SELECT * FROM tbl WHERE a IN 1`:                            `unexpected token "1"`,
		`SELECT * FROM tbl WHERE a IN [1`:                           "unexpected end of statement",
		`SELECT * FROM tbl WHERE a IN [1 2]`:                        `unexpected token "2"`,
		`SELECT * FROM tbl WHERE a IS`:                              "unexpected end of statement",
		`SELECT * FROM tbl WHERE 1 IS MISSING`:                      "IS needs an attribute",
		`SELECT * FROM tbl WHERE lower(a) = 'x'`:                    "unknown function lower",
		`SELECT * FROM tbl WHERE begins_with(a 'x')`:                `unexpected token "x"`,
		`SELECT * FROM tbl WHERE begins_with(1, 'x')`:               `unexpected token "1"`,
		`SELECT * FROM tbl WHERE begins_with(a, )`:                  `unexpected token ")"`,
		`SELECT * FROM tbl WHERE begins_with(a, 'x'`:                "unexpected end of statement",
		`SELECT * FROM tbl WHERE size(1) = 1`:                       `unexpected token "1"`,
		`SELECT * FROM tbl WHERE size(a = 1`:                        `unexpected token "="`,
		`SELECT * FROM tbl WHERE a = <<1, 'x'>>`:                    "must all be strings",
		`SELECT * FROM tbl WHERE a = <<>>`:                          "A set can't be empty",
		`SELECT * FROM tbl WHERE a = <<TRUE>>`:                      "must all be strings",
		`SELECT * FROM tbl WHERE a = {1: 2}`:                        `unexpected token "1"`,
		`SELECT * FROM tbl WHERE a = {'k' 2}`:                       `unexpected token "2"`,
		`SELECT * FROM tbl WHERE a = {'k': }`:                       `unexpected token "}"`,
		`SELECT * FROM tbl WHERE a = {'k': 1 'j': 2}`:               `unexpected token "j"`,
		`SELECT * FROM tbl WHERE a = [1,`:                           "unexpected end of statement",
		`INSERT tbl VALUE {}`:                                       `unexpected token "tbl"`,
		`INSERT INTO VALUE {}`:                                      `unexpected token "{"`,
		`INSERT INTO tbl {}`:                                        `unexpected token "{"`,
		`INSERT INTO tbl VALUE 'x'`:                                 "must be a map",
		`INSERT INTO tbl VALUE {'k': ?}`:                            "Number of parameters",
		`INSERT INTO tbl VALUE {'k': <<'a', ?>>}`:                   "Number of parameters",
		`UPDATE tbl WHERE pk = 'a'`:                                 `unexpected token "WHERE"`,
		`UPDATE tbl SET a = 1`:                                      "unexpected end of statement",
		`UPDATE tbl SET = 1 WHERE pk = 'a'`:                         `unexpected token "="`,
		`UPDATE tbl SET a 1 WHERE pk = 'a'`:                         `unexpected token "1"`,
		`UPDATE tbl SET a = WHERE pk = 'a'`:                         `unexpected token "pk"`,
		`UPDATE tbl SET a = 1 + WHERE pk = 'a'`:                     `unexpected token "pk"`,
		`UPDATE tbl REMOVE WHERE pk = 'a'`:                          `unexpected token "pk"`,
		`UPDATE tbl SET a = upper(a) WHERE pk = 'a'`:                "unknown function upper",
		`UPDATE tbl SET a = list_append(a) WHERE pk = 'a'`:          "list_append takes 2 arguments",
		`UPDATE tbl SET a = list_append(a [1]) WHERE pk = 'a'`:      "list_append takes 2 arguments",
		`UPDATE tbl SET a = list_append(, [1]) WHERE pk = 'a'`:      `unexpected token ","`,
		`UPDATE tbl SET a = 1 WHERE pk = 'a' RETURNING ALL`:         `unexpected token "ALL"`,
		`UPDATE tbl SET a = 1 WHERE pk = 'a' RETURNING SOME *`:      `unexpected token "SOME"`,
		`UPDATE tbl SET a = 1 WHERE pk = 'a' RETURNING ALL NEW`:     "unexpected end of statement",
		`DELETE tbl WHERE pk = 'a'`:                                 `unexpected token "tbl"`,
		`DELETE FROM WHERE pk = 'a'`:                                `unexpected token "pk"`,
		`SELECT a, 1 FROM tbl`:                                      `unexpected token "1"`,
		`INSERT INTO 1 VALUE {}`:                                    `unexpected token "1"`,
		`UPDATE 1 SET a = 1 WHERE pk = 'a'`:                         `unexpected token "1"`,
		`UPDATE tbl REMOVE 1 WHERE pk = 'a'`:                        `unexpected token "1"`,
		`DELETE FROM 1 WHERE pk = 'a'`:                              `unexpected token "1"`,
		`UPDATE tbl SET a = 1 + ) WHERE pk = 'a'`:                   `unexpected token ")"`,
		`UPDATE tbl SET a = list_append(a, [1] [2]) WHERE pk = 'a'`: `unexpected token "["`,
		`SELECT * FROM tbl WHERE (a)`:                               `unexpected token ")"`,
		`SELECT * FROM tbl WHERE a BETWEEN ) AND 2`:                 `unexpected token ")"`,
		`DELETE FROM tbl`:                                           "unexpected end of statement",
	} {
		_, err := Parse(src, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", src, err, want)
		}
	}
	if _, err := Parse(`SELECT * FROM tbl`, []attr.Value{sv("extra")}); err == nil || !strings.Contains(err.Error(), "don't match") {
		t.Errorf("extra parameter: err = %v", err)
	}
}

func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		`SELECT a, b.c[1] FROM "t"."i" WHERE a = ? AND (b BETWEEN 1 AND 2 OR c IN [1, 'x']) AND d IS NOT MISSING`,
		`INSERT INTO t VALUE {'a': <<1, 2>>, 'b': [{'c': NULL}], 'd': ?}`,
		`UPDATE t SET a = list_append(a, [1]) + 1 REMOVE b WHERE pk = 'x' RETURNING ALL OLD *`,
		`DELETE FROM t WHERE pk = 'x' AND begins_with(s, 'a')`, ``, `'`, `<<`, `SELECT * FROM t WHERE size(a) > -1e5`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, src string) {
		if st, err := Parse(src, []attr.Value{sv("p")}); err == nil && st.Where != nil {
			st.Where.Eval(item)
		}
	})
}
