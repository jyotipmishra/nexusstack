package dynamodb

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

func (e *env) transact(t testing.TB, items string, extra ...string) (*gen.TransactWriteItemsOutput, error) {
	t.Helper()
	return e.s.TransactWriteItems(e.ctx, decode[gen.TransactWriteItemsInput](t, `{"TransactItems":[`+items+`]`+strings.Join(extra, "")+`}`))
}

func TestTransactWriteItems(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "accounts", "S", "")
	e.createTable(t, "ledger", "S", "")
	e.put(t, "accounts", `{"pk":{"S":"alice"},"balance":{"N":"100"}}`)
	e.put(t, "accounts", `{"pk":{"S":"bob"},"balance":{"N":"0"}}`)
	e.put(t, "ledger", `{"pk":{"S":"stale"}}`)
	out, err := e.transact(t, `
		{"Update":{"TableName":"accounts","Key":{"pk":{"S":"alice"}},"UpdateExpression":"SET balance = balance - :amt","ConditionExpression":"balance >= :amt","ExpressionAttributeValues":{":amt":{"N":"30"}}}},
		{"Update":{"TableName":"accounts","Key":{"pk":{"S":"bob"}},"UpdateExpression":"SET balance = balance + :amt","ExpressionAttributeValues":{":amt":{"N":"30"}}}},
		{"Put":{"TableName":"ledger","Item":{"pk":{"S":"t1"},"amount":{"N":"30"}},"ConditionExpression":"attribute_not_exists(pk)"}},
		{"Delete":{"TableName":"ledger","Key":{"pk":{"S":"stale"}}}}`, `,"ReturnConsumedCapacity":"TOTAL"`)
	if err != nil {
		t.Fatal(err)
	}
	if got := encode(t, out); got != `{"ConsumedCapacity":[{"CapacityUnits":4,"TableName":"accounts","WriteCapacityUnits":4},{"CapacityUnits":4,"TableName":"ledger","WriteCapacityUnits":4}]}` {
		t.Errorf("consumed = %s", got)
	}
	if e.get(t, "accounts", `{"pk":{"S":"alice"}}`) != `{"balance":{"N":"70"},"pk":{"S":"alice"}}` || e.get(t, "accounts", `{"pk":{"S":"bob"}}`) != `{"balance":{"N":"30"},"pk":{"S":"bob"}}` ||
		e.get(t, "ledger", `{"pk":{"S":"stale"}}`) != "null" || e.get(t, "ledger", `{"pk":{"S":"t1"}}`) == "null" {
		t.Error("the transaction wasn't applied")
	}
}

func cancellation(t *testing.T, err error) string {
	t.Helper()
	var e *awserr.Error
	if !errors.As(err, &e) || !strings.HasSuffix(e.Type, "TransactionCanceledException") {
		t.Fatalf("err = %v, want a cancelled transaction", err)
	}
	return e.Message + " " + encode(t, e.Fields)
}

func TestTransactionsAreAllOrNothing(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "accounts", "S", "")
	e.put(t, "accounts", `{"pk":{"S":"alice"},"balance":{"N":"10"}}`)
	e.put(t, "accounts", `{"pk":{"S":"bob"},"balance":{"N":"0"},"word":{"S":"w"}}`)
	_, err := e.transact(t, `
		{"Update":{"TableName":"accounts","Key":{"pk":{"S":"bob"}},"UpdateExpression":"SET balance = balance + :amt","ExpressionAttributeValues":{":amt":{"N":"30"}}}},
		{"ConditionCheck":{"TableName":"accounts","Key":{"pk":{"S":"alice"}},"ConditionExpression":"balance >= :amt","ExpressionAttributeValues":{":amt":{"N":"30"}},"ReturnValuesOnConditionCheckFailure":"ALL_OLD"}},
		{"Put":{"TableName":"accounts","Item":{"pk":{"S":"carol"}},"ConditionExpression":"attribute_exists(pk)"}}`)
	want := `Transaction cancelled, please refer cancellation reasons for specific reasons [None, ConditionalCheckFailed, ConditionalCheckFailed] {"CancellationReasons":[{"Code":"None"},{"Code":"ConditionalCheckFailed","Item":{"balance":{"N":"10"},"pk":{"S":"alice"}},"Message":"The conditional request failed"},{"Code":"ConditionalCheckFailed","Message":"The conditional request failed"}]}`
	if got := cancellation(t, err); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := e.get(t, "accounts", `{"pk":{"S":"bob"}}`); !strings.Contains(got, `"balance":{"N":"0"}`) {
		t.Errorf("bob = %s, the first write leaked", got)
	}
	// An update that can't apply cancels the transaction with a validation reason.
	_, err = e.transact(t, `
		{"Put":{"TableName":"accounts","Item":{"pk":{"S":"dave"}}}},
		{"Update":{"TableName":"accounts","Key":{"pk":{"S":"bob"}},"UpdateExpression":"SET balance = word + :amt","ExpressionAttributeValues":{":amt":{"N":"1"}}}}`)
	if got := cancellation(t, err); !strings.Contains(got, `[None, ValidationError]`) || !strings.Contains(got, `"Code":"ValidationError","Message":"An operand in the update expression has an incorrect data type"`) {
		t.Errorf("got %s", got)
	}
	if e.get(t, "accounts", `{"pk":{"S":"dave"}}`) != "null" {
		t.Error("dave was written by a cancelled transaction")
	}
	// A condition check that holds changes nothing.
	if _, err := e.transact(t, `{"ConditionCheck":{"TableName":"accounts","Key":{"pk":{"S":"alice"}},"ConditionExpression":"attribute_exists(pk)"}}`); err != nil {
		t.Fatal(err)
	}
}

func TestTransactionTokensMakeRetriesSafe(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "counters", "S", "")
	add := `{"Update":{"TableName":"counters","Key":{"pk":{"S":"c"}},"UpdateExpression":"ADD n :one","ExpressionAttributeValues":{":one":{"N":"1"}}}}`
	for range 2 {
		if _, err := e.transact(t, add, `,"ClientRequestToken":"tok"`); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.get(t, "counters", `{"pk":{"S":"c"}}`); got != `{"n":{"N":"1"},"pk":{"S":"c"}}` {
		t.Errorf("after a retry = %s", got)
	}
	_, err := e.transact(t, strings.Replace(add, `"N":"1"`, `"N":"2"`, 1), `,"ClientRequestToken":"tok"`)
	wantError(t, err, "IdempotentParameterMismatchException", "non-identical request")
	// The token expires after 10 minutes, and other accounts have their own.
	e.s.clock.(*clock.Fake).Advance(10 * time.Minute)
	if _, err := e.transact(t, add, `,"ClientRequestToken":"tok"`); err != nil {
		t.Fatal(err)
	}
	if got := e.get(t, "counters", `{"pk":{"S":"c"}}`); got != `{"n":{"N":"2"},"pk":{"S":"c"}}` {
		t.Errorf("after the token expired = %s", got)
	}
}

func TestTransactionsCostTwiceAndAllowAHundredItems(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	// About 5 KB: 5 write units, and 2 read units when read consistently.
	big := strings.Repeat("x", 5000)
	out, err := e.transact(t, `{"Put":{"TableName":"tbl","Item":{"pk":{"S":"big"},"v":{"S":"`+big+`"}}}}`, `,"ReturnConsumedCapacity":"TOTAL"`)
	if err != nil || *out.ConsumedCapacity[0].CapacityUnits != 10 {
		t.Fatalf("write = %s, %v", encode(t, out), err)
	}
	read, err := e.s.TransactGetItems(e.ctx, decode[gen.TransactGetItemsInput](t, `{"TransactItems":[{"Get":{"TableName":"tbl","Key":{"pk":{"S":"big"}}}}],"ReturnConsumedCapacity":"TOTAL"}`))
	if err != nil || *read.ConsumedCapacity[0].CapacityUnits != 4 {
		t.Fatalf("read = %s, %v", encode(t, read), err)
	}
	var items []string
	for i := range maxTransactItems {
		items = append(items, `{"Put":{"TableName":"tbl","Item":{"pk":{"S":"k`+strings.Repeat("x", i)+`"}}}}`)
	}
	if _, err := e.transact(t, strings.Join(items, ",")); err != nil {
		t.Fatalf("100 items: %v", err)
	}
}

func TestTransactWriteItemsValidation(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	put := `{"Put":{"TableName":"tbl","Item":{"pk":{"S":"a"}}}}`
	many := strings.Repeat(put+",", 100) + put
	for _, tc := range []struct{ in, typ, want string }{
		{``, validationError, "at 'transactItems'"},
		{many, validationError, "at 'transactItems'"},
		{`{}`, validationError, "can only contain one of Check, Put, Update or Delete"},
		{`{"Put":{"TableName":"tbl","Item":{"pk":{"S":"a"}}},"Delete":{"TableName":"tbl","Key":{"pk":{"S":"a"}}}}`, validationError, "can only contain one of"},
		{put + `,{"Delete":{"TableName":"tbl","Key":{"pk":{"S":"a"}}}}`, validationError, "multiple operations on one item"},
		{`{"ConditionCheck":{"TableName":"tbl","Key":{"pk":{"S":"a"}}}}`, validationError, "ConditionExpression of a ConditionCheck must be specified"},
		{`{"Put":{"TableName":"tbl","Item":{"pk":{"S":"a"}},"ReturnValuesOnConditionCheckFailure":"SOME"}}`, validationError, "returnValuesOnConditionCheckFailure"},
		{`{"Put":{"TableName":"missing","Item":{"pk":{"S":"a"}}}}`, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.transact(t, tc.in)
		wantError(t, err, tc.typ, tc.want)
	}
	_, err := e.s.TransactWriteItems(e.ctx, decode[gen.TransactWriteItemsInput](t, `{"TransactItems":[`+put+`],"ReturnConsumedCapacity":"ALL"}`))
	wantError(t, err, validationError, "returnConsumedCapacity")
}

func TestTransactGetItems(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	e.put(t, "tbl", `{"pk":{"S":"a"},"v":{"S":"x"},"w":{"S":"y"}}`)
	out, err := e.s.TransactGetItems(e.ctx, decode[gen.TransactGetItemsInput](t, `{"TransactItems":[
		{"Get":{"TableName":"tbl","Key":{"pk":{"S":"a"}},"ProjectionExpression":"v"}},
		{"Get":{"TableName":"tbl","Key":{"pk":{"S":"missing"}}}}],"ReturnConsumedCapacity":"TOTAL"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := encode(t, out); got != `{"ConsumedCapacity":[{"CapacityUnits":4,"ReadCapacityUnits":4,"TableName":"tbl"}],"Responses":[{"Item":{"v":{"S":"x"}}},{}]}` {
		t.Errorf("TransactGetItems = %s", got)
	}
	get := `{"Get":{"TableName":"tbl","Key":{"pk":{"S":"a"}}}}`
	for _, tc := range []struct{ in, typ, want string }{
		{`[]`, validationError, "at 'transactItems'"},
		{`[{}]`, validationError, "'transactItems.member.get'"},
		{`[` + get + `,` + get + `]`, validationError, "multiple operations on one item"},
		{`[{"Get":{"TableName":"missing","Key":{"pk":{"S":"a"}}}}]`, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.s.TransactGetItems(e.ctx, decode[gen.TransactGetItemsInput](t, `{"TransactItems":`+tc.in+`}`))
		wantError(t, err, tc.typ, tc.want)
	}
	_, err = e.s.TransactGetItems(e.ctx, decode[gen.TransactGetItemsInput](t, `{"TransactItems":[`+get+`],"ReturnConsumedCapacity":"ALL"}`))
	wantError(t, err, validationError, "returnConsumedCapacity")
}

func TestTransactDatabaseFailuresAreReported(t *testing.T) {
	put := `{"Put":{"TableName":"tbl","Item":{"pk":{"S":"a"}}}}`
	for name, sabotage := range map[string]string{
		"token cleanup": `DROP TABLE transaction_tokens`,
		"token lookup":  `DROP TABLE transaction_tokens; CREATE TABLE transaction_tokens (created_at)`,
		"token insert":  `CREATE TRIGGER broken BEFORE INSERT ON transaction_tokens BEGIN SELECT RAISE(ABORT, 'broken'); END`,
		"item write":    `CREATE TRIGGER broken BEFORE INSERT ON items BEGIN SELECT RAISE(ABORT, 'broken'); END`,
		"item read":     `DROP TABLE items`,
	} {
		e := newEnv(t)
		e.createTable(t, "tbl", "S", "")
		e.sabotage(t, sabotage)
		_, err := e.transact(t, put, `,"ClientRequestToken":"tok"`)
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		wantInternal(t, err)
		if name == "item read" {
			_, err := e.s.TransactGetItems(e.ctx, decode[gen.TransactGetItemsInput](t, `{"TransactItems":[{"Get":{"TableName":"tbl","Key":{"pk":{"S":"a"}}}}]}`))
			wantInternal(t, err)
		}
	}
}
