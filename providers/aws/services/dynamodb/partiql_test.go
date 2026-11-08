package dynamodb

import (
	"encoding/json"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

func (e *env) exec(t testing.TB, stmt string, extra ...string) (*gen.ExecuteStatementOutput, error) {
	t.Helper()
	in := decode[gen.ExecuteStatementInput](t, `{"Statement":`+quote(stmt)+strings.Join(extra, "")+`}`)
	return e.s.ExecuteStatement(e.ctx, in)
}

func quote(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func TestPartiQLSelect(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 6)
	out, err := e.exec(t, `SELECT sk FROM tbl WHERE pk = 'a' AND even = TRUE`)
	if err != nil || sortKeys(t, out.Items) != "2,4,6" || len(out.Items[0]) != 1 || out.NextToken != "" {
		t.Fatalf("query = %s, %v", encode(t, out), err)
	}
	// Without the partition key it scans, and the reversed comparison still names the key.
	scan, err := e.exec(t, `SELECT * FROM tbl WHERE sk = 1`)
	if err != nil || len(scan.Items) != 2 {
		t.Fatalf("scan = %s, %v", encode(t, scan), err)
	}
	if one, err := e.exec(t, `SELECT * FROM tbl WHERE 'b' = pk AND sk = ?`, `,"Parameters":[{"N":"3"}]`); err != nil || len(one.Items) != 1 || *one.Items[0]["pk"].S != "b" {
		t.Fatalf("reversed key = %s, %v", encode(t, one), err)
	}
	// Pages resume from NextToken, through a partition and across a scan.
	for _, where := range []string{`WHERE pk = 'a'`, ``} {
		seen, token := 0, ""
		for range 20 {
			extra := `,"Limit":4`
			if token != "" {
				extra += `,"NextToken":` + quote(token)
			}
			page, err := e.exec(t, `SELECT * FROM tbl `+where, extra)
			if err != nil {
				t.Fatal(err)
			}
			seen += len(page.Items)
			if page.NextToken == "" {
				break
			}
			if page.LastEvaluatedKey == nil {
				t.Fatal("NextToken without LastEvaluatedKey")
			}
			token = page.NextToken
		}
		if want := map[string]int{"WHERE pk = 'a'": 6, "": 12}[where]; seen != want {
			t.Errorf("%q: saw %d items, want %d", where, seen, want)
		}
	}
	// A key of the wrong type matches nothing, so it falls back to a scan that finds nothing.
	if none, err := e.exec(t, `SELECT * FROM tbl WHERE pk = 1`, `,"ReturnConsumedCapacity":"TOTAL","ConsistentRead":true`); err != nil || len(none.Items) != 0 || none.ConsumedCapacity == nil {
		t.Fatalf("wrong key type = %s, %v", encode(t, none), err)
	}
}

func TestPartiQLSelectOnAnIndex(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	out, err := e.exec(t, `SELECT * FROM orders."byStatus" WHERE status = 'open'`)
	if err != nil || len(out.Items) != 4 || out.Items[0]["note"].S != nil {
		t.Fatalf("index = %s, %v", encode(t, out), err)
	}
	_, err = e.exec(t, `SELECT * FROM orders."byStatus" WHERE status = 'open'`, `,"ConsistentRead":true`)
	wantError(t, err, validationError, "Consistent reads are not supported on global secondary indexes")
	_, err = e.exec(t, `SELECT * FROM orders."nope"`)
	wantError(t, err, validationError, "does not have the specified index: nope")
}

func TestPartiQLSelectValidation(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 1)
	_, err := e.s.ExecuteStatement(e.ctx, &gen.ExecuteStatementInput{Statement: "SELECT * FROM tbl", Limit: ptr(int32(-1))})
	wantError(t, err, validationError, "'-1' at 'limit'")
	for _, tc := range []struct{ stmt, extra, typ, want string }{
		{`SELECT * FROM`, ``, validationError, "Statement wasn't well formed"},
		{`SELECT * FROM tbl WHERE a = ?`, `,"Parameters":[{"N":"x"}]`, validationError, "cannot be converted into a number"},
		{`SELECT * FROM missing`, ``, "ResourceNotFoundException", "not found"},
		{`SELECT * FROM tbl`, `,"Limit":0`, validationError, "'0' at 'limit'"},
		{`SELECT * FROM tbl`, `,"NextToken":"%%%"`, validationError, "Invalid NextToken"},
		{`SELECT * FROM tbl`, `,"NextToken":"bm90IGpzb24"`, validationError, "Invalid NextToken"},
		{`SELECT * FROM tbl`, `,"NextToken":"eyJwayI6eyJTIjoiYSJ9fQ"`, validationError, "The provided starting key is invalid"},
		{`SELECT * FROM tbl`, `,"ReturnConsumedCapacity":"ALL"`, validationError, "returnConsumedCapacity"},
	} {
		_, err := e.exec(t, tc.stmt, tc.extra)
		wantError(t, err, tc.typ, tc.want)
	}
}

func TestPartiQLWrites(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	out, err := e.exec(t, `INSERT INTO tbl VALUE {'pk': 'a', 'n': 1, 'tags': <<'x', 'y'>>, 'l': [1]}`, `,"ReturnConsumedCapacity":"TOTAL"`)
	if err != nil || out.ConsumedCapacity == nil || out.Items != nil {
		t.Fatalf("INSERT = %s, %v", encode(t, out), err)
	}
	_, err = e.exec(t, `INSERT INTO tbl VALUE {'pk': 'a'}`)
	wantError(t, err, "DuplicateItemException", "Duplicate primary key exists in table")

	out, err = e.exec(t, `UPDATE tbl SET n = n + 1 SET tags = set_add(tags, <<'z'>>) SET l = list_append(l, [2]) REMOVE gone WHERE pk = 'a' RETURNING ALL NEW *`)
	if err != nil || encode(t, out.Items) != `[{"l":{"L":[{"N":"1"},{"N":"2"}]},"n":{"N":"2"},"pk":{"S":"a"},"tags":{"SS":["x","y","z"]}}]` {
		t.Fatalf("UPDATE = %s, %v", encode(t, out), err)
	}
	out, err = e.exec(t, `UPDATE tbl SET tags = set_delete(tags, <<'x'>>) WHERE pk = 'a' RETURNING MODIFIED OLD *`)
	if err != nil || encode(t, out.Items) != `[{"tags":{"SS":["x","y","z"]}}]` {
		t.Fatalf("MODIFIED OLD = %s, %v", encode(t, out), err)
	}
	out, err = e.exec(t, `UPDATE tbl SET tags = set_delete(tags, <<'y'>>) WHERE pk = 'a' RETURNING MODIFIED NEW *`)
	if err != nil || encode(t, out.Items) != `[{"tags":{"SS":["z"]}}]` {
		t.Fatalf("MODIFIED NEW = %s, %v", encode(t, out), err)
	}
	out, err = e.exec(t, `UPDATE tbl SET fresh = 1 WHERE pk = 'a' RETURNING MODIFIED OLD *`)
	if err != nil || out.Items != nil {
		t.Fatalf("MODIFIED OLD of a new attribute = %s, %v", encode(t, out), err)
	}
	// An UPDATE or DELETE whose extra condition fails, or whose item is missing, fails its check.
	_, err = e.exec(t, `UPDATE tbl SET n = 9 WHERE pk = 'a' AND n = 100`, `,"ReturnValuesOnConditionCheckFailure":"ALL_OLD"`)
	wantError(t, err, "ConditionalCheckFailedException", "conditional request failed")
	_, err = e.exec(t, `DELETE FROM tbl WHERE pk = 'missing'`)
	wantError(t, err, "ConditionalCheckFailedException", "conditional request failed")
	out, err = e.exec(t, `DELETE FROM tbl WHERE pk = 'a' RETURNING ALL OLD *`)
	if err != nil || len(out.Items) != 1 {
		t.Fatalf("DELETE = %s, %v", encode(t, out), err)
	}
	if got := e.get(t, "tbl", `{"pk":{"S":"a"}}`); got != "null" {
		t.Errorf("after DELETE = %s", got)
	}
}

func TestPartiQLWriteValidation(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "N")
	e.put(t, "tbl", `{"pk":{"S":"a"},"sk":{"N":"1"},"s":{"SS":["x"]}}`)
	for _, tc := range []struct{ stmt, extra, typ, want string }{
		{`INSERT INTO missing VALUE {'pk': 'a'}`, ``, "ResourceNotFoundException", "not found"},
		{`INSERT INTO tbl VALUE {'pk': 'a'}`, ``, validationError, "Missing the key sk"},
		{`INSERT INTO tbl VALUE {'pk': 'a', 'sk': 1}`, `,"ReturnValuesOnConditionCheckFailure":"SOME"`, validationError, "returnValuesOnConditionCheckFailure"},
		{`INSERT INTO tbl VALUE {'pk': 'a', 'sk': 1}`, `,"ReturnConsumedCapacity":"ALL"`, validationError, "returnConsumedCapacity"},
		{`UPDATE tbl SET x = 1 WHERE pk = 'a'`, ``, validationError, "mandatory equality on all key attributes"},
		{`DELETE FROM tbl WHERE pk = 'a' OR sk = 1`, ``, validationError, "mandatory equality on all key attributes"},
		{`DELETE FROM tbl WHERE pk = 'a' AND sk = 'x'`, ``, validationError, "does not match the schema"},
		{`UPDATE tbl SET pk = 'b' WHERE pk = 'a' AND sk = 1`, ``, validationError, "Cannot update attribute pk"},
		{`UPDATE tbl SET s = set_add(other, <<'y'>>) WHERE pk = 'a' AND sk = 1`, ``, validationError, "set_add must change the attribute it's assigned to"},
		{`UPDATE tbl SET s = set_add(s, t) WHERE pk = 'a' AND sk = 1`, ``, validationError, "set_add must change the attribute it's assigned to"},
		{`UPDATE tbl SET s = set_delete(1, <<'y'>>) WHERE pk = 'a' AND sk = 1`, ``, validationError, "set_delete must change the attribute it's assigned to"},
		{`UPDATE tbl SET x = if_not_exists(1, 2) WHERE pk = 'a' AND sk = 1`, ``, validationError, "Invalid UpdateExpression"},
		{`UPDATE tbl SET x = 1 SET x = 2 WHERE pk = 'a' AND sk = 1`, ``, validationError, "Two document paths overlap"},
		{`UPDATE missing SET x = 1 WHERE pk = 'a'`, ``, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.exec(t, tc.stmt, tc.extra)
		wantError(t, err, tc.typ, tc.want)
	}
	// A path with a list index and nested names is written out for the update parser.
	e.put(t, "tbl", `{"pk":{"S":"b"},"sk":{"N":"1"},"m":{"M":{"l":{"L":[{"S":"x"}]}}}}`)
	out, err := e.exec(t, `UPDATE tbl SET m.l[0] = 'y' WHERE pk = 'b' AND sk = 1 RETURNING ALL NEW *`)
	if err != nil || encode(t, out.Items[0]["m"]) != `{"M":{"l":{"L":[{"S":"y"}]}}}` {
		t.Fatalf("nested update = %s, %v", encode(t, out), err)
	}
}

func TestPartiQLKeyEqualities(t *testing.T) {
	st, err := parseStatement(`SELECT * FROM t WHERE a = 1 AND 2 = b AND c.d = 3 AND e > 4 AND f = g AND (h = 5 OR i = 6)`, nil)
	if err != nil {
		t.Fatal(err)
	}
	eq := map[string]attr.Value{}
	keyEqualities(st.Where, eq)
	if encode(t, eq) != `{"a":{"N":"1"},"b":{"N":"2"}}` {
		t.Errorf("equalities = %s", encode(t, eq))
	}
}

func (e *env) batchExec(t testing.TB, statements string, extra ...string) (*gen.BatchExecuteStatementOutput, error) {
	t.Helper()
	return e.s.BatchExecuteStatement(e.ctx, decode[gen.BatchExecuteStatementInput](t, `{"Statements":[`+statements+`]`+strings.Join(extra, "")+`}`))
}

func stmt(s string, extra ...string) string {
	return `{"Statement":` + quote(s) + strings.Join(extra, "") + `}`
}

func TestBatchExecuteStatement(t *testing.T) {
	e := newEnv(t)
	_, err := e.s.BatchExecuteStatement(e.ctx, &gen.BatchExecuteStatementInput{})
	wantError(t, err, validationError, "at 'statements'")
	e.orders(t)
	e.createTable(t, "tbl", "S", "")
	e.put(t, "tbl", `{"pk":{"S":"a"},"n":{"N":"1"}}`)
	reads, err := e.batchExec(t, strings.Join([]string{
		stmt(`SELECT n FROM tbl WHERE pk = 'a'`, `,"ConsistentRead":true`),
		stmt(`SELECT * FROM tbl WHERE pk = 'missing'`),
		stmt(`SELECT * FROM tbl WHERE n = 1`),
		stmt(`SELECT * FROM orders."byStatus" WHERE status = 'open'`),
	}, ","), `,"ReturnConsumedCapacity":"TOTAL"`)
	if err != nil {
		t.Fatal(err)
	}
	r := reads.Responses
	if encode(t, r[0]) != `{"Item":{"n":{"N":"1"}},"TableName":"tbl"}` || encode(t, r[1]) != `{"TableName":"tbl"}` ||
		r[2].Error.Code != "Validation" || !strings.Contains(r[2].Error.Message, "mandatory equality") ||
		!strings.Contains(r[3].Error.Message, "can't use an index") || len(reads.ConsumedCapacity) != 1 {
		t.Fatalf("reads = %s", encode(t, reads))
	}
	writes, err := e.batchExec(t, strings.Join([]string{
		stmt(`INSERT INTO tbl VALUE {'pk': 'b'}`),
		stmt(`INSERT INTO tbl VALUE {'pk': 'a'}`),
		stmt(`UPDATE tbl SET n = 2 WHERE pk = 'a' AND n = 9`, `,"ReturnValuesOnConditionCheckFailure":"ALL_OLD"`),
		stmt(`DELETE FROM missing WHERE pk = 'a'`),
	}, ","))
	if err != nil {
		t.Fatal(err)
	}
	r = writes.Responses
	if r[0].Error != nil || r[1].Error.Code != "DuplicateItem" || r[2].Error.Code != "ConditionalCheckFailed" ||
		encode(t, r[2].Error.Item) != `{"n":{"N":"1"},"pk":{"S":"a"}}` || r[3].Error.Code != "ResourceNotFound" {
		t.Fatalf("writes = %s", encode(t, writes))
	}
	many := strings.TrimSuffix(strings.Repeat(stmt(`SELECT * FROM tbl WHERE pk = 'a'`)+",", 26), ",")
	for _, tc := range []struct{ in, extra, want string }{
		{``, ``, "at 'statements'"},
		{many, ``, "at 'statements'"},
		{stmt(`SELECT`), ``, "Statement wasn't well formed"},
		{stmt(`SELECT * FROM tbl WHERE pk = 'a'`) + "," + stmt(`DELETE FROM tbl WHERE pk = 'a'`), ``, "all be reads or all be writes"},
		{stmt(`SELECT * FROM tbl WHERE pk = 'a'`), `,"ReturnConsumedCapacity":"ALL"`, "returnConsumedCapacity"},
	} {
		_, err := e.batchExec(t, tc.in, tc.extra)
		wantError(t, err, validationError, tc.want)
	}
	// A failure that isn't the API's own is reported without its details.
	e.sabotage(t, `DROP TABLE items`)
	broken, err := e.batchExec(t, stmt(`SELECT * FROM tbl WHERE pk = 'a'`))
	if err != nil || broken.Responses[0].Error.Code != "InternalServerError" {
		t.Fatalf("internal error = %s, %v", encode(t, broken), err)
	}
}

func (e *env) transactExec(t testing.TB, statements string, extra ...string) (*gen.ExecuteTransactionOutput, error) {
	t.Helper()
	return e.s.ExecuteTransaction(e.ctx, decode[gen.ExecuteTransactionInput](t, `{"TransactStatements":[`+statements+`]`+strings.Join(extra, "")+`}`))
}

func TestExecuteTransaction(t *testing.T) {
	e := newEnv(t)
	_, err := e.s.ExecuteTransaction(e.ctx, &gen.ExecuteTransactionInput{})
	wantError(t, err, validationError, "at 'transactStatements'")
	e.createTable(t, "tbl", "S", "")
	e.put(t, "tbl", `{"pk":{"S":"a"},"n":{"N":"1"}}`)
	if _, err := e.transactExec(t, stmt(`INSERT INTO tbl VALUE {'pk': 'b'}`)+","+stmt(`UPDATE tbl SET n = n + 1 WHERE pk = 'a'`), `,"ClientRequestToken":"tok","ReturnConsumedCapacity":"TOTAL"`); err != nil {
		t.Fatal(err)
	}
	// The same token again is a retry, so nothing changes twice.
	if _, err := e.transactExec(t, stmt(`INSERT INTO tbl VALUE {'pk': 'b'}`)+","+stmt(`UPDATE tbl SET n = n + 1 WHERE pk = 'a'`), `,"ClientRequestToken":"tok"`); err != nil {
		t.Fatal(err)
	}
	if got := e.get(t, "tbl", `{"pk":{"S":"a"}}`); got != `{"n":{"N":"2"},"pk":{"S":"a"}}` {
		t.Errorf("after the retry = %s", got)
	}
	_, err = e.transactExec(t, stmt(`INSERT INTO tbl VALUE {'pk': 'c'}`)+","+stmt(`DELETE FROM tbl WHERE pk = 'missing'`))
	wantError(t, err, "TransactionCanceledException", "[None, ConditionalCheckFailed]")
	if e.get(t, "tbl", `{"pk":{"S":"c"}}`) != "null" {
		t.Error("a cancelled transaction wrote c")
	}
	reads, err := e.transactExec(t, stmt(`SELECT n FROM tbl WHERE pk = 'a'`)+","+stmt(`SELECT * FROM tbl WHERE pk = 'missing'`), `,"ReturnConsumedCapacity":"TOTAL"`)
	if err != nil || encode(t, reads.Responses) != `[{"Item":{"n":{"N":"2"}}},{}]` || *reads.ConsumedCapacity[0].CapacityUnits != 4 {
		t.Fatalf("reads = %s, %v", encode(t, reads), err)
	}
	many := strings.TrimSuffix(strings.Repeat(stmt(`SELECT * FROM tbl WHERE pk = 'a'`)+",", 101), ",")
	for _, tc := range []struct{ in, extra, typ, want string }{
		{``, ``, validationError, "at 'transactStatements'"},
		{many, ``, validationError, "at 'transactStatements'"},
		{stmt(`DELETE`), ``, validationError, "Statement wasn't well formed"},
		{stmt(`SELECT * FROM tbl WHERE pk = 'a'`) + "," + stmt(`DELETE FROM tbl WHERE pk = 'a'`), ``, validationError, "all be reads or all be writes"},
		{stmt(`SELECT * FROM tbl WHERE pk = 'a'`), `,"ReturnConsumedCapacity":"ALL"`, validationError, "returnConsumedCapacity"},
		{stmt(`SELECT * FROM tbl WHERE pk = 'a'`) + "," + stmt(`SELECT n FROM tbl WHERE pk = 'a'`), ``, validationError, "multiple operations on one item"},
		{stmt(`DELETE FROM tbl WHERE pk = 'a'`) + "," + stmt(`UPDATE tbl SET n = 1 WHERE pk = 'a'`), ``, validationError, "multiple operations on one item"},
		{stmt(`SELECT * FROM tbl WHERE n = 1`), ``, validationError, "mandatory equality"},
		{stmt(`DELETE FROM missing WHERE pk = 'a'`), ``, "ResourceNotFoundException", "not found"},
		{stmt(`SELECT * FROM missing WHERE pk = 'a'`), ``, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.transactExec(t, tc.in, tc.extra)
		wantError(t, err, tc.typ, tc.want)
	}
	_, err = e.transactExec(t, stmt(`INSERT INTO tbl VALUE {'pk': 'z'}`), `,"ClientRequestToken":"tok"`)
	wantError(t, err, "IdempotentParameterMismatchException", "non-identical request")
	e.sabotage(t, `DROP TABLE items`)
	_, err = e.transactExec(t, stmt(`SELECT * FROM tbl WHERE pk = 'a'`))
	wantInternal(t, err)
	_, err = e.transactExec(t, stmt(`DELETE FROM tbl WHERE pk = 'a'`))
	wantInternal(t, err)
}

func TestPartiQLWriteFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	e.sabotage(t, `CREATE TRIGGER broken BEFORE INSERT ON items BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.exec(t, `INSERT INTO tbl VALUE {'pk': 'a'}`)
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE items`)
	_, err = e.exec(t, `SELECT * FROM tbl`)
	wantInternal(t, err)
}
