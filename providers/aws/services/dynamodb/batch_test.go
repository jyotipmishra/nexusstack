package dynamodb

import (
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

func TestBatchWriteItem(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "one", "S", "")
	e.createTable(t, "two", "S", "N")
	e.put(t, "one", `{"pk":{"S":"old"}}`)
	out, err := e.s.BatchWriteItem(e.ctx, decode[gen.BatchWriteItemInput](t, `{"RequestItems":{
		"two":[{"PutRequest":{"Item":{"pk":{"S":"a"},"sk":{"N":"1"}}}},{"PutRequest":{"Item":{"pk":{"S":"a"},"sk":{"N":"2"}}}}],
		"one":[{"PutRequest":{"Item":{"pk":{"S":"new"}}}},{"DeleteRequest":{"Key":{"pk":{"S":"old"}}}}]},
		"ReturnConsumedCapacity":"TOTAL"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := encode(t, out); got != `{"ConsumedCapacity":[{"CapacityUnits":2,"TableName":"one","WriteCapacityUnits":2},{"CapacityUnits":2,"TableName":"two","WriteCapacityUnits":2}]}` {
		t.Errorf("BatchWriteItem = %s", got)
	}
	if e.get(t, "one", `{"pk":{"S":"old"}}`) != "null" || e.get(t, "one", `{"pk":{"S":"new"}}`) == "null" || e.get(t, "two", `{"pk":{"S":"a"},"sk":{"N":"2"}}`) == "null" {
		t.Error("the batch wasn't applied")
	}
	if out, err := e.s.BatchWriteItem(e.ctx, decode[gen.BatchWriteItemInput](t, `{"RequestItems":{"one":[{"DeleteRequest":{"Key":{"pk":{"S":"new"}}}}]}}`)); err != nil || encode(t, out) != `{}` {
		t.Errorf("without capacity = %s, %v", encode(t, out), err)
	}
}

func TestBatchWriteItemValidation(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "one", "S", "")
	puts := func(n int) string {
		var out []string
		for i := range n {
			out = append(out, `{"PutRequest":{"Item":{"pk":{"S":"k`+string(rune('a'+i%26))+strings.Repeat("x", i/26)+`"}}}}`)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct{ in, typ, want string }{
		{`{"RequestItems":{}}`, validationError, "at 'requestItems'"},
		{`{"RequestItems":{"one":[` + puts(26) + `]}}`, validationError, "Too many items requested for the BatchWriteItem call"},
		{`{"RequestItems":{"one":[{}]}}`, validationError, "Exactly one of PutRequest or DeleteRequest"},
		{`{"RequestItems":{"one":[{"PutRequest":{"Item":{"pk":{"S":"a"}}},"DeleteRequest":{"Key":{"pk":{"S":"a"}}}}]}}`, validationError, "Exactly one of PutRequest or DeleteRequest"},
		{`{"RequestItems":{"one":[{"PutRequest":{"Item":{"pk":{"S":"a"}}}},{"DeleteRequest":{"Key":{"pk":{"S":"a"}}}}]}}`, validationError, "Provided list of item keys contains duplicates"},
		{`{"RequestItems":{"missing":[{"PutRequest":{"Item":{"pk":{"S":"a"}}}}]}}`, "ResourceNotFoundException", "not found"},
		{`{"RequestItems":{"one":[{"PutRequest":{"Item":{"pk":{"S":"a"}}}}]},"ReturnConsumedCapacity":"ALL"}`, validationError, "returnConsumedCapacity"},
	} {
		_, err := e.s.BatchWriteItem(e.ctx, decode[gen.BatchWriteItemInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	if _, err := e.s.BatchWriteItem(e.ctx, decode[gen.BatchWriteItemInput](t, `{"RequestItems":{"one":[`+puts(25)+`]}}`)); err != nil {
		t.Errorf("25 items: %v", err)
	}
}

func TestBatchGetItem(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "one", "S", "")
	e.createTable(t, "two", "S", "")
	e.put(t, "one", `{"pk":{"S":"a"},"v":{"S":"x"}}`)
	e.put(t, "two", `{"pk":{"S":"b"},"v":{"S":"y"}}`)
	out, err := e.s.BatchGetItem(e.ctx, decode[gen.BatchGetItemInput](t, `{"RequestItems":{
		"one":{"Keys":[{"pk":{"S":"a"}},{"pk":{"S":"missing"}}],"ProjectionExpression":"#v","ExpressionAttributeNames":{"#v":"v"},"ConsistentRead":true},
		"two":{"Keys":[{"pk":{"S":"zzz"}}]}},"ReturnConsumedCapacity":"TOTAL"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ConsumedCapacity":[{"CapacityUnits":2,"ReadCapacityUnits":2,"TableName":"one"},{"CapacityUnits":0.5,"ReadCapacityUnits":0.5,"TableName":"two"}],"Responses":{"one":[{"v":{"S":"x"}}],"two":[]}}`
	if got := encode(t, out); got != want {
		t.Errorf("BatchGetItem = %s\nwant %s", got, want)
	}
}

func TestBatchGetItemValidation(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "one", "S", "")
	keys := func(n int) string {
		var out []string
		for i := range n {
			out = append(out, `{"pk":{"S":"k`+strings.Repeat("x", i)+`"}}`)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct{ in, typ, want string }{
		{`{"RequestItems":{}}`, validationError, "at 'requestItems'"},
		{`{"RequestItems":{"one":{"Keys":[` + keys(101) + `]}}}`, validationError, "Too many items requested for the BatchGetItem call"},
		{`{"RequestItems":{"one":{"Keys":[{"pk":{"S":"a"}}],"AttributesToGet":["pk"]}}}`, notImplemented, "Legacy parameters"},
		{`{"RequestItems":{"one":{"Keys":[{"pk":{"S":"a"}},{"pk":{"S":"a"}}]}}}`, validationError, "Provided list of item keys contains duplicates"},
		{`{"RequestItems":{"missing":{"Keys":[{"pk":{"S":"a"}}]}}}`, "ResourceNotFoundException", "not found"},
		{`{"RequestItems":{"one":{"Keys":[{"pk":{"S":"a"}}]}},"ReturnConsumedCapacity":"ALL"}`, validationError, "returnConsumedCapacity"},
	} {
		_, err := e.s.BatchGetItem(e.ctx, decode[gen.BatchGetItemInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	if _, err := e.s.BatchGetItem(e.ctx, decode[gen.BatchGetItemInput](t, `{"RequestItems":{"one":{"Keys":[`+keys(100)+`]}}}`)); err != nil {
		t.Errorf("100 keys: %v", err)
	}
}

func TestBatchDatabaseFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "one", "S", "")
	e.sabotage(t, `CREATE TRIGGER broken BEFORE INSERT ON items BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.s.BatchWriteItem(e.ctx, decode[gen.BatchWriteItemInput](t, `{"RequestItems":{"one":[{"PutRequest":{"Item":{"pk":{"S":"a"}}}}]}}`))
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE items`)
	_, err = e.s.BatchWriteItem(e.ctx, decode[gen.BatchWriteItemInput](t, `{"RequestItems":{"one":[{"PutRequest":{"Item":{"pk":{"S":"a"}}}}]}}`))
	wantInternal(t, err)
	_, err = e.s.BatchGetItem(e.ctx, decode[gen.BatchGetItemInput](t, `{"RequestItems":{"one":{"Keys":[{"pk":{"S":"a"}}]}}}`))
	wantInternal(t, err)
}
