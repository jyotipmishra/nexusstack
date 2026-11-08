package dynamodb

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

// ordersTable is keyed by customer and order, with a global index by status and date that
// keeps only keys and the total, and a local index by date that keeps everything.
const ordersTable = `{
	"TableName":"orders",
	"AttributeDefinitions":[
		{"AttributeName":"customer","AttributeType":"S"},{"AttributeName":"order","AttributeType":"N"},
		{"AttributeName":"status","AttributeType":"S"},{"AttributeName":"date","AttributeType":"S"}],
	"KeySchema":[{"AttributeName":"customer","KeyType":"HASH"},{"AttributeName":"order","KeyType":"RANGE"}],
	"GlobalSecondaryIndexes":[{"IndexName":"byStatus","KeySchema":[{"AttributeName":"status","KeyType":"HASH"},{"AttributeName":"date","KeyType":"RANGE"}],
		"Projection":{"ProjectionType":"INCLUDE","NonKeyAttributes":["total"]}}],
	"LocalSecondaryIndexes":[{"IndexName":"byDate","KeySchema":[{"AttributeName":"customer","KeyType":"HASH"},{"AttributeName":"date","KeyType":"RANGE"}],
		"Projection":{"ProjectionType":"KEYS_ONLY"}}],
	"BillingMode":"PAY_PER_REQUEST"
}`

func (e *env) orders(t testing.TB) {
	t.Helper()
	if _, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, ordersTable)); err != nil {
		t.Fatal(err)
	}
	for i, o := range []struct{ customer, status, date string }{
		{"c1", "open", "2026-01-03"}, {"c1", "open", "2026-01-01"}, {"c2", "open", "2026-01-02"},
		{"c2", "shipped", "2026-01-04"}, {"c3", "open", "2026-01-02"}, {"c3", "", ""},
	} {
		item := fmt.Sprintf(`{"customer":{"S":"%s"},"order":{"N":"%d"},"total":{"N":"%d"},"note":{"S":"n%d"}`, o.customer, i+1, (i+1)*10, i+1)
		if o.status != "" {
			item += fmt.Sprintf(`,"status":{"S":"%s"},"date":{"S":"%s"}`, o.status, o.date)
		}
		e.put(t, "orders", item+"}")
	}
}

func (e *env) queryOrders(t testing.TB, in string) *gen.QueryOutput {
	t.Helper()
	out, err := e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"orders",`+in+`}`))
	if err != nil {
		t.Fatalf("%s: %v", in, err)
	}
	return out
}

func orderNumbers(items []map[string]gen.AttributeValue) string {
	var out []string
	for _, item := range items {
		out = append(out, *item["order"].N)
	}
	return strings.Join(out, ",")
}

func TestGlobalIndexQuery(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	out := e.queryOrders(t, `"IndexName":"byStatus","KeyConditionExpression":"#s = :open","ExpressionAttributeNames":{"#s":"status"},"ExpressionAttributeValues":{":open":{"S":"open"}}`)
	// Ordered by date, then by table key for the two on the same date; c3's second order has
	// no status, so the sparse index leaves it out.
	if orderNumbers(out.Items) != "2,3,5,1" || *out.Count != 4 {
		t.Fatalf("query = %s", encode(t, out))
	}
	// INCLUDE keeps the keys and total, not the note.
	if got := encode(t, out.Items[0]); got != `{"customer":{"S":"c1"},"date":{"S":"2026-01-01"},"order":{"N":"2"},"status":{"S":"open"},"total":{"N":"20"}}` {
		t.Errorf("projected item = %s", got)
	}
	// A filter sees only what the index holds.
	filtered := e.queryOrders(t, `"IndexName":"byStatus","KeyConditionExpression":"#s = :open","FilterExpression":"attribute_exists(note) OR total > :t",
		"ExpressionAttributeNames":{"#s":"status"},"ExpressionAttributeValues":{":open":{"S":"open"},":t":{"N":"25"}}`)
	if orderNumbers(filtered.Items) != "3,5" {
		t.Errorf("filtered = %s", encode(t, filtered))
	}
	ranged := e.queryOrders(t, `"IndexName":"byStatus","KeyConditionExpression":"#s = :open AND #d BETWEEN :a AND :b","ScanIndexForward":false,
		"ExpressionAttributeNames":{"#s":"status","#d":"date"},"ExpressionAttributeValues":{":open":{"S":"open"},":a":{"S":"2026-01-02"},":b":{"S":"2026-01-03"}}`)
	if orderNumbers(ranged.Items) != "1,5,3" {
		t.Errorf("ranged = %s", encode(t, ranged))
	}
	projected := e.queryOrders(t, `"IndexName":"byStatus","KeyConditionExpression":"#s = :open","ProjectionExpression":"#o, note","Select":"SPECIFIC_ATTRIBUTES",
		"ExpressionAttributeNames":{"#s":"status","#o":"order"},"ExpressionAttributeValues":{":open":{"S":"open"}},"Limit":1`)
	if encode(t, projected.Items) != `[{"order":{"N":"2"}}]` {
		t.Errorf("projection expression = %s", encode(t, projected.Items))
	}
	count := e.queryOrders(t, `"IndexName":"byStatus","KeyConditionExpression":"#s = :open","Select":"COUNT","ExpressionAttributeNames":{"#s":"status"},"ExpressionAttributeValues":{":open":{"S":"open"}}`)
	if *count.Count != 4 || count.Items != nil {
		t.Errorf("count = %s", encode(t, count))
	}
}

func TestIndexPagesResumeBetweenEqualIndexKeys(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	for _, direction := range []string{"true", "false"} {
		var got []string
		start := ""
		for range 10 {
			out := e.queryOrders(t, `"IndexName":"byStatus","KeyConditionExpression":"#s = :open","ExpressionAttributeNames":{"#s":"status"},
				"ExpressionAttributeValues":{":open":{"S":"open"}},"Limit":1,"ScanIndexForward":`+direction+start)
			got = append(got, orderNumbers(out.Items))
			if out.LastEvaluatedKey == nil {
				break
			}
			// The key holds the table's and the index's key attributes.
			if len(out.LastEvaluatedKey) != 4 {
				t.Fatalf("LastEvaluatedKey = %s", encode(t, out.LastEvaluatedKey))
			}
			start = `,"ExclusiveStartKey":` + encode(t, out.LastEvaluatedKey)
		}
		want := "2,3,5,1,"
		if direction == "false" {
			want = "1,5,3,2,"
		}
		if strings.Join(got, ",") != want {
			t.Errorf("forward %s: pages = %v", direction, got)
		}
	}
}

func TestLocalIndexQuery(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	keys := e.queryOrders(t, `"IndexName":"byDate","KeyConditionExpression":"customer = :c","ExpressionAttributeValues":{":c":{"S":"c1"}}`)
	if encode(t, keys.Items) != `[{"customer":{"S":"c1"},"date":{"S":"2026-01-01"},"order":{"N":"2"}},{"customer":{"S":"c1"},"date":{"S":"2026-01-03"},"order":{"N":"1"}}]` {
		t.Errorf("KEYS_ONLY = %s", encode(t, keys.Items))
	}
	// A local index fetches the rest of the item from the table when asked.
	all := e.queryOrders(t, `"IndexName":"byDate","KeyConditionExpression":"customer = :c","Select":"ALL_ATTRIBUTES","ConsistentRead":true,"ExpressionAttributeValues":{":c":{"S":"c1"}}`)
	if len(all.Items) != 2 || all.Items[0]["note"].S == nil {
		t.Errorf("ALL_ATTRIBUTES = %s", encode(t, all.Items))
	}
	filtered := e.queryOrders(t, `"IndexName":"byDate","KeyConditionExpression":"customer = :c","FilterExpression":"note = :n","Select":"ALL_PROJECTED_ATTRIBUTES",
		"ExpressionAttributeValues":{":c":{"S":"c1"},":n":{"S":"n1"}}`)
	if orderNumbers(filtered.Items) != "1" || len(filtered.Items[0]) != 3 {
		t.Errorf("filter on a local index = %s", encode(t, filtered.Items))
	}
}

func TestIndexScan(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	all, err := e.s.Scan(e.ctx, decode[gen.ScanInput](t, `{"TableName":"orders","IndexName":"byStatus"}`))
	if err != nil || *all.Count != 5 {
		t.Fatalf("scan = %s, %v", encode(t, all), err)
	}
	seen, start := 0, ""
	for range 10 {
		out, err := e.s.Scan(e.ctx, decode[gen.ScanInput](t, `{"TableName":"orders","IndexName":"byStatus","Limit":2`+start+`}`))
		if err != nil {
			t.Fatal(err)
		}
		seen += int(*out.Count)
		if out.LastEvaluatedKey == nil {
			break
		}
		start = `,"ExclusiveStartKey":` + encode(t, out.LastEvaluatedKey)
	}
	total := int32(0)
	for segment := range 2 {
		out, err := e.s.Scan(e.ctx, decode[gen.ScanInput](t, fmt.Sprintf(`{"TableName":"orders","IndexName":"byStatus","Segment":%d,"TotalSegments":2}`, segment)))
		if err != nil {
			t.Fatal(err)
		}
		total += *out.Count
	}
	if seen != 5 || total != 5 {
		t.Errorf("paged scan saw %d, segments saw %d", seen, total)
	}
}

func TestIndexReadValidation(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	status := `"ExpressionAttributeNames":{"#s":"status"},"ExpressionAttributeValues":{":open":{"S":"open"}}`
	for _, tc := range []struct{ in, want string }{
		{`"IndexName":"nope","KeyConditionExpression":"customer = :c","ExpressionAttributeValues":{":c":{"S":"c1"}}`, "does not have the specified index: nope"},
		{`"IndexName":"byStatus","KeyConditionExpression":"#s = :open","ConsistentRead":true,` + status, "Consistent reads are not supported on global secondary indexes"},
		{`"IndexName":"byStatus","KeyConditionExpression":"#s = :open","Select":"ALL_ATTRIBUTES",` + status, "Select type ALL_ATTRIBUTES is not supported for global secondary index byStatus"},
		{`"IndexName":"byStatus","KeyConditionExpression":"#s = :open","Select":"ALL_PROJECTED_ATTRIBUTES","ProjectionExpression":"total",` + status, "ALL_PROJECTED_ATTRIBUTES"},
		{`"IndexName":"byStatus","KeyConditionExpression":"customer = :c","ExpressionAttributeValues":{":c":{"S":"c1"}}`, "Query key condition not supported"},
		{`"IndexName":"byStatus","KeyConditionExpression":"#s = :open",` + status + `,"ExclusiveStartKey":{"customer":{"S":"c1"},"order":{"N":"1"}}`, "The provided starting key is invalid: The provided key element does not match the schema"},
		{`"IndexName":"byStatus","KeyConditionExpression":"#s = :open",` + status + `,"ExclusiveStartKey":{"customer":{"S":"c1"},"order":{"N":"1"},"status":{"S":"open"},"other":{"S":"x"}}`, "does not match the schema"},
		{`"IndexName":"byStatus","KeyConditionExpression":"#s = :open",` + status + `,"ExclusiveStartKey":{"customer":{"S":"c1"},"order":{"N":"1"},"status":{"N":"1"},"date":{"S":"d"}}`, "Type mismatch for Index Key status"},
		{`"IndexName":"byStatus","KeyConditionExpression":"#s = :open",` + status + `,"ExclusiveStartKey":{"customer":{"S":"c1"},"order":{"S":"1"},"status":{"S":"open"},"date":{"S":"d"}}`, "Type mismatch for key order"},
		{`"IndexName":"byStatus","KeyConditionExpression":"#s = :open",` + status + `,"ExclusiveStartKey":{"customer":{"S":"c1"},"order":{"N":"x"},"status":{"S":"open"},"date":{"S":"d"}}`, "cannot be converted into a number"},
		{`"IndexName":"byStatus","KeyConditionExpression":"#s = :open",` + status + `,"ExclusiveStartKey":{"customer":{"S":"c1"},"order":{"N":"1"},"status":{"S":"shipped"},"date":{"S":"d"}}`, "does not match the range key predicate"},
	} {
		_, err := e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"orders",`+tc.in+`}`))
		wantError(t, err, validationError, tc.want)
	}
}

func TestIndexKeysAreCheckedOnWrite(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	for _, tc := range []struct{ item, want string }{
		{`{"customer":{"S":"c9"},"order":{"N":"1"},"status":{"N":"1"},"date":{"S":"d"}}`, "Type mismatch for Index Key status Expected: S Actual: N IndexName: byStatus"},
		{`{"customer":{"S":"c9"},"order":{"N":"1"},"status":{"S":""},"date":{"S":"d"}}`, "cannot contain an empty string value. IndexName: byStatus, IndexKey: status"},
		{`{"customer":{"S":"c9"},"order":{"N":"1"},"date":{"B":"AQ=="}}`, "Type mismatch for Index Key date Expected: S Actual: B IndexName: byDate"},
	} {
		_, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"orders","Item":`+tc.item+`}`))
		wantError(t, err, validationError, tc.want)
	}
	_, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"orders","Key":{"customer":{"S":"c1"},"order":{"N":"1"}},
		"UpdateExpression":"SET #s = :n","ExpressionAttributeNames":{"#s":"status"},"ExpressionAttributeValues":{":n":{"N":"1"}}}`))
	wantError(t, err, validationError, "Type mismatch for Index Key status")
}

func TestIndexesFollowItemChanges(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	open := `"IndexName":"byStatus","KeyConditionExpression":"#s = :v","ExpressionAttributeNames":{"#s":"status"},"ExpressionAttributeValues":{":v":{"S":"%s"}}`
	// Moving an order to shipped moves it between partitions of the index.
	_, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"orders","Key":{"customer":{"S":"c1"},"order":{"N":"1"}},
		"UpdateExpression":"SET #s = :v","ExpressionAttributeNames":{"#s":"status"},"ExpressionAttributeValues":{":v":{"S":"shipped"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := orderNumbers(e.queryOrders(t, fmt.Sprintf(open, "shipped")).Items); got != "1,4" {
		t.Errorf("shipped = %s", got)
	}
	// Removing the key attribute takes the item out of the index.
	_, err = e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"orders","Key":{"customer":{"S":"c2"},"order":{"N":"4"}},"UpdateExpression":"REMOVE #s","ExpressionAttributeNames":{"#s":"status"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"orders","Key":{"customer":{"S":"c1"},"order":{"N":"2"}}}`)); err != nil {
		t.Fatal(err)
	}
	if got := orderNumbers(e.queryOrders(t, fmt.Sprintf(open, "shipped")).Items); got != "1" {
		t.Errorf("shipped after removing c2's = %s", got)
	}
	if got := orderNumbers(e.queryOrders(t, fmt.Sprintf(open, "open")).Items); got != "3,5" {
		t.Errorf("open after deleting c1's = %s", got)
	}
	var entries int
	if err := e.s.db.QueryRow(`SELECT COUNT(*) FROM index_items`).Scan(&entries); err != nil || entries != 3+4 {
		t.Errorf("%d index entries, %v", entries, err)
	}
}

func TestDescribeTableShowsIndexes(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	out, err := e.s.DescribeTable(e.ctx, &gen.DescribeTableInput{TableName: "orders"})
	if err != nil {
		t.Fatal(err)
	}
	d := out.Table
	if len(d.AttributeDefinitions) != 4 || len(d.GlobalSecondaryIndexes) != 1 || len(d.LocalSecondaryIndexes) != 1 {
		t.Fatalf("description = %s", encode(t, d))
	}
	g, l := d.GlobalSecondaryIndexes[0], d.LocalSecondaryIndexes[0]
	if g.IndexArn != "arn:aws:dynamodb:us-east-1:111:table/orders/index/byStatus" || g.IndexStatus != "ACTIVE" || *g.ItemCount != 5 ||
		g.Projection.ProjectionType != "INCLUDE" || g.Projection.NonKeyAttributes[0] != "total" || *g.Backfilling {
		t.Errorf("global index = %s", encode(t, g))
	}
	if l.IndexName != "byDate" || *l.ItemCount != 5 || *l.IndexSizeBytes == 0 || l.KeySchema[1].AttributeName != "date" {
		t.Errorf("local index = %s", encode(t, l))
	}
	// Deleting the table removes its index entries too.
	if _, err := e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "orders"}); err != nil {
		t.Fatal(err)
	}
	var entries int
	if err := e.s.db.QueryRow(`SELECT COUNT(*) FROM index_items`).Scan(&entries); err != nil || entries != 0 {
		t.Errorf("%d index entries remain, %v", entries, err)
	}
}

func TestCreateTableIndexValidation(t *testing.T) {
	e := newEnv(t)
	defs := func(names ...string) string {
		var out []string
		for _, n := range names {
			out = append(out, `{"AttributeName":"`+n+`","AttributeType":"S"}`)
		}
		return `"AttributeDefinitions":[` + strings.Join(out, ",") + `]`
	}
	schema := `"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"},{"AttributeName":"sk","KeyType":"RANGE"}]`
	hashOnly := `"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}]`
	gsi := func(name, key, projection string) string {
		return `{"IndexName":"` + name + `","KeySchema":[{"AttributeName":"` + key + `","KeyType":"HASH"}],"Projection":` + projection + `}`
	}
	lsi := func(name, hash, rng string) string {
		return `{"IndexName":"` + name + `","KeySchema":[{"AttributeName":"` + hash + `","KeyType":"HASH"},{"AttributeName":"` + rng + `","KeyType":"RANGE"}],"Projection":{"ProjectionType":"ALL"}}`
	}
	all := `{"ProjectionType":"ALL"}`
	many := func(n int, f func(i int) string) string {
		var out []string
		for i := range n {
			out = append(out, f(i))
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct{ in, want string }{
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[` + gsi("ix", "g", all) + `]`, "at 'indexName'"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[` + gsi("byG", "nope", all) + `]`, "Some index key attributes are not defined"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[{"IndexName":"byG","KeySchema":[{"AttributeName":"g","KeyType":"HASH"}]}]`, "Projection must be specified for index: byG"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[` + gsi("byG", "g", `{"ProjectionType":"SOME"}`) + `]`, "projection.projectionType"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[` + gsi("byG", "g", `{"ProjectionType":"ALL","NonKeyAttributes":["x"]}`) + `]`, "ProjectionType is ALL, but NonKeyAttributes is specified"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[` + gsi("byG", "g", `{"ProjectionType":"INCLUDE"}`) + `]`, "NonKeyAttributes must be specified"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[` + gsi("byG", "g", all) + `,` + gsi("byG", "g", all) + `]`, "Duplicate index name: byG"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[{"IndexName":"byG","KeySchema":[{"AttributeName":"g","KeyType":"HASH"}],"Projection":` + all + `,"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1}}]`, "should not be specified for index: byG when BillingMode is PAY_PER_REQUEST"},
		{defs("pk", "sk", "g") + `,` + schema + `,"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1},"GlobalSecondaryIndexes":[` + gsi("byG", "g", all) + `]`, "ProvisionedThroughput must be specified for index: byG"},
		{defs("pk", "sk", "g") + `,` + schema + `,"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1},"GlobalSecondaryIndexes":[{"IndexName":"byG","KeySchema":[{"AttributeName":"g","KeyType":"HASH"}],"Projection":` + all + `,"ProvisionedThroughput":{"ReadCapacityUnits":0,"WriteCapacityUnits":1}}]`, "ProvisionedThroughput must be specified for index: byG"},
		{defs("pk", "g") + `,` + hashOnly + `,"BillingMode":"PAY_PER_REQUEST","LocalSecondaryIndexes":[` + lsi("byG", "pk", "g") + `]`, "does not have a range key, which is required when specifying a LocalSecondaryIndex"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","LocalSecondaryIndexes":[` + lsi("byG", "g", "sk") + `]`, "does not have the same leading hash key"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","LocalSecondaryIndexes":[{"IndexName":"byG","KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"Projection":` + all + `}]`, "does not have the same leading hash key"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","LocalSecondaryIndexes":[{"IndexName":"byG","KeySchema":[{"AttributeName":"pk","KeyType":"RANGE"}],"Projection":` + all + `}]`, "not a HASH key type"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","LocalSecondaryIndexes":[` + many(6, func(i int) string { return lsi(fmt.Sprintf("lsi%d", i), "pk", "g") }) + `]`, "LocalSecondaryIndexes exceeds per-table limit of 5"},
		{defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[` + many(21, func(i int) string { return gsi(fmt.Sprintf("gsi%d", i), "g", all) }) + `]`, "GlobalSecondaryIndexes exceeds per-table limit of 20"},
		{defs("pk", "sk", "g", "unused") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[` + gsi("byG", "g", all) + `]`, "Some AttributeDefinitions are not used"},
	} {
		_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{"TableName":"bad",`+tc.in+`}`))
		wantError(t, err, validationError, tc.want)
	}
	// The limits themselves are allowed.
	in := `{"TableName":"max",` + defs("pk", "sk", "g") + `,` + schema + `,"BillingMode":"PAY_PER_REQUEST",
		"LocalSecondaryIndexes":[` + many(5, func(i int) string { return lsi(fmt.Sprintf("lsi%d", i), "pk", "g") }) + `],
		"GlobalSecondaryIndexes":[` + many(20, func(i int) string { return gsi(fmt.Sprintf("gsi%d", i), "g", all) }) + `]}`
	if _, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, in)); err != nil {
		t.Fatalf("5 local and 20 global indexes: %v", err)
	}
}

func (e *env) updateTable(t testing.TB, in string) (*gen.UpdateTableOutput, error) {
	t.Helper()
	return e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"orders",`+in+`}`))
}

func TestUpdateTableCreatesAndDeletesGlobalIndexes(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	// One order has a total of the wrong type for the new index, so the backfill leaves it out.
	e.put(t, "orders", `{"customer":{"S":"c9"},"order":{"N":"9"},"total":{"S":"ten"}}`)
	out, err := e.updateTable(t, `"AttributeDefinitions":[{"AttributeName":"total","AttributeType":"N"},{"AttributeName":"customer","AttributeType":"S"}],
		"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"byTotal","KeySchema":[{"AttributeName":"total","KeyType":"HASH"}],"Projection":{"ProjectionType":"KEYS_ONLY"}}}]`)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(out.TableDescription.GlobalSecondaryIndexes); n != 2 || *out.TableDescription.GlobalSecondaryIndexes[1].ItemCount != 6 {
		t.Fatalf("after create = %s", encode(t, out.TableDescription.GlobalSecondaryIndexes))
	}
	got := e.queryOrders(t, `"IndexName":"byTotal","KeyConditionExpression":"total = :t","ExpressionAttributeValues":{":t":{"N":"30"}}`)
	if orderNumbers(got.Items) != "3" {
		t.Errorf("new index = %s", encode(t, got))
	}
	// New items go into the new index too.
	e.put(t, "orders", `{"customer":{"S":"c8"},"order":{"N":"8"},"total":{"N":"30"}}`)
	got = e.queryOrders(t, `"IndexName":"byTotal","KeyConditionExpression":"total = :t","ExpressionAttributeValues":{":t":{"N":"30"}}`)
	if orderNumbers(got.Items) != "3,8" {
		t.Errorf("after a put = %s", encode(t, got))
	}
	// An index that projects everything returns whole items.
	_, err = e.updateTable(t, `"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"byNote","KeySchema":[{"AttributeName":"note","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}}],
		"AttributeDefinitions":[{"AttributeName":"note","AttributeType":"S"}]`)
	if err != nil {
		t.Fatal(err)
	}
	whole := e.queryOrders(t, `"IndexName":"byNote","KeyConditionExpression":"note = :n","Select":"ALL_ATTRIBUTES","ExpressionAttributeValues":{":n":{"S":"n4"}}`)
	if len(whole.Items) != 1 || len(whole.Items[0]) != 6 {
		t.Errorf("ALL projection = %s", encode(t, whole.Items))
	}
	out, err = e.updateTable(t, `"GlobalSecondaryIndexUpdates":[{"Delete":{"IndexName":"byStatus"}}]`)
	if err != nil || len(out.TableDescription.GlobalSecondaryIndexes) != 2 {
		t.Fatalf("after delete = %s, %v", encode(t, out), err)
	}
	var entries int
	if err := e.s.db.QueryRow(`SELECT COUNT(*) FROM index_items WHERE idx = 'byStatus'`).Scan(&entries); err != nil || entries != 0 {
		t.Errorf("%d entries remain, %v", entries, err)
	}
	_, err = e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"orders","IndexName":"byStatus","KeyConditionExpression":"customer = :c","ExpressionAttributeValues":{":c":{"S":"c1"}}}`))
	wantError(t, err, validationError, "does not have the specified index")
}

func TestUpdateTableFindsTheFirstIndex(t *testing.T) {
	e := newEnv(t)
	_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{"TableName":"orders","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"},{"AttributeName":"g","AttributeType":"S"}],
		"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1},
		"GlobalSecondaryIndexes":[{"IndexName":"first","KeySchema":[{"AttributeName":"g","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"},"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.updateTable(t, `"GlobalSecondaryIndexUpdates":[{"Update":{"IndexName":"first","ProvisionedThroughput":{"ReadCapacityUnits":4,"WriteCapacityUnits":4}}}]`)
	if err != nil || *out.TableDescription.GlobalSecondaryIndexes[0].ProvisionedThroughput.ReadCapacityUnits != 4 {
		t.Fatalf("update = %s, %v", encode(t, out), err)
	}
	if out, err = e.updateTable(t, `"GlobalSecondaryIndexUpdates":[{"Delete":{"IndexName":"first"}}]`); err != nil || out.TableDescription.GlobalSecondaryIndexes != nil {
		t.Fatalf("delete = %s, %v", encode(t, out), err)
	}
	// Two deletes in one call are refused like two creates.
	_, err = e.updateTable(t, `"GlobalSecondaryIndexUpdates":[{"Delete":{"IndexName":"a"}},{"Delete":{"IndexName":"b"}}]`)
	wantError(t, err, "LimitExceededException", "Only 1 online index")
}

func TestUpdateTableSettings(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	out, err := e.updateTable(t, `"BillingMode":"PROVISIONED","ProvisionedThroughput":{"ReadCapacityUnits":5,"WriteCapacityUnits":6},"DeletionProtectionEnabled":true`)
	if err != nil {
		t.Fatal(err)
	}
	d := out.TableDescription
	if d.BillingModeSummary != nil || *d.ProvisionedThroughput.ReadCapacityUnits != 5 || !*d.DeletionProtectionEnabled ||
		*d.GlobalSecondaryIndexes[0].ProvisionedThroughput.WriteCapacityUnits != 6 {
		t.Fatalf("after switching to provisioned = %s", encode(t, d))
	}
	// Changing only the throughput keeps the mode; an index can get its own.
	out, err = e.updateTable(t, `"ProvisionedThroughput":{"ReadCapacityUnits":7,"WriteCapacityUnits":8},
		"GlobalSecondaryIndexUpdates":[{"Update":{"IndexName":"byStatus","ProvisionedThroughput":{"ReadCapacityUnits":2,"WriteCapacityUnits":3}}}]`)
	if err != nil || *out.TableDescription.ProvisionedThroughput.WriteCapacityUnits != 8 || *out.TableDescription.GlobalSecondaryIndexes[0].ProvisionedThroughput.ReadCapacityUnits != 2 {
		t.Fatalf("after changing throughput = %s, %v", encode(t, out), err)
	}
	// Naming the current provisioned mode alone keeps the throughput.
	out, err = e.updateTable(t, `"BillingMode":"PROVISIONED"`)
	if err != nil || *out.TableDescription.ProvisionedThroughput.ReadCapacityUnits != 7 {
		t.Fatalf("after naming the same mode = %s, %v", encode(t, out), err)
	}
	out, err = e.updateTable(t, `"BillingMode":"PAY_PER_REQUEST","DeletionProtectionEnabled":false,"SSESpecification":{"Enabled":true}`)
	if err != nil || out.TableDescription.BillingModeSummary == nil || *out.TableDescription.GlobalSecondaryIndexes[0].ProvisionedThroughput.ReadCapacityUnits != 0 {
		t.Fatalf("after switching back = %s, %v", encode(t, out), err)
	}
	if _, err := e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "orders"}); err != nil {
		t.Errorf("deletion protection is still on: %v", err)
	}
}

func TestUpdateTableValidation(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	create := func(name, attr, typ string) string {
		return `{"Create":{"IndexName":"` + name + `","KeySchema":[{"AttributeName":"` + attr + `","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}}`
	}
	defs := `"AttributeDefinitions":[{"AttributeName":"g","AttributeType":"S"}]`
	for _, tc := range []struct{ in, typ, want string }{
		{`"StreamSpecification":{"StreamEnabled":true}`, validationError, "StreamViewType must be set"},
		{`"ReplicaUpdates":[{}]`, validationError, "exactly one of Create, Update and Delete"},
		{`"ReplicaUpdates":[{"Create":{"RegionName":"us-west-2"},"Delete":{"RegionName":"us-west-2"}}]`, validationError, "exactly one of Create, Update and Delete"},
		{`"ReplicaUpdates":[{"Disassociate":{"RegionName":"us-west-2"}}]`, notImplemented, "Disassociating global table replicas"},
		{`"MultiRegionConsistency":"STRONG"`, notImplemented, "Multi-Region strong consistency"},
		{`"VectorIndexUpdates":[{}]`, validationError, "exactly one of Create and Delete"},
		{defs + `,"GlobalSecondaryIndexUpdates":[` + create("g1", "g", "S") + `,` + create("g2", "g", "S") + `]`, "LimitExceededException", "Only 1 online index"},
		{`"TableClass":""`, validationError, "At least one of"},
		{`"BillingMode":"FREE"`, validationError, "billingMode"},
		{`"BillingMode":"PROVISIONED"`, validationError, "must both be specified"},
		{defs + `,"GlobalSecondaryIndexUpdates":[` + create("byStatus", "g", "S") + `]`, validationError, "Attempting to create an index which already exists"},
		{`"GlobalSecondaryIndexUpdates":[` + create("byG", "g", "S") + `]`, validationError, "Some index key attributes are not defined"},
		{`"AttributeDefinitions":[{"AttributeName":"g","AttributeType":"X"}],"GlobalSecondaryIndexUpdates":[` + create("byG", "g", "S") + `]`, validationError, "[B, N, S]"},
		{`"AttributeDefinitions":[{"AttributeName":"status","AttributeType":"N"}],"GlobalSecondaryIndexUpdates":[` + create("byG", "status", "N") + `]`, validationError, "Cannot change the type of attribute status from S to N"},
		{defs + `,"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"byG","KeySchema":[{"AttributeName":"g","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"},"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1}}}]`, validationError, "should not be specified for index: byG"},
		{`"GlobalSecondaryIndexUpdates":[{"Delete":{"IndexName":"byDate"}}]`, "ResourceNotFoundException", "Index: byDate not found"},
		{`"GlobalSecondaryIndexUpdates":[{"Update":{"IndexName":"nope"}}]`, "ResourceNotFoundException", "Index: nope not found"},
		{`"GlobalSecondaryIndexUpdates":[{"Update":{"IndexName":"byStatus","ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1}}}]`, validationError, "should not be specified for index: byStatus"},
		{`"GlobalSecondaryIndexUpdates":[{}]`, validationError, "One of GlobalSecondaryIndexUpdate.Create, Update or Delete must be specified"},
	} {
		_, err := e.updateTable(t, tc.in)
		wantError(t, err, tc.typ, tc.want)
	}
	_, err := e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"missing","DeletionProtectionEnabled":true}`))
	wantError(t, err, "ResourceNotFoundException", "not found")
	// A table already at the limit can't take another global index.
	in := `{"TableName":"full","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"},{"AttributeName":"g","AttributeType":"S"}],
		"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[`
	for i := range 20 {
		if i > 0 {
			in += ","
		}
		in += `{"IndexName":"gsi` + fmt.Sprint(i) + `","KeySchema":[{"AttributeName":"g","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}`
	}
	if _, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, in+`]}`)); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"full","GlobalSecondaryIndexUpdates":[`+create("more", "g", "S")+`]}`))
	wantError(t, err, "LimitExceededException", "exceeds the limit of 20")
}

func TestIndexDatabaseFailuresAreReported(t *testing.T) {
	// This replaces an item that has index entries, so the old entries are deleted first.
	put := `{"TableName":"orders","Item":{"customer":{"S":"c1"},"order":{"N":"1"},"status":{"S":"open"},"date":{"S":"d"}}}`
	for name, sabotage := range map[string]string{
		"insert entries": `CREATE TRIGGER broken BEFORE INSERT ON index_items BEGIN SELECT RAISE(ABORT, 'broken'); END`,
		"delete entries": `CREATE TRIGGER broken BEFORE DELETE ON index_items BEGIN SELECT RAISE(ABORT, 'broken'); END`,
	} {
		e := newEnv(t)
		e.orders(t)
		e.sabotage(t, sabotage)
		_, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, put))
		wantInternal(t, err)
		if name == "delete entries" {
			_, err = e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"orders","Key":{"customer":{"S":"c1"},"order":{"N":"1"}}}`))
			wantInternal(t, err)
		}
	}

	e := newEnv(t)
	e.orders(t)
	e.sabotage(t, `CREATE TRIGGER broken BEFORE INSERT ON index_items BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.updateTable(t, `"AttributeDefinitions":[{"AttributeName":"total","AttributeType":"N"}],
		"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"byTotal","KeySchema":[{"AttributeName":"total","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}}]`)
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER broken; CREATE TRIGGER broken BEFORE DELETE ON index_items BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err = e.updateTable(t, `"GlobalSecondaryIndexUpdates":[{"Delete":{"IndexName":"byStatus"}}]`)
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER broken; CREATE TRIGGER broken BEFORE UPDATE ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err = e.updateTable(t, `"DeletionProtectionEnabled":true`)
	wantInternal(t, err)

	// With no items table, the backfill and the index statistics can't be read.
	e.sabotage(t, `DROP TRIGGER broken; ALTER TABLE items RENAME TO old_items;
		CREATE TABLE items (table_id, hk, rk, segment, size, item, PRIMARY KEY (table_id, hk, rk))`)
	e.sabotage(t, `DROP TABLE items`)
	_, err = e.updateTable(t, `"AttributeDefinitions":[{"AttributeName":"total","AttributeType":"N"}],
		"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"byTotal","KeySchema":[{"AttributeName":"total","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}}]`)
	wantInternal(t, err)
	e.sabotage(t, `ALTER TABLE old_items RENAME TO items; DROP TABLE index_items`)
	_, err = e.s.DescribeTable(e.ctx, &gen.DescribeTableInput{TableName: "orders"})
	wantInternal(t, err)
}

// TestUpgradeFromFirstSchema opens data written by the first release's schema, before
// secondary indexes, and checks it still works.
func TestUpgradeFromFirstSchema(t *testing.T) {
	dir := t.TempDir()
	m := store.New(dir, store.Normal)
	db, err := m.Open("dynamodb")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background(), db, migrations[:1]); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO tables (id, account, region, name, table_id, hash_key, hash_type, range_key, range_type, billing_mode, read_units, write_units, deletion_protection, created_at)
		VALUES (1, '111', 'us-east-1', 'old', 'id', 'pk', 'S', '', '', 'PAY_PER_REQUEST', 0, 0, 0, 0);
		INSERT INTO items VALUES (1, CAST('a' AS BLOB), CAST('' AS BLOB), 0, 4, '{"pk":{"S":"a"}}')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	e := &env{s: New(), ctx: kernel.WithPrincipal(context.Background(), principal("111", "us-east-1"))}
	m = store.New(dir, store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	fake := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if err := e.s.Start(context.Background(), kernel.Kernel{Store: m, Clock: fake, Scheduler: scheduler.New(scheduler.DefaultOptions(fake))}); err != nil {
		t.Fatal(err)
	}
	out, err := e.s.DescribeTable(e.ctx, &gen.DescribeTableInput{TableName: "old"})
	if err != nil || *out.Table.ItemCount != 1 || out.Table.GlobalSecondaryIndexes != nil {
		t.Fatalf("old table = %s, %v", encode(t, out), err)
	}
	if got := e.get(t, "old", `{"pk":{"S":"a"}}`); got != `{"pk":{"S":"a"}}` {
		t.Errorf("old item = %s", got)
	}
	_, err = e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"old","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],
		"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"again","KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}}]}`))
	if err != nil {
		t.Fatalf("adding an index to an old table: %v", err)
	}
}
