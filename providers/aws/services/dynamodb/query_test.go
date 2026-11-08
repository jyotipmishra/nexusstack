package dynamodb

import (
	"fmt"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

// seed fills table t, keyed by pk (S) and sk (N), with items a/1..a/n and b/1..b/n.
func (e *env) seed(t testing.TB, n int) {
	t.Helper()
	e.createTable(t, "tbl", "S", "N")
	for _, pk := range []string{"a", "b"} {
		for i := 1; i <= n; i++ {
			e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"%s"},"sk":{"N":"%d"},"even":{"BOOL":%v}}`, pk, i, i%2 == 0))
		}
	}
}

func sortKeys(t testing.TB, items []map[string]gen.AttributeValue) string {
	t.Helper()
	var out []string
	for _, item := range items {
		out = append(out, *item["sk"].N)
	}
	return strings.Join(out, ",")
}

func (e *env) query(t testing.TB, in string) *gen.QueryOutput {
	t.Helper()
	out, err := e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"tbl",`+in+`}`))
	if err != nil {
		t.Fatalf("%s: %v", in, err)
	}
	return out
}

func TestQueryKeyConditions(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 12)
	for cond, want := range map[string]string{
		"pk = :a":                             "1,2,3,4,5,6,7,8,9,10,11,12",
		"pk = :a AND sk = :n5":                "5",
		"pk = :a AND sk < :n5":                "1,2,3,4",
		"pk = :a AND sk <= :n5":               "1,2,3,4,5",
		"pk = :a AND sk > :n10":               "11,12",
		"pk = :a AND sk >= :n10":              "10,11,12",
		"pk = :a AND sk BETWEEN :n5 AND :n10": "5,6,7,8,9,10",
	} {
		out := e.query(t, `"KeyConditionExpression":"`+cond+`","ExpressionAttributeValues":{":a":{"S":"a"}`+placeholders(cond)+`}`)
		if got := sortKeys(t, out.Items); got != want {
			t.Errorf("%s = %s, want %s", cond, got, want)
		}
	}
	out := e.query(t, `"KeyConditionExpression":"pk = :none","ExpressionAttributeValues":{":none":{"S":"none"}}`)
	if *out.Count != 0 || out.Items != nil || out.LastEvaluatedKey != nil {
		t.Errorf("no match = %s", encode(t, out))
	}
}

// placeholders adds the numeric placeholders a condition uses.
func placeholders(cond string) string {
	var out string
	for _, n := range []string{"5", "10"} {
		if strings.Contains(cond, ":n"+n) {
			out += `,":n` + n + `":{"N":"` + n + `"}`
		}
	}
	return out
}

func TestQueryBeginsWith(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "S")
	for _, sk := range []string{"order#1", "order#2", "other", "ord"} {
		e.put(t, "tbl", `{"pk":{"S":"a"},"sk":{"S":"`+sk+`"}}`)
	}
	out := e.query(t, `"KeyConditionExpression":"pk = :a AND begins_with(sk, :p)","ExpressionAttributeValues":{":a":{"S":"a"},":p":{"S":"order#"}}`)
	var got []string
	for _, item := range out.Items {
		got = append(got, *item["sk"].S)
	}
	if strings.Join(got, ",") != "order#1,order#2" {
		t.Errorf("begins_with = %v", got)
	}
}

func TestQueryPagesFiltersAndProjects(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 12)
	base := `"KeyConditionExpression":"pk = :a","FilterExpression":"even = :t","ExpressionAttributeValues":{":a":{"S":"a"},":t":{"BOOL":true}},"Limit":5`
	var pages []string
	start := ""
	for range 10 {
		out := e.query(t, base+start)
		pages = append(pages, fmt.Sprintf("%s (%d of %d)", sortKeys(t, out.Items), *out.Count, *out.ScannedCount))
		if out.LastEvaluatedKey == nil {
			break
		}
		start = `,"ExclusiveStartKey":` + encode(t, out.LastEvaluatedKey)
	}
	if got := strings.Join(pages, " | "); got != "2,4 (2 of 5) | 6,8,10 (3 of 5) | 12 (1 of 2)" {
		t.Errorf("pages = %s", got)
	}

	backward := e.query(t, `"KeyConditionExpression":"pk = :a","ExpressionAttributeValues":{":a":{"S":"a"}},"ScanIndexForward":false,"Limit":3`)
	next := e.query(t, `"KeyConditionExpression":"pk = :a","ExpressionAttributeValues":{":a":{"S":"a"}},"ScanIndexForward":false,"Limit":3,"ExclusiveStartKey":`+encode(t, backward.LastEvaluatedKey))
	if sortKeys(t, backward.Items) != "12,11,10" || sortKeys(t, next.Items) != "9,8,7" {
		t.Errorf("backward = %s then %s", sortKeys(t, backward.Items), sortKeys(t, next.Items))
	}

	projected := e.query(t, `"KeyConditionExpression":"pk = :a AND sk = :one","ExpressionAttributeValues":{":a":{"S":"a"},":one":{"N":"1"}},"ProjectionExpression":"sk","Select":"SPECIFIC_ATTRIBUTES","ReturnConsumedCapacity":"TOTAL","ConsistentRead":true`)
	if encode(t, projected) != `{"ConsumedCapacity":{"CapacityUnits":1,"ReadCapacityUnits":1,"TableName":"tbl"},"Count":1,"Items":[{"sk":{"N":"1"}}],"ScannedCount":1}` {
		t.Errorf("projected = %s", encode(t, projected))
	}
	count := e.query(t, `"KeyConditionExpression":"pk = :a","ExpressionAttributeValues":{":a":{"S":"a"}},"Select":"COUNT"`)
	if encode(t, count) != `{"Count":12,"ScannedCount":12}` {
		t.Errorf("count = %s", encode(t, count))
	}
	all := e.query(t, `"KeyConditionExpression":"pk = :a AND sk = :one","ExpressionAttributeValues":{":a":{"S":"a"},":one":{"N":"1"}},"Select":"ALL_ATTRIBUTES"`)
	if len(all.Items) != 1 || len(all.Items[0]) != 3 {
		t.Errorf("all attributes = %s", encode(t, all))
	}
}

func TestPagesStopAtOneMegabyte(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "N")
	big := strings.Repeat("x", 300*1024)
	for i := 1; i <= 5; i++ {
		e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"a"},"sk":{"N":"%d"},"v":{"S":"%s"}}`, i, big))
	}
	out := e.query(t, `"KeyConditionExpression":"pk = :a","ExpressionAttributeValues":{":a":{"S":"a"}}`)
	// The page ends with the item that crosses 1 MB.
	if sortKeys(t, out.Items) != "1,2,3,4" || encode(t, out.LastEvaluatedKey) != `{"pk":{"S":"a"},"sk":{"N":"4"}}` {
		t.Errorf("page = %s, next %s", sortKeys(t, out.Items), encode(t, out.LastEvaluatedKey))
	}
}

func TestPageEndsAtExactlyOneMegabyte(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "N")
	// Each item is pk (3 bytes) + sk (4) + v (1 + its length), so these three, each under
	// the 400 KB item limit, fill 1 MB exactly.
	third := maxPageBytes / 3
	for i, size := range []int{third, third, maxPageBytes - 2*third} {
		e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"a"},"sk":{"N":"%d"},"v":{"S":"%s"}}`, i+1, strings.Repeat("x", size-8)))
	}
	e.put(t, "tbl", `{"pk":{"S":"a"},"sk":{"N":"4"}}`)
	out := e.query(t, `"KeyConditionExpression":"pk = :a","ExpressionAttributeValues":{":a":{"S":"a"}}`)
	if sortKeys(t, out.Items) != "1,2,3" || out.LastEvaluatedKey == nil {
		t.Errorf("page = %s, next %s", sortKeys(t, out.Items), encode(t, out.LastEvaluatedKey))
	}
	one := e.query(t, `"KeyConditionExpression":"pk = :a","ExpressionAttributeValues":{":a":{"S":"a"}},"Limit":1`)
	if sortKeys(t, one.Items) != "1" {
		t.Errorf("Limit 1 = %s", sortKeys(t, one.Items))
	}
}

func TestQueryValidation(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 1)
	e.createTable(t, "sss", "S", "")
	values := `"ExpressionAttributeValues":{":a":{"S":"a"}}`
	kc := `"KeyConditionExpression":"pk = :a",` + values
	for _, tc := range []struct{ in, typ, want string }{
		{`{"TableName":"tbl",` + kc + `,"KeyConditions":{}}`, notImplemented, "Legacy parameters"},
		{`{"TableName":"tbl",` + kc + `,"QueryFilter":{}}`, notImplemented, "Legacy parameters"},
		{`{"TableName":"tbl",` + kc + `,"AttributesToGet":["pk"]}`, notImplemented, "Legacy parameters"},
		{`{"TableName":"tbl",` + kc + `,"ConditionalOperator":"OR"}`, notImplemented, "Legacy parameters"},
		{`{"TableName":"tbl",` + kc + `,"ReturnConsumedCapacity":"X"}`, validationError, "returnConsumedCapacity"},
		{`{"TableName":"missing",` + kc + `}`, "ResourceNotFoundException", "not found"},
		{`{"TableName":"tbl",` + kc + `,"IndexName":"byDate"}`, validationError, "does not have the specified index: byDate"},
		{`{"TableName":"tbl",` + kc + `,"Limit":0}`, validationError, "'0' at 'limit'"},
		{`{"TableName":"tbl",` + kc + `,"Select":"COUNT","ProjectionExpression":"pk"}`, validationError, "only the COUNT"},
		{`{"TableName":"tbl",` + kc + `,"Select":"ALL_ATTRIBUTES","ProjectionExpression":"pk"}`, validationError, "ALL_ATTRIBUTES"},
		{`{"TableName":"tbl",` + kc + `,"Select":"ALL_PROJECTED_ATTRIBUTES"}`, validationError, "only when Querying using an IndexName"},
		{`{"TableName":"tbl",` + kc + `,"Select":"SOME"}`, validationError, "'SOME' at 'select'"},
		{`{"TableName":"tbl",` + values + `}`, validationError, "ExpressionAttributeValues can only be specified"},
		{`{"TableName":"tbl",` + kc + `,"FilterExpression":"x ="}`, validationError, "Invalid FilterExpression"},
		{`{"TableName":"tbl",` + kc + `,"ProjectionExpression":"x,"}`, validationError, "Invalid ProjectionExpression"},
		{`{"TableName":"tbl"}`, validationError, "KeyConditionExpression parameter must be specified"},
		{`{"TableName":"tbl","KeyConditionExpression":"pk = :a OR pk = :a",` + values + `}`, validationError, "Invalid operator used in KeyConditionExpression: OR"},
		{`{"TableName":"tbl",` + kc + `,"ExpressionAttributeNames":{"#u":"u"}}`, validationError, "unused in expressions: keys: {#u}"},
		{`{"TableName":"tbl","KeyConditionExpression":"pk = :n","ExpressionAttributeValues":{":n":{"N":"1"}}}`, validationError, "Condition parameter type does not match schema type"},
		{`{"TableName":"tbl","KeyConditionExpression":"pk = :e","ExpressionAttributeValues":{":e":{"S":""}}}`, validationError, "Condition parameter type does not match schema type"},
		{`{"TableName":"tbl","KeyConditionExpression":"pk = :a AND sk = :s","ExpressionAttributeValues":{":a":{"S":"a"},":s":{"S":"x"}}}`, validationError, "Condition parameter type does not match schema type"},
		{`{"TableName":"tbl","KeyConditionExpression":"pk = :a AND sk BETWEEN :n AND :s","ExpressionAttributeValues":{":a":{"S":"a"},":n":{"N":"1"},":s":{"S":"x"}}}`, validationError, "Condition parameter type does not match schema type"},
		{`{"TableName":"tbl","KeyConditionExpression":"pk = :a AND begins_with(sk, :s)","ExpressionAttributeValues":{":a":{"S":"a"},":s":{"S":"1"}}}`, validationError, "Condition parameter type does not match schema type"},
		{`{"TableName":"sss","KeyConditionExpression":"pk = :a AND sk = :a",` + values + `}`, validationError, "Query key condition not supported"},
		{`{"TableName":"tbl",` + kc + `,"ExclusiveStartKey":{"pk":{"S":"a"}}}`, validationError, "The provided starting key is invalid: The provided key element does not match the schema"},
		{`{"TableName":"tbl",` + kc + `,"ExclusiveStartKey":{"pk":{"S":"b"},"sk":{"N":"1"}}}`, validationError, "does not match the range key predicate"},
	} {
		_, err := e.s.Query(e.ctx, decode[gen.QueryInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
}

func TestQueryBeginsWithOnANumberKey(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 1)
	_, err := e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"tbl","KeyConditionExpression":"pk = :a AND begins_with(sk, :s)","ExpressionAttributeValues":{":a":{"S":"a"},":s":{"B":"AQ=="}}}`))
	wantError(t, err, validationError, "Condition parameter type does not match schema type")
	// A number sort key never supports begins_with, whatever the operand.
	e.createTable(t, "nums", "S", "N")
	_, err = e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"nums","KeyConditionExpression":"pk = :a AND begins_with(sk, :n)","ExpressionAttributeValues":{":a":{"S":"a"},":n":{"N":"1"}}}`))
	wantError(t, err, validationError, "Invalid KeyConditionExpression: Incorrect operand type for operator or function; operator or function: begins_with, operand type: N")
}

func (e *env) scan(t testing.TB, in string) *gen.ScanOutput {
	t.Helper()
	out, err := e.s.Scan(e.ctx, decode[gen.ScanInput](t, `{"TableName":"tbl"`+in+`}`))
	if err != nil {
		t.Fatalf("%s: %v", in, err)
	}
	return out
}

func TestScan(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 5)
	all := e.scan(t, ``)
	if *all.Count != 10 || *all.ScannedCount != 10 || all.LastEvaluatedKey != nil {
		t.Fatalf("scan = %s", encode(t, all))
	}
	// Pages resume after the last key, across partitions.
	seen := 0
	start := ""
	for range 10 {
		out := e.scan(t, `,"Limit":3`+start)
		seen += int(*out.Count)
		if out.LastEvaluatedKey == nil {
			break
		}
		start = `,"ExclusiveStartKey":` + encode(t, out.LastEvaluatedKey)
	}
	if seen != 10 {
		t.Errorf("paged scan saw %d items", seen)
	}
	filtered := e.scan(t, `,"FilterExpression":"even = :t","ExpressionAttributeValues":{":t":{"BOOL":true}},"ProjectionExpression":"pk","ReturnConsumedCapacity":"TOTAL"`)
	if *filtered.Count != 4 || *filtered.ScannedCount != 10 || len(filtered.Items[0]) != 1 || *filtered.ConsumedCapacity.CapacityUnits != 0.5 {
		t.Errorf("filtered = %s", encode(t, filtered))
	}
	total := int32(0)
	for segment := range 3 {
		total += *e.scan(t, fmt.Sprintf(`,"Segment":%d,"TotalSegments":3`, segment)).Count
	}
	if total != 10 {
		t.Errorf("segments found %d items", total)
	}
}

func TestScanValidation(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 1)
	for _, tc := range []struct{ in, typ, want string }{
		{`{"TableName":"tbl","ScanFilter":{}}`, notImplemented, "Legacy parameters"},
		{`{"TableName":"tbl","ExpressionAttributeNames":{"#n":"n"},"ProjectionExpression":"pk"}`, validationError, "unused in expressions: keys: {#n}"},
		{`{"TableName":"tbl","Segment":0}`, validationError, "TotalSegments parameter is required"},
		{`{"TableName":"tbl","TotalSegments":2}`, validationError, "Segment parameter is required"},
		{`{"TableName":"tbl","Segment":0,"TotalSegments":0}`, validationError, "'0' at 'totalSegments'"},
		{`{"TableName":"tbl","Segment":0,"TotalSegments":1000001}`, validationError, "'1000001' at 'totalSegments'"},
		{`{"TableName":"tbl","Segment":2,"TotalSegments":2}`, validationError, "Segment: 2 is not less than TotalSegments: 2"},
		{`{"TableName":"tbl","Segment":-1,"TotalSegments":2}`, validationError, "Segment: -1 is not less than TotalSegments: 2"},
		{`{"TableName":"tbl","ExclusiveStartKey":{"pk":{"N":"1"},"sk":{"N":"1"}}}`, validationError, "The provided starting key is invalid"},
		{`{"TableName":"missing"}`, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.s.Scan(e.ctx, decode[gen.ScanInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	if out := e.scan(t, `,"Segment":0,"TotalSegments":1`); *out.ScannedCount != 2 {
		t.Errorf("one segment = %s", encode(t, out))
	}
	if out := e.scan(t, `,"Segment":0,"TotalSegments":1000000`); *out.ScannedCount > 2 {
		t.Errorf("largest TotalSegments = %s", encode(t, out))
	}
}

func TestReadDatabaseFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	e.seed(t, 1)
	// A row whose item can't be read, then no items table at all.
	e.sabotage(t, `ALTER TABLE items RENAME TO old_items; CREATE TABLE items (table_id, hk, rk, segment, size, item);
		INSERT INTO items SELECT table_id, hk, rk, segment, size, NULL FROM old_items`)
	_, err := e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"tbl","KeyConditionExpression":"pk = :a","ExpressionAttributeValues":{":a":{"S":"a"}}}`))
	wantInternal(t, err)
	_, err = e.s.Scan(e.ctx, decode[gen.ScanInput](t, `{"TableName":"tbl"}`))
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE items`)
	_, err = e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"tbl","KeyConditionExpression":"pk = :a","ExpressionAttributeValues":{":a":{"S":"a"}}}`))
	wantInternal(t, err)
	_, err = e.s.Scan(e.ctx, decode[gen.ScanInput](t, `{"TableName":"tbl"}`))
	wantInternal(t, err)
}
