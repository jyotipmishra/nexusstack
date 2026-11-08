package dynamodb

import (
	"errors"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

func (e *env) put(t testing.TB, table, item string) {
	t.Helper()
	if _, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"`+table+`","Item":`+item+`}`)); err != nil {
		t.Fatal(err)
	}
}

func (e *env) get(t testing.TB, table, key string) string {
	t.Helper()
	out, err := e.s.GetItem(e.ctx, decode[gen.GetItemInput](t, `{"TableName":"`+table+`","Key":`+key+`}`))
	if err != nil {
		t.Fatal(err)
	}
	return encode(t, out.Item)
}

func TestPutAndGetItem(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "N")
	out, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"tbl","Item":{"pk":{"S":"a"},"sk":{"N":"01.0"},"v":{"N":"2.50"},"e":{"S":""}},
		"ReturnValues":"ALL_OLD","ReturnConsumedCapacity":"TOTAL"}`))
	if err != nil || encode(t, out) != `{"ConsumedCapacity":{"CapacityUnits":1,"TableName":"tbl","WriteCapacityUnits":1}}` {
		t.Fatalf("PutItem = %s, %v", encode(t, out), err)
	}
	if got := e.get(t, "tbl", `{"pk":{"S":"a"},"sk":{"N":"1"}}`); got != `{"e":{"S":""},"pk":{"S":"a"},"sk":{"N":"1"},"v":{"N":"2.5"}}` {
		t.Errorf("GetItem = %s", got)
	}
	// Replacing returns the old item when asked.
	out, err = e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"tbl","Item":{"pk":{"S":"a"},"sk":{"N":"1"}},"ReturnValues":"ALL_OLD"}`))
	if err != nil || encode(t, out.Attributes) != `{"e":{"S":""},"pk":{"S":"a"},"sk":{"N":"1"},"v":{"N":"2.5"}}` {
		t.Fatalf("replacing PutItem = %s, %v", encode(t, out), err)
	}
	if got := e.get(t, "tbl", `{"pk":{"S":"a"},"sk":{"N":"1"}}`); got != `{"pk":{"S":"a"},"sk":{"N":"1"}}` {
		t.Errorf("after replace = %s", got)
	}
	if got := e.get(t, "tbl", `{"pk":{"S":"a"},"sk":{"N":"2"}}`); got != "null" {
		t.Errorf("missing item = %s", got)
	}
}

func TestGetItemProjectionAndCapacity(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	e.put(t, "tbl", `{"pk":{"S":"a"},"name":{"S":"x"},"m":{"M":{"a":{"N":"1"},"b":{"N":"2"}}}}`)
	out, err := e.s.GetItem(e.ctx, decode[gen.GetItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},
		"ProjectionExpression":"#n, m.b","ExpressionAttributeNames":{"#n":"name"},"ReturnConsumedCapacity":"INDEXES","ConsistentRead":true}`))
	want := `{"ConsumedCapacity":{"CapacityUnits":1,"ReadCapacityUnits":1,"Table":{"CapacityUnits":1},"TableName":"tbl"},"Item":{"m":{"M":{"b":{"N":"2"}}},"name":{"S":"x"}}}`
	if err != nil || encode(t, out) != want {
		t.Fatalf("GetItem = %s, %v", encode(t, out), err)
	}
	out, err = e.s.GetItem(e.ctx, decode[gen.GetItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"zzz"}},"ProjectionExpression":"pk","ReturnConsumedCapacity":"TOTAL"}`))
	if err != nil || encode(t, out) != `{"ConsumedCapacity":{"CapacityUnits":0.5,"ReadCapacityUnits":0.5,"TableName":"tbl"}}` {
		t.Fatalf("GetItem of a missing item = %s, %v", encode(t, out), err)
	}
}

func TestGetItemValidation(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "N")
	for _, tc := range []struct{ in, typ, want string }{
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"},"sk":{"N":"1"}},"AttributesToGet":["pk"]}`, notImplemented, "Legacy parameters"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"},"sk":{"N":"1"}},"ReturnConsumedCapacity":"ALL"}`, validationError, "returnConsumedCapacity"},
		{`{"TableName":"missing","Key":{"pk":{"S":"a"}}}`, "ResourceNotFoundException", "not found"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"},"sk":{"N":"1"}},"ExpressionAttributeNames":{"#n":"n"}}`, validationError, "ExpressionAttributeNames can only be specified when using expressions"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"},"sk":{"N":"1"}},"ProjectionExpression":"a,"}`, validationError, "Invalid ProjectionExpression"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"},"sk":{"N":"1"}},"ProjectionExpression":"a","ExpressionAttributeNames":{"#n":"n"}}`, validationError, "unused in expressions: keys: {#n}"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"}}}`, validationError, "does not match the schema"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"},"other":{"N":"1"}}}`, validationError, "does not match the schema"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"},"sk":{"S":"1"}}}`, validationError, "does not match the schema"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"},"sk":{"N":"x"}}}`, validationError, "cannot be converted into a number"},
		{`{"TableName":"tbl","Key":{"pk":{"S":""},"sk":{"N":"1"}}}`, validationError, "cannot contain an empty string value. Key: pk"},
	} {
		_, err := e.s.GetItem(e.ctx, decode[gen.GetItemInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
}

func TestPutItemValidation(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "B")
	e.createTable(t, "nnn", "N", "")
	big := strings.Repeat("x", 400*1024)
	for _, tc := range []struct{ in, typ, want string }{
		{`{"TableName":"tbl","Item":{},"Expected":{}}`, notImplemented, "Legacy parameters"},
		{`{"TableName":"tbl","Item":{},"ConditionalOperator":"AND"}`, notImplemented, "Legacy parameters"},
		{`{"TableName":"tbl","Item":{},"ReturnValues":"ALL_NEW"}`, validationError, "Return values set to invalid value"},
		{`{"TableName":"tbl","Item":{},"ReturnValuesOnConditionCheckFailure":"SOME"}`, validationError, "returnValuesOnConditionCheckFailure"},
		{`{"TableName":"tbl","Item":{},"ReturnConsumedCapacity":"SOME"}`, validationError, "returnConsumedCapacity"},
		{`{"TableName":"missing","Item":{}}`, "ResourceNotFoundException", "not found"},
		{`{"TableName":"tbl","Item":{},"ExpressionAttributeValues":{":v":{"S":"x"}}}`, validationError, "ExpressionAttributeValues can only be specified when using expressions"},
		{`{"TableName":"tbl","Item":{},"ConditionExpression":"a = :v","ExpressionAttributeValues":{":v":{"N":"x"}}}`, validationError, "ExpressionAttributeValues contains invalid value"},
		{`{"TableName":"tbl","Item":{},"ConditionExpression":"a = "}`, validationError, "Invalid ConditionExpression"},
		{`{"TableName":"tbl","Item":{},"ConditionExpression":"a = :v","ExpressionAttributeValues":{":v":{"S":"x"},":w":{"S":"y"}}}`, validationError, "unused in expressions: keys: {:w}"},
		{`{"TableName":"tbl","Item":{"pk":{"S":"a"},"sk":{"B":"AQ=="},"bad":{"NULL":false}}}`, validationError, "Null attribute value types must have the value of true"},
		{`{"TableName":"tbl","Item":{"sk":{"B":"AQ=="}}}`, validationError, "Missing the key pk in the item"},
		{`{"TableName":"tbl","Item":{"pk":{"S":"a"}}}`, validationError, "Missing the key sk in the item"},
		{`{"TableName":"tbl","Item":{"pk":{"N":"1"},"sk":{"B":"AQ=="}}}`, validationError, "Type mismatch for key pk expected: S actual: N"},
		{`{"TableName":"tbl","Item":{"pk":{"S":"a"},"sk":{"B":""}}}`, validationError, "cannot contain an empty binary value. Key: sk"},
		{`{"TableName":"tbl","Item":{"pk":{"S":"` + strings.Repeat("k", 2049) + `"},"sk":{"B":"AQ=="}}}`, validationError, "Size of hashkey has exceeded"},
		{`{"TableName":"tbl","Item":{"pk":{"S":"a"},"sk":{"B":"` + strings.Repeat("AAAA", 342) + `"}}}`, validationError, "range keys has exceeded"},
		{`{"TableName":"tbl","Item":{"pk":{"S":"a"},"sk":{"B":"AQ=="},"big":{"S":"` + big + `"}}}`, validationError, "Item size has exceeded"},
	} {
		_, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	// The limits themselves are allowed.
	e.put(t, "tbl", `{"pk":{"S":"`+strings.Repeat("k", 2048)+`"},"sk":{"B":"`+strings.Repeat("AAAA", 341)+`AA=="}}`)
	e.put(t, "nnn", `{"pk":{"N":"-1e-130"}}`)
}

func TestItemSizeLimitIsInclusive(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	// pk (2 + 1 bytes) and v (1 + its length) make exactly 400 KB.
	fill := strings.Repeat("x", 400*1024-4)
	e.put(t, "tbl", `{"pk":{"S":"a"},"v":{"S":"`+fill+`"}}`)
	_, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"b"}},"UpdateExpression":"SET v = :v","ExpressionAttributeValues":{":v":{"S":"`+fill+`"}}}`))
	if err != nil {
		t.Fatalf("UpdateItem to exactly 400 KB: %v", err)
	}
}

func TestConditionalWrites(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	create := `{"TableName":"tbl","Item":{"pk":{"S":"a"},"v":{"N":"1"}},"ConditionExpression":"attribute_not_exists(pk)"}`
	if _, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, create)); err != nil {
		t.Fatal(err)
	}
	_, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, create))
	wantError(t, err, "ConditionalCheckFailedException", "The conditional request failed")

	_, err = e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},"ConditionExpression":"v = :two","ExpressionAttributeValues":{":two":{"N":"2"}}}`))
	wantError(t, err, "ConditionalCheckFailedException", "conditional request failed")
	out, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},"ConditionExpression":"v = :one",
		"ExpressionAttributeValues":{":one":{"N":"1"}},"ReturnValues":"ALL_OLD","ReturnConsumedCapacity":"TOTAL"}`))
	if err != nil || encode(t, out) != `{"Attributes":{"pk":{"S":"a"},"v":{"N":"1"}},"ConsumedCapacity":{"CapacityUnits":1,"TableName":"tbl","WriteCapacityUnits":1}}` {
		t.Fatalf("DeleteItem = %s, %v", encode(t, out), err)
	}
	// Deleting what's gone succeeds and returns nothing.
	out, err = e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},"ReturnValues":"ALL_OLD"}`))
	if err != nil || encode(t, out) != `{}` {
		t.Fatalf("second DeleteItem = %s, %v", encode(t, out), err)
	}
}

func TestFailedConditionCanReturnTheItem(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	e.put(t, "tbl", `{"pk":{"S":"a"},"v":{"N":"1"}}`)
	for _, call := range []func(onFailure string) error{
		func(onFailure string) error {
			_, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"tbl","Item":{"pk":{"S":"a"}},"ConditionExpression":"attribute_not_exists(pk)","ReturnValuesOnConditionCheckFailure":"`+onFailure+`"}`))
			return err
		},
		func(onFailure string) error {
			_, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},"ConditionExpression":"attribute_not_exists(pk)","ReturnValuesOnConditionCheckFailure":"`+onFailure+`"}`))
			return err
		},
		func(onFailure string) error {
			_, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},"ConditionExpression":"attribute_not_exists(pk)","ReturnValuesOnConditionCheckFailure":"`+onFailure+`"}`))
			return err
		},
	} {
		var e1, e2 *awserr.Error
		if !errors.As(call("ALL_OLD"), &e1) || encode(t, e1.Fields) != `{"Item":{"pk":{"S":"a"},"v":{"N":"1"}}}` {
			t.Errorf("ALL_OLD: %+v", e1)
		}
		if !errors.As(call("NONE"), &e2) || e2.Fields != nil {
			t.Errorf("NONE: %+v", e2)
		}
	}
	// With no item there's nothing to return.
	_, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"b"}},"ConditionExpression":"attribute_exists(pk)","ReturnValuesOnConditionCheckFailure":"ALL_OLD"}`))
	var e3 *awserr.Error
	if !errors.As(err, &e3) || !strings.HasSuffix(e3.Type, "ConditionalCheckFailedException") || e3.Fields != nil {
		t.Errorf("missing item: %+v", err)
	}
}

func TestDeleteItemValidation(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	for _, tc := range []struct{ in, typ, want string }{
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"}},"Expected":{}}`, notImplemented, "Legacy parameters"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"}},"ReturnValues":"UPDATED_NEW"}`, validationError, "Return values set to invalid value"},
		{`{"TableName":"missing","Key":{"pk":{"S":"a"}}}`, "ResourceNotFoundException", "not found"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"}},"ConditionExpression":"a = :v","ExpressionAttributeValues":{":v":{"S":"x"}},"ExpressionAttributeNames":{"#u":"u"}}`, validationError, "unused in expressions: keys: {#u}"},
		{`{"TableName":"tbl","Key":{"pk":{"N":"1"}}}`, validationError, "does not match the schema"},
	} {
		_, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
}

func TestUpdateItem(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	update := func(extra string) *gen.UpdateItemOutput {
		t.Helper()
		out, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},`+extra+`}`))
		if err != nil {
			t.Fatalf("%s: %v", extra, err)
		}
		return out
	}
	// An update with no expression still creates the item.
	out := update(`"ReturnValues":"ALL_NEW"`)
	if encode(t, out.Attributes) != `{"pk":{"S":"a"}}` {
		t.Fatalf("created = %s", encode(t, out))
	}
	out = update(`"UpdateExpression":"SET n = if_not_exists(n, :zero) + :one, m = :m","ExpressionAttributeValues":{":zero":{"N":"0"},":one":{"N":"1"},":m":{"M":{"x":{"S":"y"}}}},"ReturnValues":"UPDATED_NEW","ReturnConsumedCapacity":"TOTAL"`)
	if encode(t, out) != `{"Attributes":{"m":{"M":{"x":{"S":"y"}}},"n":{"N":"1"}},"ConsumedCapacity":{"CapacityUnits":1,"TableName":"tbl","WriteCapacityUnits":1}}` {
		t.Fatalf("UPDATED_NEW = %s", encode(t, out))
	}
	out = update(`"UpdateExpression":"SET m.x = :z REMOVE nope","ExpressionAttributeValues":{":z":{"S":"z"}},"ReturnValues":"UPDATED_OLD"`)
	if encode(t, out) != `{"Attributes":{"m":{"M":{"x":{"S":"y"}}}}}` {
		t.Fatalf("UPDATED_OLD = %s", encode(t, out))
	}
	out = update(`"UpdateExpression":"ADD n :one","ExpressionAttributeValues":{":one":{"N":"1"}},"ReturnValues":"ALL_OLD"`)
	if encode(t, out.Attributes) != `{"m":{"M":{"x":{"S":"z"}}},"n":{"N":"1"},"pk":{"S":"a"}}` {
		t.Fatalf("ALL_OLD = %s", encode(t, out))
	}
	// Nothing updated that existed before, so UPDATED_OLD has nothing to return.
	out = update(`"UpdateExpression":"SET fresh = :one","ExpressionAttributeValues":{":one":{"N":"1"}},"ReturnValues":"UPDATED_OLD"`)
	if encode(t, out) != `{}` {
		t.Fatalf("UPDATED_OLD of a new attribute = %s", encode(t, out))
	}
	out = update(`"UpdateExpression":"REMOVE fresh","ReturnValues":"NONE"`)
	if encode(t, out) != `{}` {
		t.Fatalf("NONE = %s", encode(t, out))
	}
	if got := e.get(t, "tbl", `{"pk":{"S":"a"}}`); got != `{"m":{"M":{"x":{"S":"z"}}},"n":{"N":"2"},"pk":{"S":"a"}}` {
		t.Errorf("item = %s", got)
	}
	_, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},"UpdateExpression":"SET n = :one","ConditionExpression":"n = :one","ExpressionAttributeValues":{":one":{"N":"1"}}}`))
	wantError(t, err, "ConditionalCheckFailedException", "conditional request failed")
}

func TestUpdateItemValidation(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "N")
	key := `"TableName":"tbl","Key":{"pk":{"S":"a"},"sk":{"N":"1"}}`
	e.put(t, "tbl", `{"pk":{"S":"a"},"sk":{"N":"1"},"word":{"S":"w"}}`)
	big := strings.Repeat("x", 400*1024)
	for _, tc := range []struct{ in, typ, want string }{
		{`{` + key + `,"AttributeUpdates":{}}`, notImplemented, "Legacy parameters"},
		{`{` + key + `,"ReturnValues":"SOME"}`, validationError, "Return values set to invalid value"},
		{`{"TableName":"missing","Key":{}}`, "ResourceNotFoundException", "not found"},
		{`{` + key + `,"UpdateExpression":"SET"}`, validationError, "Invalid UpdateExpression"},
		{`{` + key + `,"UpdateExpression":"SET a = :v","ExpressionAttributeValues":{":v":{"S":"x"},":w":{"S":"y"}}}`, validationError, "unused in expressions: keys: {:w}"},
		{`{"TableName":"tbl","Key":{"pk":{"S":"a"}},"UpdateExpression":"SET a = :v","ExpressionAttributeValues":{":v":{"S":"x"}}}`, validationError, "does not match the schema"},
		{`{` + key + `,"UpdateExpression":"SET pk = :v","ExpressionAttributeValues":{":v":{"S":"x"}}}`, validationError, "Cannot update attribute pk"},
		{`{` + key + `,"UpdateExpression":"REMOVE sk"}`, validationError, "Cannot update attribute sk"},
		{`{` + key + `,"UpdateExpression":"SET a = word + :v","ExpressionAttributeValues":{":v":{"N":"1"}}}`, validationError, "incorrect data type"},
		{`{` + key + `,"UpdateExpression":"SET big = :v","ExpressionAttributeValues":{":v":{"S":"` + big + `"}}}`, validationError, "Item size has exceeded"},
	} {
		_, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
}

func TestItemDatabaseFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	e.put(t, "tbl", `{"pk":{"S":"a"}}`)
	e.sabotage(t, `CREATE TRIGGER no_insert BEFORE INSERT ON items BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_delete BEFORE DELETE ON items BEGIN SELECT RAISE(ABORT, 'broken'); END;`)
	_, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"tbl","Item":{"pk":{"S":"b"}}}`))
	wantInternal(t, err)
	_, err = e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}}}`))
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE items`)
	_, err = e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"tbl","Item":{"pk":{"S":"b"}}}`))
	wantInternal(t, err)
	_, err = e.s.GetItem(e.ctx, decode[gen.GetItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"b"}}}`))
	wantInternal(t, err)
	_, err = e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"b"}}}`))
	wantInternal(t, err)
	_, err = e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"b"}}}`))
	wantInternal(t, err)
}
