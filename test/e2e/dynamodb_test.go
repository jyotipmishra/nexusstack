package e2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"

	"github.com/jyotipmishra/nexusstack/internal/nexustest"
)

func dynamoClient(endpoint string) *dynamodb.Client { return dynamoClientIn(endpoint, "us-east-1") }

func dynamoClientIn(endpoint, region string) *dynamodb.Client {
	return dynamodb.New(dynamodb.Options{
		Region:       region,
		BaseEndpoint: aws.String(endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
		Retryer:      aws.NopRetryer{},
	})
}

func s(v string) *ddbtypes.AttributeValueMemberS { return &ddbtypes.AttributeValueMemberS{Value: v} }
func n(v string) *ddbtypes.AttributeValueMemberN { return &ddbtypes.AttributeValueMemberN{Value: v} }

// createOrders makes a table keyed by customer and order number.
func createOrders(t *testing.T, c *dynamodb.Client) {
	t.Helper()
	_, err := c.CreateTable(context.Background(), &dynamodb.CreateTableInput{
		TableName: aws.String("orders"),
		AttributeDefinitions: []ddbtypes.AttributeDefinition{
			{AttributeName: aws.String("customer"), AttributeType: ddbtypes.ScalarAttributeTypeS},
			{AttributeName: aws.String("order"), AttributeType: ddbtypes.ScalarAttributeTypeN},
		},
		KeySchema: []ddbtypes.KeySchemaElement{
			{AttributeName: aws.String("customer"), KeyType: ddbtypes.KeyTypeHash},
			{AttributeName: aws.String("order"), KeyType: ddbtypes.KeyTypeRange},
		},
		BillingMode: ddbtypes.BillingModePayPerRequest,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSDKDynamoDBTables(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	createOrders(t, c)

	// The SDK's waiter polls DescribeTable until the table is active.
	if err := dynamodb.NewTableExistsWaiter(c).Wait(ctx, &dynamodb.DescribeTableInput{TableName: aws.String("orders")}, 5e9); err != nil {
		t.Fatal(err)
	}
	desc, err := c.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String("orders")})
	if err != nil {
		t.Fatal(err)
	}
	tbl := desc.Table
	if tbl.TableStatus != ddbtypes.TableStatusActive || *tbl.TableArn != "arn:aws:dynamodb:us-east-1:000000000000:table/orders" ||
		tbl.BillingModeSummary.BillingMode != ddbtypes.BillingModePayPerRequest || tbl.CreationDateTime.IsZero() || len(tbl.KeySchema) != 2 {
		t.Fatalf("table = %+v", tbl)
	}

	list, err := c.ListTables(ctx, &dynamodb.ListTablesInput{})
	if err != nil || len(list.TableNames) != 1 || list.TableNames[0] != "orders" {
		t.Fatalf("ListTables = %+v, %v", list, err)
	}

	_, err = c.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:            aws.String("orders"),
		AttributeDefinitions: []ddbtypes.AttributeDefinition{{AttributeName: aws.String("id"), AttributeType: ddbtypes.ScalarAttributeTypeS}},
		KeySchema:            []ddbtypes.KeySchemaElement{{AttributeName: aws.String("id"), KeyType: ddbtypes.KeyTypeHash}},
		BillingMode:          ddbtypes.BillingModePayPerRequest,
	})
	var inUse *ddbtypes.ResourceInUseException
	if !errors.As(err, &inUse) {
		t.Fatalf("second CreateTable: %v", err)
	}

	if _, err := c.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String("orders")}); err != nil {
		t.Fatal(err)
	}
	_, err = c.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String("orders")})
	var missing *ddbtypes.ResourceNotFoundException
	if !errors.As(err, &missing) {
		t.Fatalf("DescribeTable after delete: %v", err)
	}
}

func TestSDKDynamoDBItems(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	createOrders(t, c)
	key := map[string]ddbtypes.AttributeValue{"customer": s("c1"), "order": n("1")}

	// Every kind of value survives a round trip, including the empty string, list and map.
	item := map[string]ddbtypes.AttributeValue{
		"customer": s("c1"), "order": n("1"),
		"total":  n("19.50"),
		"note":   s(""),
		"lines":  &ddbtypes.AttributeValueMemberL{Value: []ddbtypes.AttributeValue{}},
		"meta":   &ddbtypes.AttributeValueMemberM{Value: map[string]ddbtypes.AttributeValue{}},
		"tags":   &ddbtypes.AttributeValueMemberSS{Value: []string{"new"}},
		"paid":   &ddbtypes.AttributeValueMemberBOOL{Value: false},
		"coupon": &ddbtypes.AttributeValueMemberNULL{Value: true},
		"raw":    &ddbtypes.AttributeValueMemberB{Value: []byte{0, 1, 2}},
	}
	if _, err := c.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("orders"), Item: item}); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String("orders"), Key: key, ConsistentRead: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	if v := got.Item["total"].(*ddbtypes.AttributeValueMemberN).Value; v != "19.5" {
		t.Errorf("total = %s, want the canonical 19.5", v)
	}
	if v := got.Item["note"].(*ddbtypes.AttributeValueMemberS).Value; v != "" {
		t.Errorf("note = %q", v)
	}
	if v := got.Item["lines"].(*ddbtypes.AttributeValueMemberL).Value; len(v) != 0 {
		t.Errorf("lines = %v", v)
	}
	if _, ok := got.Item["meta"].(*ddbtypes.AttributeValueMemberM); !ok {
		t.Errorf("meta = %#v", got.Item["meta"])
	}
	if v := got.Item["raw"].(*ddbtypes.AttributeValueMemberB).Value; string(v) != "\x00\x01\x02" {
		t.Errorf("raw = %v", v)
	}

	// A conditional write that fails comes back as the SDK's typed error.
	_, err = c.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String("orders"), Item: item, ConditionExpression: aws.String("attribute_not_exists(customer)"),
	})
	var failed *ddbtypes.ConditionalCheckFailedException
	if !errors.As(err, &failed) {
		t.Fatalf("conditional put: %v", err)
	}

	up, err := c.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 aws.String("orders"),
		Key:                       key,
		UpdateExpression:          aws.String("SET total = total + :inc, #s = :paid ADD tags :t REMOVE coupon"),
		ConditionExpression:       aws.String("paid = :no"),
		ExpressionAttributeNames:  map[string]string{"#s": "status"},
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":inc": n("0.5"), ":paid": s("paid"), ":no": &ddbtypes.AttributeValueMemberBOOL{Value: false}, ":t": &ddbtypes.AttributeValueMemberSS{Value: []string{"vip"}}},
		ReturnValues:              ddbtypes.ReturnValueUpdatedNew,
		ReturnConsumedCapacity:    ddbtypes.ReturnConsumedCapacityTotal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if v := up.Attributes["total"].(*ddbtypes.AttributeValueMemberN).Value; v != "20" {
		t.Errorf("total after update = %s", v)
	}
	if len(up.Attributes["tags"].(*ddbtypes.AttributeValueMemberSS).Value) != 2 || up.Attributes["coupon"] != nil {
		t.Errorf("updated attributes = %#v", up.Attributes)
	}
	if up.ConsumedCapacity == nil || *up.ConsumedCapacity.CapacityUnits != 1 {
		t.Errorf("consumed = %+v", up.ConsumedCapacity)
	}

	del, err := c.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String("orders"), Key: key, ReturnValues: ddbtypes.ReturnValueAllOld})
	if err != nil || del.Attributes["status"].(*ddbtypes.AttributeValueMemberS).Value != "paid" {
		t.Fatalf("DeleteItem = %+v, %v", del, err)
	}
	if got, err := c.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String("orders"), Key: key}); err != nil || got.Item != nil {
		t.Fatalf("after delete: %+v, %v", got, err)
	}
}

func TestSDKDynamoDBQueryAndScan(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	createOrders(t, c)
	for _, customer := range []string{"c1", "c2"} {
		for i := 1; i <= 12; i++ {
			_, err := c.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("orders"), Item: map[string]ddbtypes.AttributeValue{
				"customer": s(customer), "order": n(fmt.Sprint(i)), "big": &ddbtypes.AttributeValueMemberBOOL{Value: i%2 == 0},
			}})
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	// The SDK paginator follows LastEvaluatedKey; numbers sort as numbers, so 10 comes after 9.
	var orders []string
	pages := dynamodb.NewQueryPaginator(c, &dynamodb.QueryInput{
		TableName:                 aws.String("orders"),
		KeyConditionExpression:    aws.String("customer = :c AND #o BETWEEN :lo AND :hi"),
		ExpressionAttributeNames:  map[string]string{"#o": "order"},
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":c": s("c1"), ":lo": n("2"), ":hi": n("11"), ":t": &ddbtypes.AttributeValueMemberBOOL{Value: true}},
		FilterExpression:          aws.String("big = :t"),
		ScanIndexForward:          aws.Bool(false),
		Limit:                     aws.Int32(3),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Items {
			orders = append(orders, item["order"].(*ddbtypes.AttributeValueMemberN).Value)
		}
	}
	if fmt.Sprint(orders) != "[10 8 6 4 2]" {
		t.Errorf("query = %v", orders)
	}
	one, err := c.Query(ctx, &dynamodb.QueryInput{
		TableName:                 aws.String("orders"),
		KeyConditionExpression:    aws.String("customer = :c AND #o = :o"),
		ExpressionAttributeNames:  map[string]string{"#o": "order"},
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":c": s("c2"), ":o": n("12")},
	})
	if err != nil || one.Count != 1 || one.Items[0]["customer"].(*ddbtypes.AttributeValueMemberS).Value != "c2" {
		t.Fatalf("Query = %+v, %v", one, err)
	}

	count, err := c.Scan(ctx, &dynamodb.ScanInput{TableName: aws.String("orders"), Select: ddbtypes.SelectCount})
	if err != nil || count.Count != 24 || count.ScannedCount != 24 || count.Items != nil {
		t.Fatalf("Scan count = %+v, %v", count, err)
	}
	total := int32(0)
	for segment := range int32(4) {
		out, err := c.Scan(ctx, &dynamodb.ScanInput{TableName: aws.String("orders"), Segment: aws.Int32(segment), TotalSegments: aws.Int32(4), ProjectionExpression: aws.String("customer")})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range out.Items {
			if len(item) != 1 {
				t.Fatalf("projected item = %v", item)
			}
		}
		total += out.Count
	}
	if total != 24 {
		t.Errorf("parallel scan found %d items", total)
	}
}

func TestSDKDynamoDBValidationErrors(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	createOrders(t, c)
	_, err := c.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String("orders"), Key: map[string]ddbtypes.AttributeValue{"customer": s("c1")}})
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "ValidationException" || api.ErrorMessage() != "The provided key element does not match the schema" {
		t.Fatalf("err = %v", err)
	}
	_, err = c.Query(ctx, &dynamodb.QueryInput{
		TableName: aws.String("orders"), KeyConditionExpression: aws.String("customer = :c"),
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":c": s("c1"), ":unused": s("x")},
	})
	if !errors.As(err, &api) || api.ErrorCode() != "ValidationException" {
		t.Fatalf("unused placeholder: %v", err)
	}
	_, err = c.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String("missing"), Key: map[string]ddbtypes.AttributeValue{"id": s("1")}})
	var missing *ddbtypes.ResourceNotFoundException
	if !errors.As(err, &missing) {
		t.Fatalf("missing table: %v", err)
	}
}

func TestSDKDynamoDBIndexes(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	createOrders(t, c)
	for i, status := range []string{"open", "shipped", "open"} {
		_, err := c.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("orders"), Item: map[string]ddbtypes.AttributeValue{
			"customer": s(fmt.Sprintf("c%d", i)), "order": n("1"), "status": s(status), "total": n(fmt.Sprint(10 * (i + 1))),
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Adding an index to a table with items fills it from them.
	_, err := c.UpdateTable(ctx, &dynamodb.UpdateTableInput{
		TableName:            aws.String("orders"),
		AttributeDefinitions: []ddbtypes.AttributeDefinition{{AttributeName: aws.String("status"), AttributeType: ddbtypes.ScalarAttributeTypeS}},
		GlobalSecondaryIndexUpdates: []ddbtypes.GlobalSecondaryIndexUpdate{{Create: &ddbtypes.CreateGlobalSecondaryIndexAction{
			IndexName:  aws.String("byStatus"),
			KeySchema:  []ddbtypes.KeySchemaElement{{AttributeName: aws.String("status"), KeyType: ddbtypes.KeyTypeHash}},
			Projection: &ddbtypes.Projection{ProjectionType: ddbtypes.ProjectionTypeKeysOnly},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	desc, err := c.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String("orders")})
	if err != nil || len(desc.Table.GlobalSecondaryIndexes) != 1 || desc.Table.GlobalSecondaryIndexes[0].IndexStatus != ddbtypes.IndexStatusActive {
		t.Fatalf("DescribeTable = %+v, %v", desc, err)
	}
	out, err := c.Query(ctx, &dynamodb.QueryInput{
		TableName:                 aws.String("orders"),
		IndexName:                 aws.String("byStatus"),
		KeyConditionExpression:    aws.String("#s = :open"),
		ExpressionAttributeNames:  map[string]string{"#s": "status"},
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":open": s("open")},
	})
	if err != nil || out.Count != 2 {
		t.Fatalf("Query on the index = %+v, %v", out, err)
	}
	for _, item := range out.Items {
		if _, ok := item["total"]; ok || len(item) != 3 {
			t.Errorf("KEYS_ONLY item = %v", item)
		}
	}
	_, err = c.Query(ctx, &dynamodb.QueryInput{
		TableName: aws.String("orders"), IndexName: aws.String("byStatus"), ConsistentRead: aws.Bool(true),
		KeyConditionExpression: aws.String("#s = :open"), ExpressionAttributeNames: map[string]string{"#s": "status"},
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":open": s("open")},
	})
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "ValidationException" {
		t.Fatalf("consistent read on a global index: %v", err)
	}
}

func TestSDKDynamoDBBatchesAndTransactions(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	createOrders(t, c)
	order := func(customer, number string) map[string]ddbtypes.AttributeValue {
		return map[string]ddbtypes.AttributeValue{"customer": s(customer), "order": n(number)}
	}
	_, err := c.BatchWriteItem(ctx, &dynamodb.BatchWriteItemInput{RequestItems: map[string][]ddbtypes.WriteRequest{"orders": {
		{PutRequest: &ddbtypes.PutRequest{Item: order("c1", "1")}},
		{PutRequest: &ddbtypes.PutRequest{Item: order("c1", "2")}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.BatchGetItem(ctx, &dynamodb.BatchGetItemInput{RequestItems: map[string]ddbtypes.KeysAndAttributes{
		"orders": {Keys: []map[string]ddbtypes.AttributeValue{order("c1", "1"), order("c1", "2"), order("c1", "3")}},
	}})
	if err != nil || len(got.Responses["orders"]) != 2 || len(got.UnprocessedKeys) != 0 {
		t.Fatalf("BatchGetItem = %+v, %v", got, err)
	}

	// A failed condition cancels the whole transaction, and the SDK decodes each item's reason.
	_, err = c.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []ddbtypes.TransactWriteItem{
		{Put: &ddbtypes.Put{TableName: aws.String("orders"), Item: order("c2", "1")}},
		{ConditionCheck: &ddbtypes.ConditionCheck{TableName: aws.String("orders"), Key: order("c1", "1"),
			ConditionExpression: aws.String("attribute_not_exists(customer)"), ReturnValuesOnConditionCheckFailure: ddbtypes.ReturnValuesOnConditionCheckFailureAllOld}},
	}})
	var cancelled *ddbtypes.TransactionCanceledException
	if !errors.As(err, &cancelled) || len(cancelled.CancellationReasons) != 2 ||
		*cancelled.CancellationReasons[0].Code != "None" || *cancelled.CancellationReasons[1].Code != "ConditionalCheckFailed" ||
		cancelled.CancellationReasons[1].Item["order"].(*ddbtypes.AttributeValueMemberN).Value != "1" {
		t.Fatalf("TransactWriteItems = %v", err)
	}
	_, err = c.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{ClientRequestToken: aws.String("t1"), TransactItems: []ddbtypes.TransactWriteItem{
		{Put: &ddbtypes.Put{TableName: aws.String("orders"), Item: order("c2", "1")}},
		{Delete: &ddbtypes.Delete{TableName: aws.String("orders"), Key: order("c1", "2")}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	read, err := c.TransactGetItems(ctx, &dynamodb.TransactGetItemsInput{TransactItems: []ddbtypes.TransactGetItem{
		{Get: &ddbtypes.Get{TableName: aws.String("orders"), Key: order("c2", "1")}},
		{Get: &ddbtypes.Get{TableName: aws.String("orders"), Key: order("c1", "2")}},
	}})
	if err != nil || len(read.Responses) != 2 || read.Responses[0].Item == nil || read.Responses[1].Item != nil {
		t.Fatalf("TransactGetItems = %+v, %v", read, err)
	}

	// A failed condition on a single write can return the item too.
	_, err = c.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("orders"), Item: order("c2", "1"),
		ConditionExpression: aws.String("attribute_not_exists(customer)"), ReturnValuesOnConditionCheckFailure: ddbtypes.ReturnValuesOnConditionCheckFailureAllOld})
	var failed *ddbtypes.ConditionalCheckFailedException
	if !errors.As(err, &failed) || failed.Item["customer"].(*ddbtypes.AttributeValueMemberS).Value != "c2" {
		t.Fatalf("PutItem = %v", err)
	}
}

func TestSDKDynamoDBTimeToLiveTagsAndLimits(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	createOrders(t, c)
	_, err := c.UpdateTimeToLive(ctx, &dynamodb.UpdateTimeToLiveInput{TableName: aws.String("orders"),
		TimeToLiveSpecification: &ddbtypes.TimeToLiveSpecification{AttributeName: aws.String("expires"), Enabled: aws.Bool(true)}})
	if err != nil {
		t.Fatal(err)
	}
	ttl, err := c.DescribeTimeToLive(ctx, &dynamodb.DescribeTimeToLiveInput{TableName: aws.String("orders")})
	if err != nil || ttl.TimeToLiveDescription.TimeToLiveStatus != ddbtypes.TimeToLiveStatusEnabled {
		t.Fatalf("DescribeTimeToLive = %+v, %v", ttl, err)
	}

	arn := aws.String("arn:aws:dynamodb:us-east-1:000000000000:table/orders")
	if _, err := c.TagResource(ctx, &dynamodb.TagResourceInput{ResourceArn: arn, Tags: []ddbtypes.Tag{{Key: aws.String("team"), Value: aws.String("core")}, {Key: aws.String("empty"), Value: aws.String("")}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UntagResource(ctx, &dynamodb.UntagResourceInput{ResourceArn: arn, TagKeys: []string{"team"}}); err != nil {
		t.Fatal(err)
	}
	tags, err := c.ListTagsOfResource(ctx, &dynamodb.ListTagsOfResourceInput{ResourceArn: arn})
	if err != nil || len(tags.Tags) != 1 || *tags.Tags[0].Key != "empty" || tags.Tags[0].Value == nil || *tags.Tags[0].Value != "" {
		t.Fatalf("ListTagsOfResource = %+v, %v", tags, err)
	}

	limits, err := c.DescribeLimits(ctx, &dynamodb.DescribeLimitsInput{})
	if err != nil || *limits.TableMaxReadCapacityUnits != 40000 {
		t.Fatalf("DescribeLimits = %+v, %v", limits, err)
	}
	endpoints, err := c.DescribeEndpoints(ctx, &dynamodb.DescribeEndpointsInput{})
	if err != nil || len(endpoints.Endpoints) != 1 || !strings.HasPrefix(nx.Endpoint, "http://"+*endpoints.Endpoints[0].Address) {
		t.Fatalf("DescribeEndpoints = %+v, %v", endpoints, err)
	}

	// The legacy parameters work through the SDK too.
	if _, err := c.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("orders"), Item: map[string]ddbtypes.AttributeValue{"customer": s("c1"), "order": n("1")},
		Expected: map[string]ddbtypes.ExpectedAttributeValue{"customer": {Exists: aws.Bool(false)}}}); err != nil {
		t.Fatal(err)
	}
	q, err := c.Query(ctx, &dynamodb.QueryInput{TableName: aws.String("orders"), KeyConditions: map[string]ddbtypes.Condition{
		"customer": {ComparisonOperator: ddbtypes.ComparisonOperatorEq, AttributeValueList: []ddbtypes.AttributeValue{s("c1")}}}})
	if err != nil || q.Count != 1 {
		t.Fatalf("legacy Query = %+v, %v", q, err)
	}
}

func TestSDKDynamoDBPartiQL(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	createOrders(t, c)
	run := func(stmt string, params ...ddbtypes.AttributeValue) *dynamodb.ExecuteStatementOutput {
		t.Helper()
		out, err := c.ExecuteStatement(ctx, &dynamodb.ExecuteStatementInput{Statement: aws.String(stmt), Parameters: params})
		if err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		return out
	}
	run(`INSERT INTO "orders" VALUE {'customer': 'c1', 'order': 1, 'status': 'open', 'tags': <<'a','b'>>}`)
	run(`INSERT INTO orders VALUE {'customer': ?, 'order': ?, 'status': 'open'}`, s("c1"), n("2"))
	_, err := c.ExecuteStatement(ctx, &dynamodb.ExecuteStatementInput{Statement: aws.String(`INSERT INTO orders VALUE {'customer': 'c1', 'order': 1}`)})
	var dup *ddbtypes.DuplicateItemException
	if !errors.As(err, &dup) {
		t.Fatalf("duplicate INSERT: %v", err)
	}
	updated := run(`UPDATE orders SET status = 'paid' SET total = 30 WHERE customer = 'c1' AND "order" = 1 RETURNING ALL NEW *`)
	if len(updated.Items) != 1 || updated.Items[0]["status"].(*ddbtypes.AttributeValueMemberS).Value != "paid" {
		t.Fatalf("UPDATE = %+v", updated.Items)
	}
	got := run(`SELECT "order", status FROM orders WHERE customer = ? AND status = 'open'`, s("c1"))
	if len(got.Items) != 1 || got.Items[0]["order"].(*ddbtypes.AttributeValueMemberN).Value != "2" || len(got.Items[0]) != 2 {
		t.Fatalf("SELECT = %+v", got.Items)
	}
	run(`DELETE FROM orders WHERE customer = 'c1' AND "order" = 2`)

	batch, err := c.BatchExecuteStatement(ctx, &dynamodb.BatchExecuteStatementInput{Statements: []ddbtypes.BatchStatementRequest{
		{Statement: aws.String(`SELECT * FROM orders WHERE customer = 'c1' AND "order" = 1`)},
		{Statement: aws.String(`SELECT * FROM orders WHERE customer = 'c1' AND "order" = 9`)},
	}})
	if err != nil || len(batch.Responses) != 2 || batch.Responses[0].Item == nil || batch.Responses[1].Item != nil {
		t.Fatalf("BatchExecuteStatement = %+v, %v", batch, err)
	}
	_, err = c.ExecuteTransaction(ctx, &dynamodb.ExecuteTransactionInput{TransactStatements: []ddbtypes.ParameterizedStatement{
		{Statement: aws.String(`INSERT INTO orders VALUE {'customer': 'c2', 'order': 1}`)},
		{Statement: aws.String(`UPDATE orders SET status = 'x' WHERE customer = 'c9' AND "order" = 1`)},
	}})
	var cancelled *ddbtypes.TransactionCanceledException
	if !errors.As(err, &cancelled) || len(cancelled.CancellationReasons) != 2 || *cancelled.CancellationReasons[1].Code != "ConditionalCheckFailed" {
		t.Fatalf("ExecuteTransaction = %v", err)
	}
}

func TestSDKDynamoDBBackupsAndRecovery(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	createOrders(t, c)
	put := func(customer, order, status string) {
		t.Helper()
		if _, err := c.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("orders"), Item: map[string]ddbtypes.AttributeValue{"customer": s(customer), "order": n(order), "status": s(status)}}); err != nil {
			t.Fatal(err)
		}
	}
	put("c1", "1", "open")
	backup, err := c.CreateBackup(ctx, &dynamodb.CreateBackupInput{TableName: aws.String("orders"), BackupName: aws.String("before-change")})
	if err != nil || backup.BackupDetails.BackupStatus != ddbtypes.BackupStatusAvailable {
		t.Fatalf("CreateBackup = %+v, %v", backup, err)
	}
	if _, err := c.UpdateContinuousBackups(ctx, &dynamodb.UpdateContinuousBackupsInput{TableName: aws.String("orders"),
		PointInTimeRecoverySpecification: &ddbtypes.PointInTimeRecoverySpecification{PointInTimeRecoveryEnabled: aws.Bool(true)}}); err != nil {
		t.Fatal(err)
	}
	put("c1", "1", "shipped")
	put("c2", "1", "open")

	described, err := c.DescribeBackup(ctx, &dynamodb.DescribeBackupInput{BackupArn: backup.BackupDetails.BackupArn})
	if err != nil || *described.BackupDescription.SourceTableDetails.ItemCount != 1 {
		t.Fatalf("DescribeBackup = %+v, %v", described, err)
	}
	list, err := c.ListBackups(ctx, &dynamodb.ListBackupsInput{TableName: aws.String("orders")})
	if err != nil || len(list.BackupSummaries) != 1 {
		t.Fatalf("ListBackups = %+v, %v", list, err)
	}
	restored, err := c.RestoreTableFromBackup(ctx, &dynamodb.RestoreTableFromBackupInput{BackupArn: backup.BackupDetails.BackupArn, TargetTableName: aws.String("orders-restored")})
	if err != nil || *restored.TableDescription.ItemCount != 1 || restored.TableDescription.RestoreSummary == nil {
		t.Fatalf("RestoreTableFromBackup = %+v, %v", restored, err)
	}
	got, err := c.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String("orders-restored"), Key: map[string]ddbtypes.AttributeValue{"customer": s("c1"), "order": n("1")}})
	if err != nil || got.Item["status"].(*ddbtypes.AttributeValueMemberS).Value != "open" {
		t.Fatalf("restored item = %+v, %v", got, err)
	}

	pitr, err := c.DescribeContinuousBackups(ctx, &dynamodb.DescribeContinuousBackupsInput{TableName: aws.String("orders")})
	if err != nil || pitr.ContinuousBackupsDescription.PointInTimeRecoveryDescription.PointInTimeRecoveryStatus != ddbtypes.PointInTimeRecoveryStatusEnabled {
		t.Fatalf("DescribeContinuousBackups = %+v, %v", pitr, err)
	}
	latest, err := c.RestoreTableToPointInTime(ctx, &dynamodb.RestoreTableToPointInTimeInput{SourceTableName: aws.String("orders"), TargetTableName: aws.String("orders-now"), UseLatestRestorableTime: aws.Bool(true)})
	if err != nil || *latest.TableDescription.ItemCount != 2 {
		t.Fatalf("RestoreTableToPointInTime = %+v, %v", latest, err)
	}
	if _, err := c.DeleteBackup(ctx, &dynamodb.DeleteBackupInput{BackupArn: backup.BackupDetails.BackupArn}); err != nil {
		t.Fatal(err)
	}
	_, err = c.DescribeBackup(ctx, &dynamodb.DescribeBackupInput{BackupArn: backup.BackupDetails.BackupArn})
	var missing *ddbtypes.BackupNotFoundException
	if !errors.As(err, &missing) {
		t.Fatalf("after delete: %v", err)
	}
}

func TestSDKDynamoDBAdministration(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	createOrders(t, c)
	arn := aws.String("arn:aws:dynamodb:us-east-1:000000000000:table/orders")
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"dynamodb:GetItem","Resource":"arn:aws:dynamodb:us-east-1:000000000000:table/orders"}]}`
	put, err := c.PutResourcePolicy(ctx, &dynamodb.PutResourcePolicyInput{ResourceArn: arn, Policy: aws.String(policy)})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.GetResourcePolicy(ctx, &dynamodb.GetResourcePolicyInput{ResourceArn: arn})
	if err != nil || *got.Policy != policy || *got.RevisionId != *put.RevisionId {
		t.Fatalf("GetResourcePolicy = %+v, %v", got, err)
	}
	if _, err := c.DeleteResourcePolicy(ctx, &dynamodb.DeleteResourcePolicyInput{ResourceArn: arn}); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetResourcePolicy(ctx, &dynamodb.GetResourcePolicyInput{ResourceArn: arn})
	var none *ddbtypes.PolicyNotFoundException
	if !errors.As(err, &none) {
		t.Fatalf("after delete: %v", err)
	}

	if _, err := c.UpdateContributorInsights(ctx, &dynamodb.UpdateContributorInsightsInput{TableName: aws.String("orders"), ContributorInsightsAction: ddbtypes.ContributorInsightsActionEnable}); err != nil {
		t.Fatal(err)
	}
	insights, err := c.DescribeContributorInsights(ctx, &dynamodb.DescribeContributorInsightsInput{TableName: aws.String("orders")})
	if err != nil || insights.ContributorInsightsStatus != ddbtypes.ContributorInsightsStatusEnabled {
		t.Fatalf("DescribeContributorInsights = %+v, %v", insights, err)
	}
	list, err := c.ListContributorInsights(ctx, &dynamodb.ListContributorInsightsInput{})
	if err != nil || len(list.ContributorInsightsSummaries) != 1 {
		t.Fatalf("ListContributorInsights = %+v, %v", list, err)
	}
	scaling, err := c.DescribeTableReplicaAutoScaling(ctx, &dynamodb.DescribeTableReplicaAutoScalingInput{TableName: aws.String("orders")})
	if err != nil || *scaling.TableAutoScalingDescription.TableName != "orders" {
		t.Fatalf("DescribeTableReplicaAutoScaling = %+v, %v", scaling, err)
	}
	if _, err := c.UpdateTableReplicaAutoScaling(ctx, &dynamodb.UpdateTableReplicaAutoScalingInput{TableName: aws.String("orders")}); err != nil {
		t.Fatal(err)
	}
}

func TestSDKDynamoDBGlobalTables(t *testing.T) {
	nx := nexustest.Start(t)
	east, west, ctx := dynamoClient(nx.Endpoint), dynamoClientIn(nx.Endpoint, "us-west-2"), context.Background()
	createOrders(t, east)
	key := map[string]ddbtypes.AttributeValue{"customer": s("c1"), "order": n("1")}
	if _, err := east.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("orders"), Item: map[string]ddbtypes.AttributeValue{"customer": s("c1"), "order": n("1"), "v": s("east")}}); err != nil {
		t.Fatal(err)
	}
	out, err := east.UpdateTable(ctx, &dynamodb.UpdateTableInput{TableName: aws.String("orders"), ReplicaUpdates: []ddbtypes.ReplicationGroupUpdate{
		{Create: &ddbtypes.CreateReplicationGroupMemberAction{RegionName: aws.String("us-west-2")}},
	}})
	if err != nil || *out.TableDescription.GlobalTableVersion != "2019.11.21" || len(out.TableDescription.Replicas) != 1 {
		t.Fatalf("UpdateTable = %+v, %v", out, err)
	}
	got, err := west.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String("orders"), Key: key})
	if err != nil || got.Item["v"].(*ddbtypes.AttributeValueMemberS).Value != "east" {
		t.Fatalf("replica GetItem = %+v, %v", got, err)
	}
	if _, err := west.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String("orders"), Key: key}); err != nil {
		t.Fatal(err)
	}
	if got, err := east.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String("orders"), Key: key}); err != nil || got.Item != nil {
		t.Fatalf("after a delete in us-west-2, GetItem = %+v, %v", got, err)
	}

	// A version 2017.11.29 global table, made from empty tables with streams.
	for _, c := range []*dynamodb.Client{east, west} {
		if _, err := c.CreateTable(ctx, &dynamodb.CreateTableInput{
			TableName:            aws.String("events"),
			AttributeDefinitions: []ddbtypes.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: ddbtypes.ScalarAttributeTypeS}},
			KeySchema:            []ddbtypes.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: ddbtypes.KeyTypeHash}},
			BillingMode:          ddbtypes.BillingModePayPerRequest,
			StreamSpecification:  &ddbtypes.StreamSpecification{StreamEnabled: aws.Bool(true), StreamViewType: ddbtypes.StreamViewTypeNewAndOldImages},
		}); err != nil {
			t.Fatal(err)
		}
	}
	group := []ddbtypes.Replica{{RegionName: aws.String("us-east-1")}, {RegionName: aws.String("us-west-2")}}
	if _, err := east.CreateGlobalTable(ctx, &dynamodb.CreateGlobalTableInput{GlobalTableName: aws.String("events"), ReplicationGroup: group}); err != nil {
		t.Fatal(err)
	}
	described, err := west.DescribeGlobalTable(ctx, &dynamodb.DescribeGlobalTableInput{GlobalTableName: aws.String("events")})
	if err != nil || described.GlobalTableDescription.GlobalTableStatus != ddbtypes.GlobalTableStatusActive || len(described.GlobalTableDescription.ReplicationGroup) != 2 {
		t.Fatalf("DescribeGlobalTable = %+v, %v", described, err)
	}
	list, err := east.ListGlobalTables(ctx, &dynamodb.ListGlobalTablesInput{})
	if err != nil || len(list.GlobalTables) != 1 {
		t.Fatalf("ListGlobalTables = %+v, %v", list, err)
	}
	if _, err := east.UpdateGlobalTableSettings(ctx, &dynamodb.UpdateGlobalTableSettingsInput{GlobalTableName: aws.String("events"), GlobalTableBillingMode: ddbtypes.BillingModePayPerRequest}); err != nil {
		t.Fatal(err)
	}
	settings, err := east.DescribeGlobalTableSettings(ctx, &dynamodb.DescribeGlobalTableSettingsInput{GlobalTableName: aws.String("events")})
	if err != nil || len(settings.ReplicaSettings) != 2 {
		t.Fatalf("DescribeGlobalTableSettings = %+v, %v", settings, err)
	}
	updated, err := east.UpdateGlobalTable(ctx, &dynamodb.UpdateGlobalTableInput{GlobalTableName: aws.String("events"), ReplicaUpdates: []ddbtypes.ReplicaUpdate{
		{Delete: &ddbtypes.DeleteReplicaAction{RegionName: aws.String("us-west-2")}},
	}})
	if err != nil || len(updated.GlobalTableDescription.ReplicationGroup) != 1 {
		t.Fatalf("UpdateGlobalTable = %+v, %v", updated, err)
	}
	_, err = east.DescribeGlobalTable(ctx, &dynamodb.DescribeGlobalTableInput{GlobalTableName: aws.String("missing")})
	var missing *ddbtypes.GlobalTableNotFoundException
	if !errors.As(err, &missing) {
		t.Fatalf("DescribeGlobalTable(missing) = %v", err)
	}
}

func TestSDKDynamoDBVectorSearch(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	vec := func(xs ...string) *ddbtypes.AttributeValueMemberL {
		l := &ddbtypes.AttributeValueMemberL{}
		for _, x := range xs {
			l.Value = append(l.Value, n(x))
		}
		return l
	}
	_, err := c.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:            aws.String("docs"),
		AttributeDefinitions: []ddbtypes.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: ddbtypes.ScalarAttributeTypeS}},
		KeySchema:            []ddbtypes.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: ddbtypes.KeyTypeHash}},
		BillingMode:          ddbtypes.BillingModePayPerRequest,
		VectorIndexes: []ddbtypes.VectorIndex{{
			IndexName: aws.String("byEmbedding"), VectorAttribute: &ddbtypes.VectorAttributeDefinition{AttributeName: aws.String("embedding")},
			Dimensions: aws.Int64(2), DistanceFunction: ddbtypes.VectorDistanceFunctionCosine,
			Projection:   &ddbtypes.Projection{ProjectionType: ddbtypes.ProjectionTypeAll},
			SearchSchema: []ddbtypes.SearchSchemaElement{{AttributeName: aws.String("tenant"), SearchSchemaElementType: ddbtypes.SearchSchemaElementTypeHash}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for pk, v := range map[string][]string{"a": {"1", "0"}, "b": {"0", "1"}, "c": {"0.6", "0.8"}} {
		if _, err := c.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("docs"), Item: map[string]ddbtypes.AttributeValue{"pk": s(pk), "tenant": s("t1"), "embedding": vec(v...)}}); err != nil {
			t.Fatal(err)
		}
	}
	out, err := c.SearchVectors(ctx, &dynamodb.SearchVectorsInput{
		TableName: aws.String("docs"), IndexName: aws.String("byEmbedding"), TopK: aws.Int32(2),
		SearchVector:              vec("1", "0.1").Value,
		SearchConditionExpression: aws.String("tenant = :t"),
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":t": s("t1")},
	})
	if err != nil || len(out.SearchResults) != 2 || out.SearchResults[0].Item["pk"].(*ddbtypes.AttributeValueMemberS).Value != "a" || out.SearchResults[0].Score > out.SearchResults[1].Score {
		t.Fatalf("SearchVectors = %+v, %v", out, err)
	}
	if _, err := c.UpdateTable(ctx, &dynamodb.UpdateTableInput{TableName: aws.String("docs"), VectorIndexUpdates: []ddbtypes.VectorIndexUpdate{
		{Delete: &ddbtypes.DeleteVectorIndexAction{IndexName: aws.String("byEmbedding")}},
	}}); err != nil {
		t.Fatal(err)
	}
	_, err = c.SearchVectors(ctx, &dynamodb.SearchVectorsInput{TableName: aws.String("docs"), IndexName: aws.String("byEmbedding"), TopK: aws.Int32(1), SearchVector: vec("1", "0").Value})
	var missing *ddbtypes.ResourceNotFoundException
	if !errors.As(err, &missing) {
		t.Fatalf("after the index was deleted: %v", err)
	}
}
