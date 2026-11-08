package dynamodb

import (
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

func TestLegacyWriteParameters(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	put := func(in string) error {
		_, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"tbl","Item":{"pk":{"S":"a"},"n":{"N":"1"},"s":{"S":"abc"}},`+in+`}`))
		return err
	}
	if err := put(`"Expected":{"pk":{"Exists":false}}`); err != nil {
		t.Fatal(err)
	}
	wantError(t, put(`"Expected":{"pk":{"Exists":false}}`), "ConditionalCheckFailedException", "conditional request failed")
	for _, ok := range []string{
		`"Expected":{"n":{"Value":{"N":"1"}}}`,
		`"Expected":{"n":{"Value":{"N":"1"},"Exists":true},"s":{"ComparisonOperator":"BEGINS_WITH","AttributeValueList":[{"S":"ab"}]}}`,
		`"Expected":{"n":{"ComparisonOperator":"EQ","AttributeValueList":[{"N":"9"}]},"s":{"ComparisonOperator":"CONTAINS","AttributeValueList":[{"S":"b"}]}},"ConditionalOperator":"OR"`,
		`"Expected":{"n":{"ComparisonOperator":"BETWEEN","AttributeValueList":[{"N":"0"},{"N":"2"}]},"x":{"ComparisonOperator":"NULL"}},"ConditionalOperator":"AND"`,
		`"Expected":{"n":{"ComparisonOperator":"IN","AttributeValueList":[{"N":"5"},{"N":"1"}]},"s":{"ComparisonOperator":"NOT_CONTAINS","AttributeValueList":[{"S":"z"}]}}`,
		`"Expected":{"pk":{"ComparisonOperator":"NOT_NULL"},"n":{"ComparisonOperator":"GE","AttributeValueList":[{"N":"1"}]}}`,
		`"Expected":{}`,
	} {
		if err := put(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	wantError(t, put(`"Expected":{"n":{"ComparisonOperator":"NE","AttributeValueList":[{"N":"1"}]}}`), "ConditionalCheckFailedException", "conditional request failed")
	_, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},"Expected":{"n":{"ComparisonOperator":"LT","AttributeValueList":[{"N":"1"}]}}}`))
	wantError(t, err, "ConditionalCheckFailedException", "conditional request failed")
	if _, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},"Expected":{"n":{"ComparisonOperator":"LE","AttributeValueList":[{"N":"1"}]}}}`)); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyAttributeUpdates(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	e.put(t, "tbl", `{"pk":{"S":"a"},"n":{"N":"1"},"tags":{"SS":["x","y"]},"gone":{"S":"g"},"list":{"L":[{"S":"a"}]}}`)
	out, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},"ReturnValues":"ALL_NEW",
		"Expected":{"n":{"Value":{"N":"1"}}},
		"AttributeUpdates":{
			"n":{"Action":"ADD","Value":{"N":"2"}},
			"tags":{"Action":"DELETE","Value":{"SS":["x"]}},
			"gone":{"Action":"DELETE"},
			"name":{"Value":{"S":"new"}},
			"list":{"Action":"ADD","Value":{"L":[{"S":"b"}]}},
			"fresh":{"Action":"ADD","Value":{"L":[{"S":"c"}]}},
			"title.with.dots":{"Action":"PUT","Value":{"S":"t"}}}}`))
	want := `{"fresh":{"L":[{"S":"c"}]},"list":{"L":[{"S":"a"},{"S":"b"}]},"n":{"N":"3"},"name":{"S":"new"},"pk":{"S":"a"},"tags":{"SS":["y"]},"title.with.dots":{"S":"t"}}`
	if err != nil || encode(t, out.Attributes) != want {
		t.Fatalf("UpdateItem = %s, %v\nwant %s", encode(t, out.Attributes), err, want)
	}
}

func TestLegacyReadParameters(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 6)
	got, err := e.s.GetItem(e.ctx, decode[gen.GetItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"},"sk":{"N":"2"}},"AttributesToGet":["sk","even"]}`))
	if err != nil || encode(t, got.Item) != `{"even":{"BOOL":true},"sk":{"N":"2"}}` {
		t.Fatalf("GetItem = %s, %v", encode(t, got), err)
	}
	q, err := e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"tbl",
		"KeyConditions":{"pk":{"ComparisonOperator":"EQ","AttributeValueList":[{"S":"a"}]},"sk":{"ComparisonOperator":"GT","AttributeValueList":[{"N":"1"}]}},
		"QueryFilter":{"even":{"ComparisonOperator":"EQ","AttributeValueList":[{"BOOL":true}]}},"AttributesToGet":["sk"]}`))
	if err != nil || encode(t, q.Items) != `[{"sk":{"N":"2"}},{"sk":{"N":"4"}},{"sk":{"N":"6"}}]` {
		t.Fatalf("Query = %s, %v", encode(t, q), err)
	}
	sc, err := e.s.Scan(e.ctx, decode[gen.ScanInput](t, `{"TableName":"tbl","ConditionalOperator":"OR",
		"ScanFilter":{"sk":{"ComparisonOperator":"EQ","AttributeValueList":[{"N":"1"}]},"even":{"ComparisonOperator":"EQ","AttributeValueList":[{"BOOL":true}]}}}`))
	if err != nil || *sc.Count != 8 {
		t.Fatalf("Scan = %s, %v", encode(t, sc), err)
	}
	b, err := e.s.BatchGetItem(e.ctx, decode[gen.BatchGetItemInput](t, `{"RequestItems":{"tbl":{"Keys":[{"pk":{"S":"a"},"sk":{"N":"1"}}],"AttributesToGet":["sk"]}}}`))
	if err != nil || encode(t, b.Responses["tbl"]) != `[{"sk":{"N":"1"}}]` {
		t.Fatalf("BatchGetItem = %s, %v", encode(t, b), err)
	}
}

func TestLegacyParameterErrors(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 1)
	item := `"TableName":"tbl","Item":{"pk":{"S":"a"},"sk":{"N":"1"}}`
	for _, tc := range []struct{ in, want string }{
		{`{` + item + `,"Expected":{"pk":{"Exists":false}},"ConditionExpression":"attribute_not_exists(pk)"}`, "Can not use both expression and non-expression parameters in the same request: Non-expression parameters: {Expected} Expression parameters: {ConditionExpression}"},
		{`{` + item + `,"ConditionalOperator":"AND","ExpressionAttributeNames":{"#a":"a"},"ExpressionAttributeValues":{":a":{"S":"a"}}}`, "Non-expression parameters: {ConditionalOperator} Expression parameters: {ExpressionAttributeNames, ExpressionAttributeValues}"},
		{`{` + item + `,"Expected":{"pk":{}}}`, "Exists is set to TRUE for attribute (pk), Value must also be set"},
		{`{` + item + `,"Expected":{"pk":{"Exists":false,"Value":{"S":"a"}}}}`, "Value cannot be used when Exists is false for attribute (pk)"},
		{`{` + item + `,"Expected":{"pk":{"ComparisonOperator":"EQ","Value":{"S":"a"}}}}`, "Value and Exists cannot be used with ComparisonOperator for Attribute: pk"},
		{`{` + item + `,"Expected":{"pk":{"ComparisonOperator":"EQ"}}}`, "Invalid number of argument(s) for the EQ ComparisonOperator"},
		{`{` + item + `,"Expected":{"pk":{"ComparisonOperator":"NULL","AttributeValueList":[{"S":"a"}]}}}`, "Invalid number of argument(s) for the NULL ComparisonOperator"},
		{`{` + item + `,"Expected":{"pk":{"ComparisonOperator":"IN","AttributeValueList":[]}}}`, "Invalid number of argument(s) for the IN ComparisonOperator"},
		{`{` + item + `,"Expected":{"pk":{"ComparisonOperator":"LIKE","AttributeValueList":[{"S":"a"}]}}}`, "at 'comparisonOperator'"},
		{`{` + item + `,"Expected":{"pk":{"Exists":false}},"ConditionalOperator":"OR"}`, "ConditionalOperator can only be used when Filter or Expected has two or more elements"},
		{`{` + item + `,"Expected":{"pk":{"Exists":false},"x":{"Exists":false}},"ConditionalOperator":"XOR"}`, "at 'conditionalOperator'"},
	} {
		_, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, tc.in))
		wantError(t, err, validationError, tc.want)
	}
	key := `"TableName":"tbl","Key":{"pk":{"S":"a"},"sk":{"N":"1"}}`
	for _, tc := range []struct{ in, want string }{
		{`{` + key + `,"AttributeUpdates":{"x":{"Action":"PUT"}}}`, "Only DELETE action is allowed when no attribute value is specified"},
		{`{` + key + `,"AttributeUpdates":{"x":{"Action":"ADD"}}}`, "Only DELETE action is allowed when no attribute value is specified"},
		{`{` + key + `,"AttributeUpdates":{"x":{"Action":"MERGE","Value":{"S":"v"}}}}`, "attributeUpdates.x.member.action"},
		{`{` + key + `,"AttributeUpdates":{"x":{"Value":{"S":"v"}}},"UpdateExpression":"SET y = :v"}`, "Non-expression parameters: {AttributeUpdates} Expression parameters: {UpdateExpression}"},
		{`{` + key + `,"Expected":{"x":{}},"AttributeUpdates":{"x":{"Value":{"S":"v"}}}}`, "Value must also be set"},
	} {
		_, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, tc.in))
		wantError(t, err, validationError, tc.want)
	}
	_, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{`+key+`,"Expected":{"x":{}}}`))
	wantError(t, err, validationError, "Value must also be set")
	_, err = e.s.GetItem(e.ctx, decode[gen.GetItemInput](t, `{`+key+`,"AttributesToGet":["sk","sk"]}`))
	wantError(t, err, validationError, "Duplicate value in attribute name: sk")
	_, err = e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"tbl","KeyConditions":{"pk":{"ComparisonOperator":"EQ"}}}`))
	wantError(t, err, validationError, "Invalid number of argument(s) for the EQ ComparisonOperator")
	_, err = e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"tbl","KeyConditions":{"pk":{"ComparisonOperator":"EQ","AttributeValueList":[{"S":"a"}]}},"AttributesToGet":["sk","sk"]}`))
	wantError(t, err, validationError, "Duplicate value")
	_, err = e.s.Scan(e.ctx, decode[gen.ScanInput](t, `{"TableName":"tbl","ScanFilter":{"sk":{"ComparisonOperator":"EQ"}}}`))
	wantError(t, err, validationError, "Invalid number of argument(s)")
	_, err = e.s.Scan(e.ctx, decode[gen.ScanInput](t, `{"TableName":"tbl","ConditionalOperator":"AND"}`))
	wantError(t, err, validationError, "ConditionalOperator can only be used when Filter or Expected has two or more elements")
	_, err = e.s.BatchGetItem(e.ctx, decode[gen.BatchGetItemInput](t, `{"RequestItems":{"tbl":{"Keys":[{"pk":{"S":"a"},"sk":{"N":"1"}}],"AttributesToGet":["sk"],"ProjectionExpression":"sk"}}}`))
	wantError(t, err, validationError, "Can not use both")
}
