package dynamodb

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/kernel"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

// in returns the environment as seen from another region of the same account.
func (e *env) in(region string) *env {
	c := *e
	c.ctx = kernel.WithPrincipal(context.Background(), principal("111", region))
	return &c
}

func (e *env) describeTable(t testing.TB, name string) *gen.TableDescription {
	t.Helper()
	out, err := e.s.DescribeTable(e.ctx, &gen.DescribeTableInput{TableName: name})
	if err != nil {
		t.Fatal(err)
	}
	return out.Table
}

func replicaRegions(d *gen.TableDescription) []string {
	var out []string
	for _, r := range d.Replicas {
		out = append(out, r.RegionName)
	}
	return out
}

func (e *env) countByStatus(t testing.TB, status string) int {
	t.Helper()
	out, err := e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"orders","IndexName":"byStatus","KeyConditionExpression":"#s = :s",
		"ExpressionAttributeNames":{"#s":"status"},"ExpressionAttributeValues":{":s":{"S":"`+status+`"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	return len(out.Items)
}

const firstOrder = `{"customer":{"S":"c1"},"order":{"N":"1"}}`

func TestReplicasCopyTheTableAndEveryWrite(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	west, eu := e.in("us-west-2"), e.in("eu-west-1")
	out, err := e.updateTable(t, `"ReplicaUpdates":[{"Create":{"RegionName":"us-west-2"}}]`)
	if err != nil {
		t.Fatal(err)
	}
	if d := out.TableDescription; d.GlobalTableVersion != versionCurrent || !slices.Equal(replicaRegions(d), []string{"us-west-2"}) {
		t.Fatalf("UpdateTable = %s", encode(t, d))
	}
	// The replica has the table's settings, items and index entries.
	d := west.describeTable(t, "orders")
	if d.TableArn != "arn:aws:dynamodb:us-west-2:111:table/orders" || *d.ItemCount != 6 || !slices.Equal(replicaRegions(d), []string{"us-east-1"}) || len(d.GlobalSecondaryIndexes) != 1 {
		t.Fatalf("replica = %s", encode(t, d))
	}
	if got, want := west.get(t, "orders", firstOrder), e.get(t, "orders", firstOrder); got != want {
		t.Fatalf("replica item = %s, want %s", got, want)
	}
	if n := west.countByStatus(t, "open"); n != 4 {
		t.Fatalf("replica index has %d open orders", n)
	}

	// A write in either region reaches the other, and the other's stream records it.
	if _, err := west.updateTable(t, `"StreamSpecification":{"StreamEnabled":true,"StreamViewType":"KEYS_ONLY"}`); err != nil {
		t.Fatal(err)
	}
	e.put(t, "orders", `{"customer":{"S":"c9"},"order":{"N":"9"},"status":{"S":"open"},"date":{"S":"2026-02-01"}}`)
	if n := west.countByStatus(t, "open"); n != 5 {
		t.Fatalf("after a put in us-east-1, the replica has %d open orders", n)
	}
	if _, err := west.s.UpdateItem(west.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"orders","Key":`+firstOrder+`,"UpdateExpression":"SET note = :n","ExpressionAttributeValues":{":n":{"S":"west"}}}`)); err != nil {
		t.Fatal(err)
	}
	if got := e.get(t, "orders", firstOrder); !strings.Contains(got, `"west"`) {
		t.Fatalf("after an update in us-west-2, us-east-1 has %s", got)
	}
	if _, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"orders","Key":{"customer":{"S":"c9"},"order":{"N":"9"}}}`)); err != nil {
		t.Fatal(err)
	}
	// Deleting an item that isn't there changes nothing anywhere.
	if _, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"orders","Key":{"customer":{"S":"c9"},"order":{"N":"9"}}}`)); err != nil {
		t.Fatal(err)
	}
	streams, err := west.s.StreamsOf(west.ctx, "orders", 0, 10)
	if err != nil || len(streams) != 1 {
		t.Fatalf("replica streams = %v, %v", streams, err)
	}
	var names []string
	for _, ev := range west.events(t, streams[0]) {
		names = append(names, ev[:6])
	}
	if !slices.Equal(names, []string{"INSERT", "MODIFY", "REMOVE"}) {
		t.Fatalf("replica stream = %v", names)
	}

	// A third replica, added from a replica, joins the same group.
	if _, err := west.updateTable(t, `"ReplicaUpdates":[{"Create":{"RegionName":"eu-west-1"}}]`); err != nil {
		t.Fatal(err)
	}
	if got := replicaRegions(e.describeTable(t, "orders")); !slices.Equal(got, []string{"eu-west-1", "us-west-2"}) {
		t.Fatalf("us-east-1 replicas = %v", got)
	}
	if got := eu.get(t, "orders", firstOrder); !strings.Contains(got, `"west"`) {
		t.Fatalf("the new replica has %s", got)
	}
}

func TestReplicasKeepTheSameSettings(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	west := e.in("us-west-2")
	if _, err := e.updateTable(t, `"ReplicaUpdates":[{"Create":{"RegionName":"us-west-2"}}]`); err != nil {
		t.Fatal(err)
	}
	// A new index is created and filled in every replica.
	if _, err := e.updateTable(t, `"AttributeDefinitions":[{"AttributeName":"total","AttributeType":"N"}],
		"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"byTotal","KeySchema":[{"AttributeName":"total","KeyType":"HASH"}],"Projection":{"ProjectionType":"KEYS_ONLY"}}}]`); err != nil {
		t.Fatal(err)
	}
	out, err := west.s.Query(west.ctx, decode[gen.QueryInput](t, `{"TableName":"orders","IndexName":"byTotal","KeyConditionExpression":"#t = :t",
		"ExpressionAttributeNames":{"#t":"total"},"ExpressionAttributeValues":{":t":{"N":"10"}}}`))
	if err != nil || len(out.Items) != 1 {
		t.Fatalf("replica index query = %v, %v", out, err)
	}
	// So does TTL.
	if _, err := e.s.UpdateTimeToLive(e.ctx, decode[gen.UpdateTimeToLiveInput](t, `{"TableName":"orders","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"exp"}}`)); err != nil {
		t.Fatal(err)
	}
	ttl, err := west.s.DescribeTimeToLive(west.ctx, &gen.DescribeTimeToLiveInput{TableName: "orders"})
	if err != nil || ttl.TimeToLiveDescription.TimeToLiveStatus != "ENABLED" || ttl.TimeToLiveDescription.AttributeName != "exp" {
		t.Fatalf("replica TTL = %+v, %v", ttl, err)
	}
	// Deletion protection and streams belong to each replica.
	if _, err := e.updateTable(t, `"DeletionProtectionEnabled":true`); err != nil {
		t.Fatal(err)
	}
	if *west.describeTable(t, "orders").DeletionProtectionEnabled {
		t.Fatal("deletion protection was copied to the replica")
	}
	// Replica auto scaling reports every replica.
	scaling, err := e.s.DescribeTableReplicaAutoScaling(e.ctx, &gen.DescribeTableReplicaAutoScalingInput{TableName: "orders"})
	if err != nil || len(scaling.TableAutoScalingDescription.Replicas) != 2 {
		t.Fatalf("DescribeTableReplicaAutoScaling = %s, %v", encode(t, scaling), err)
	}
	if _, err := e.s.UpdateTableReplicaAutoScaling(e.ctx, decode[gen.UpdateTableReplicaAutoScalingInput](t, `{"TableName":"orders","ReplicaUpdates":[{"RegionName":"us-west-2"}]}`)); err != nil {
		t.Fatal(err)
	}
}

const provisionedTable = `{"TableName":"prov","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"},{"AttributeName":"g","AttributeType":"S"}],
	"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"ProvisionedThroughput":{"ReadCapacityUnits":5,"WriteCapacityUnits":5},
	"GlobalSecondaryIndexes":[{"IndexName":"byG","KeySchema":[{"AttributeName":"g","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"},
		"ProvisionedThroughput":{"ReadCapacityUnits":5,"WriteCapacityUnits":5}}]}`

func TestReplicasCanOverrideReadCapacity(t *testing.T) {
	e := newEnv(t)
	if _, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, provisionedTable)); err != nil {
		t.Fatal(err)
	}
	west := e.in("us-west-2")
	update := func(in string) {
		t.Helper()
		if _, err := e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"prov","ReplicaUpdates":[`+in+`]}`)); err != nil {
			t.Fatal(err)
		}
	}
	update(`{"Create":{"RegionName":"us-west-2","ProvisionedThroughputOverride":{"ReadCapacityUnits":7},
		"GlobalSecondaryIndexes":[{"IndexName":"byG","ProvisionedThroughputOverride":{"ReadCapacityUnits":3}}]}}`)
	d := west.describeTable(t, "prov")
	if *d.ProvisionedThroughput.ReadCapacityUnits != 7 || *d.ProvisionedThroughput.WriteCapacityUnits != 5 || *d.GlobalSecondaryIndexes[0].ProvisionedThroughput.ReadCapacityUnits != 3 {
		t.Fatalf("replica capacity = %s", encode(t, d))
	}
	update(`{"Update":{"RegionName":"us-west-2","ProvisionedThroughputOverride":{"ReadCapacityUnits":9}}}`)
	update(`{"Update":{"RegionName":"us-east-1","ProvisionedThroughputOverride":{"ReadCapacityUnits":2}}}`)
	if r := *west.describeTable(t, "prov").ProvisionedThroughput.ReadCapacityUnits; r != 9 {
		t.Fatalf("replica read capacity = %d", r)
	}
	if r := *e.describeTable(t, "prov").ProvisionedThroughput.ReadCapacityUnits; r != 2 {
		t.Fatalf("table read capacity = %d", r)
	}
	// A capacity change made with UpdateTable applies to every replica.
	if _, err := e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"prov","ProvisionedThroughput":{"ReadCapacityUnits":4,"WriteCapacityUnits":6}}`)); err != nil {
		t.Fatal(err)
	}
	if pt := west.describeTable(t, "prov").ProvisionedThroughput; *pt.ReadCapacityUnits != 4 || *pt.WriteCapacityUnits != 6 {
		t.Fatalf("replica capacity after UpdateTable = %s", encode(t, pt))
	}
}

func TestReplicasCanBeDeleted(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	west, eu := e.in("us-west-2"), e.in("eu-west-1")
	if _, err := e.updateTable(t, `"ReplicaUpdates":[{"Create":{"RegionName":"us-west-2"}},{"Create":{"RegionName":"eu-west-1"}}]`); err != nil {
		t.Fatal(err)
	}
	out, err := e.updateTable(t, `"ReplicaUpdates":[{"Delete":{"RegionName":"eu-west-1"}}]`)
	if err != nil || !slices.Equal(replicaRegions(out.TableDescription), []string{"us-west-2"}) {
		t.Fatalf("UpdateTable = %v, %v", out, err)
	}
	_, err = eu.s.DescribeTable(eu.ctx, &gen.DescribeTableInput{TableName: "orders"})
	wantError(t, err, "ResourceNotFoundException", "not found")
	// Deleting the replica in us-west-2 leaves us-east-1 as an ordinary table.
	if _, err := west.s.DeleteTable(west.ctx, &gen.DeleteTableInput{TableName: "orders"}); err != nil {
		t.Fatal(err)
	}
	if d := e.describeTable(t, "orders"); d.GlobalTableVersion != "" || d.Replicas != nil {
		t.Fatalf("after the last replica went: %s", encode(t, d))
	}
	e.put(t, "orders", `{"customer":{"S":"c9"},"order":{"N":"9"}}`)
}

func TestReplicaUpdateValidation(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	west := e.in("us-west-2")
	if _, err := e.updateTable(t, `"ReplicaUpdates":[{"Create":{"RegionName":"us-west-2"}}]`); err != nil {
		t.Fatal(err)
	}
	if _, err := west.updateTable(t, `"DeletionProtectionEnabled":true`); err != nil {
		t.Fatal(err)
	}
	ap := e.in("ap-south-1")
	if _, err := ap.s.CreateTable(ap.ctx, decode[gen.CreateTableInput](t, ordersTable)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ in, typ, want string }{
		{`{"Create":{"RegionName":"mars"}}`, validationError, "Invalid region name: mars"},
		{`{"Create":{"RegionName":"us-east-1"}}`, validationError, "already has a replica in region us-east-1"},
		{`{"Create":{"RegionName":"us-west-2"}}`, validationError, "already has a replica in region us-west-2"},
		{`{"Create":{"RegionName":"ap-south-1"}}`, validationError, "A table named orders already exists in region ap-south-1"},
		{`{"Create":{"RegionName":"eu-west-1","GlobalSecondaryIndexes":[{"IndexName":"byDate"}]}}`, validationError, "no global secondary index named byDate"},
		{`{"Update":{"RegionName":"eu-west-1"}}`, validationError, "no replica in region eu-west-1"},
		{`{"Update":{"RegionName":"us-west-2","GlobalSecondaryIndexes":[{"IndexName":"nope"}]}}`, validationError, "no global secondary index named nope"},
		{`{"Delete":{"RegionName":"us-east-1"}}`, validationError, "with DeleteTable"},
		{`{"Delete":{"RegionName":"eu-west-1"}}`, validationError, "no replica in region eu-west-1"},
		{`{"Delete":{"RegionName":"us-west-2"}}`, validationError, "protected against deletion"},
	} {
		_, err := e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"orders","ReplicaUpdates":[`+tc.in+`]}`))
		wantError(t, err, tc.typ, tc.want)
	}
	_, err := e.s.UpdateTableReplicaAutoScaling(e.ctx, decode[gen.UpdateTableReplicaAutoScalingInput](t, `{"TableName":"orders","ReplicaUpdates":[{"RegionName":"eu-west-1"}]}`))
	wantError(t, err, validationError, "no replica in region eu-west-1")
}

// legacyTable makes an empty table that can join a version 2017.11.29 global table.
func (e *env) legacyTable(t testing.TB, name string) {
	t.Helper()
	_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{"TableName":"`+name+`","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"},{"AttributeName":"g","AttributeType":"S"}],
		"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST","StreamSpecification":{"StreamEnabled":true,"StreamViewType":"NEW_AND_OLD_IMAGES"},
		"GlobalSecondaryIndexes":[{"IndexName":"byG","KeySchema":[{"AttributeName":"g","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
}

func groupRegions(g []gen.ReplicaDescription) []string {
	var out []string
	for _, r := range g {
		out = append(out, r.RegionName)
	}
	return out
}

func TestLegacyGlobalTables(t *testing.T) {
	e := newEnv(t)
	eu, ap := e.in("eu-west-1"), e.in("ap-south-1")
	for _, env := range []*env{e, eu, ap} {
		env.legacyTable(t, "events")
	}
	created, err := e.s.CreateGlobalTable(e.ctx, decode[gen.CreateGlobalTableInput](t, `{"GlobalTableName":"events","ReplicationGroup":[{"RegionName":"us-east-1"},{"RegionName":"eu-west-1"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	g := created.GlobalTableDescription
	if g.GlobalTableArn != "arn:aws:dynamodb::111:global-table/events" || g.GlobalTableStatus != statusActive || !slices.Equal(groupRegions(g.ReplicationGroup), []string{"eu-west-1", "us-east-1"}) {
		t.Fatalf("CreateGlobalTable = %s", encode(t, g))
	}
	// Writes replicate, but DescribeTable doesn't report a version 2017.11.29 group.
	e.put(t, "events", `{"pk":{"S":"a"},"g":{"S":"x"}}`)
	if got := eu.get(t, "events", `{"pk":{"S":"a"}}`); got != `{"g":{"S":"x"},"pk":{"S":"a"}}` {
		t.Fatalf("replica item = %s", got)
	}
	if d := e.describeTable(t, "events"); d.GlobalTableVersion != "" || d.Replicas != nil {
		t.Fatalf("DescribeTable = %s", encode(t, d))
	}
	described, err := eu.s.DescribeGlobalTable(eu.ctx, &gen.DescribeGlobalTableInput{GlobalTableName: "events"})
	if err != nil || encode(t, described.GlobalTableDescription) != encode(t, g) {
		t.Fatalf("DescribeGlobalTable = %v, %v", described, err)
	}

	// A replica added later must be empty; one removed keeps its items and stops replicating.
	updated, err := e.s.UpdateGlobalTable(e.ctx, decode[gen.UpdateGlobalTableInput](t, `{"GlobalTableName":"events","ReplicaUpdates":[{"Create":{"RegionName":"ap-south-1"}},{"Delete":{"RegionName":"eu-west-1"}}]}`))
	if err != nil || !slices.Equal(groupRegions(updated.GlobalTableDescription.ReplicationGroup), []string{"ap-south-1", "us-east-1"}) {
		t.Fatalf("UpdateGlobalTable = %v, %v", updated, err)
	}
	e.put(t, "events", `{"pk":{"S":"b"}}`)
	if got := ap.get(t, "events", `{"pk":{"S":"b"}}`); got != `{"pk":{"S":"b"}}` {
		t.Fatalf("new replica item = %s", got)
	}
	if got := eu.get(t, "events", `{"pk":{"S":"b"}}`); got != "null" {
		t.Fatalf("removed replica got %s", got)
	}
	if got := eu.get(t, "events", `{"pk":{"S":"a"}}`); got == "null" {
		t.Fatal("removed replica lost its items")
	}

	// Listing, with paging and a region filter.
	eu.legacyTable(t, "audit")
	ap.legacyTable(t, "audit")
	if _, err := e.s.CreateGlobalTable(e.ctx, decode[gen.CreateGlobalTableInput](t, `{"GlobalTableName":"audit","ReplicationGroup":[{"RegionName":"eu-west-1"},{"RegionName":"ap-south-1"}]}`)); err != nil {
		t.Fatal(err)
	}
	list := func(in string) string {
		t.Helper()
		out, err := e.s.ListGlobalTables(e.ctx, decode[gen.ListGlobalTablesInput](t, in))
		if err != nil {
			t.Fatal(err)
		}
		return encode(t, out)
	}
	for in, want := range map[string]string{
		`{}`:          `{"GlobalTables":[{"GlobalTableName":"audit","ReplicationGroup":[{"RegionName":"ap-south-1"},{"RegionName":"eu-west-1"}]},{"GlobalTableName":"events","ReplicationGroup":[{"RegionName":"ap-south-1"},{"RegionName":"us-east-1"}]}]}`,
		`{"Limit":1}`: `{"GlobalTables":[{"GlobalTableName":"audit","ReplicationGroup":[{"RegionName":"ap-south-1"},{"RegionName":"eu-west-1"}]}],"LastEvaluatedGlobalTableName":"audit"}`,
		`{"Limit":500,"ExclusiveStartGlobalTableName":"audit"}`: `{"GlobalTables":[{"GlobalTableName":"events","ReplicationGroup":[{"RegionName":"ap-south-1"},{"RegionName":"us-east-1"}]}]}`,
		`{"RegionName":"us-east-1"}`:                            `{"GlobalTables":[{"GlobalTableName":"events","ReplicationGroup":[{"RegionName":"ap-south-1"},{"RegionName":"us-east-1"}]}]}`,
		`{"RegionName":"us-west-2"}`:                            `{}`,
	} {
		if got := list(in); got != want {
			t.Errorf("ListGlobalTables(%s) = %s, want %s", in, got, want)
		}
	}

	// Removing every replica ends the global table.
	if _, err := e.s.UpdateGlobalTable(e.ctx, decode[gen.UpdateGlobalTableInput](t, `{"GlobalTableName":"audit","ReplicaUpdates":[{"Delete":{"RegionName":"eu-west-1"}},{"Delete":{"RegionName":"ap-south-1"}}]}`)); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.DescribeGlobalTable(e.ctx, &gen.DescribeGlobalTableInput{GlobalTableName: "audit"})
	wantError(t, err, "GlobalTableNotFoundException", "Global table with name: audit does not exist")
	// A version 2017.11.29 replica's replicas are changed with UpdateGlobalTable.
	_, err = e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"events","ReplicaUpdates":[{"Create":{"RegionName":"us-west-2"}}]}`))
	wantError(t, err, validationError, "UpdateGlobalTable")
}

func TestLegacyGlobalTableSettings(t *testing.T) {
	e := newEnv(t)
	eu := e.in("eu-west-1")
	e.legacyTable(t, "events")
	eu.legacyTable(t, "events")
	if _, err := e.s.CreateGlobalTable(e.ctx, decode[gen.CreateGlobalTableInput](t, `{"GlobalTableName":"events","ReplicationGroup":[{"RegionName":"us-east-1"},{"RegionName":"eu-west-1"}]}`)); err != nil {
		t.Fatal(err)
	}
	settings, err := e.s.DescribeGlobalTableSettings(e.ctx, &gen.DescribeGlobalTableSettingsInput{GlobalTableName: "events"})
	if err != nil {
		t.Fatal(err)
	}
	if got := encode(t, settings); got != `{"GlobalTableName":"events","ReplicaSettings":[`+
		`{"RegionName":"eu-west-1","ReplicaBillingModeSummary":{"BillingMode":"PAY_PER_REQUEST"},"ReplicaGlobalSecondaryIndexSettings":[{"IndexName":"byG","IndexStatus":"ACTIVE","ProvisionedReadCapacityUnits":0,"ProvisionedWriteCapacityUnits":0}],"ReplicaProvisionedReadCapacityUnits":0,"ReplicaProvisionedWriteCapacityUnits":0,"ReplicaStatus":"ACTIVE"},`+
		`{"RegionName":"us-east-1","ReplicaBillingModeSummary":{"BillingMode":"PAY_PER_REQUEST"},"ReplicaGlobalSecondaryIndexSettings":[{"IndexName":"byG","IndexStatus":"ACTIVE","ProvisionedReadCapacityUnits":0,"ProvisionedWriteCapacityUnits":0}],"ReplicaProvisionedReadCapacityUnits":0,"ReplicaProvisionedWriteCapacityUnits":0,"ReplicaStatus":"ACTIVE"}]}` {
		t.Fatalf("DescribeGlobalTableSettings = %s", got)
	}
	updated, err := e.s.UpdateGlobalTableSettings(e.ctx, decode[gen.UpdateGlobalTableSettingsInput](t, `{"GlobalTableName":"events","GlobalTableBillingMode":"PROVISIONED",
		"GlobalTableProvisionedWriteCapacityUnits":4,"GlobalTableGlobalSecondaryIndexSettingsUpdate":[{"IndexName":"byG","ProvisionedWriteCapacityUnits":2}],
		"ReplicaSettingsUpdate":[
			{"RegionName":"us-east-1","ReplicaProvisionedReadCapacityUnits":3,"ReplicaGlobalSecondaryIndexSettingsUpdate":[{"IndexName":"byG","ProvisionedReadCapacityUnits":1}]},
			{"RegionName":"eu-west-1","ReplicaProvisionedReadCapacityUnits":5,"ReplicaGlobalSecondaryIndexSettingsUpdate":[{"IndexName":"byG","ProvisionedReadCapacityUnits":2}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if r := updated.ReplicaSettings[0]; r.RegionName != "eu-west-1" || *r.ReplicaProvisionedReadCapacityUnits != 5 || *r.ReplicaProvisionedWriteCapacityUnits != 4 ||
		*r.ReplicaGlobalSecondaryIndexSettings[0].ProvisionedReadCapacityUnits != 2 || *r.ReplicaGlobalSecondaryIndexSettings[0].ProvisionedWriteCapacityUnits != 2 {
		t.Fatalf("UpdateGlobalTableSettings = %s", encode(t, updated))
	}
	if pt := e.describeTable(t, "events").ProvisionedThroughput; *pt.ReadCapacityUnits != 3 || *pt.WriteCapacityUnits != 4 {
		t.Fatalf("us-east-1 capacity = %s", encode(t, pt))
	}
	if _, err := e.s.UpdateGlobalTableSettings(e.ctx, decode[gen.UpdateGlobalTableSettingsInput](t, `{"GlobalTableName":"events","GlobalTableBillingMode":"PAY_PER_REQUEST"}`)); err != nil {
		t.Fatal(err)
	}
	if d := eu.describeTable(t, "events"); d.BillingModeSummary == nil || *d.ProvisionedThroughput.ReadCapacityUnits != 0 {
		t.Fatalf("eu-west-1 after PAY_PER_REQUEST = %s", encode(t, d))
	}
	for _, tc := range []struct{ in, typ, want string }{
		{`{"GlobalTableName":"events","GlobalTableBillingMode":"FREE"}`, validationError, "globalTableBillingMode"},
		{`{"GlobalTableName":"missing"}`, "GlobalTableNotFoundException", "missing"},
		{`{"GlobalTableName":"events","ReplicaSettingsUpdate":[{"RegionName":"us-west-2"}]}`, "ReplicaNotFoundException", "us-west-2"},
		{`{"GlobalTableName":"events","GlobalTableGlobalSecondaryIndexSettingsUpdate":[{"IndexName":"nope"}]}`, "IndexNotFoundException", "nope"},
		{`{"GlobalTableName":"events","ReplicaSettingsUpdate":[{"RegionName":"us-east-1","ReplicaGlobalSecondaryIndexSettingsUpdate":[{"IndexName":"nope"}]}]}`, "IndexNotFoundException", "nope"},
		{`{"GlobalTableName":"events","GlobalTableBillingMode":"PROVISIONED","GlobalTableProvisionedWriteCapacityUnits":4}`, validationError, "at least 1"},
	} {
		_, err := e.s.UpdateGlobalTableSettings(e.ctx, decode[gen.UpdateGlobalTableSettingsInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	_, err = e.s.DescribeGlobalTableSettings(e.ctx, &gen.DescribeGlobalTableSettingsInput{GlobalTableName: "missing"})
	wantError(t, err, "GlobalTableNotFoundException", "missing")
}

func TestLegacyGlobalTableValidation(t *testing.T) {
	e := newEnv(t)
	eu, ap, west := e.in("eu-west-1"), e.in("ap-south-1"), e.in("us-west-2")
	e.legacyTable(t, "events")
	eu.legacyTable(t, "events")
	if _, err := e.s.CreateGlobalTable(e.ctx, decode[gen.CreateGlobalTableInput](t, `{"GlobalTableName":"events","ReplicationGroup":[{"RegionName":"us-east-1"},{"RegionName":"eu-west-1"}]}`)); err != nil {
		t.Fatal(err)
	}
	// Tables in the other regions that can't join, each for a different reason.
	e.legacyTable(t, "busy")
	eu.legacyTable(t, "busy")
	e.put(t, "busy", `{"pk":{"S":"a"}}`)
	e.createTable(t, "plain", "S", "")
	eu.legacyTable(t, "plain")
	ap.createTable(t, "events", "S", "")
	west.legacyTable(t, "events")
	if _, err := west.s.UpdateTable(west.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"events","GlobalSecondaryIndexUpdates":[{"Delete":{"IndexName":"byG"}}]}`)); err != nil {
		t.Fatal(err)
	}
	e.orders(t)
	if _, err := e.updateTable(t, `"ReplicaUpdates":[{"Create":{"RegionName":"eu-west-1"}}]`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ in, typ, want string }{
		{`{"GlobalTableName":"x"}`, validationError, "tableName"},
		{`{"GlobalTableName":"new"}`, validationError, "replicationGroup"},
		{`{"GlobalTableName":"new","ReplicationGroup":[{"RegionName":"us-east-1"},{"RegionName":"us-east-1"}]}`, validationError, "listed more than once"},
		{`{"GlobalTableName":"events","ReplicationGroup":[{"RegionName":"us-east-1"}]}`, "GlobalTableAlreadyExistsException", "events"},
		{`{"GlobalTableName":"new","ReplicationGroup":[{"RegionName":"mars"}]}`, validationError, "Invalid region name: mars"},
		{`{"GlobalTableName":"new","ReplicationGroup":[{"RegionName":"us-east-1"}]}`, "TableNotFoundException", "Table not found: new in region us-east-1"},
		{`{"GlobalTableName":"plain","ReplicationGroup":[{"RegionName":"us-east-1"}]}`, validationError, "must have a stream with view type NEW_AND_OLD_IMAGES"},
		{`{"GlobalTableName":"busy","ReplicationGroup":[{"RegionName":"us-east-1"}]}`, validationError, "must be empty"},
		{`{"GlobalTableName":"orders","ReplicationGroup":[{"RegionName":"us-east-1"}]}`, validationError, "already a replica of a global table"},
	} {
		_, err := e.s.CreateGlobalTable(e.ctx, decode[gen.CreateGlobalTableInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	for _, tc := range []struct{ in, typ, want string }{
		{`{"GlobalTableName":"events"}`, validationError, "replicaUpdates"},
		{`{"GlobalTableName":"events","ReplicaUpdates":[{}]}`, validationError, "exactly one of Create and Delete"},
		{`{"GlobalTableName":"x","ReplicaUpdates":[{"Delete":{"RegionName":"eu-west-1"}}]}`, validationError, "tableName"},
		{`{"GlobalTableName":"missing","ReplicaUpdates":[{"Delete":{"RegionName":"eu-west-1"}}]}`, "GlobalTableNotFoundException", "missing"},
		{`{"GlobalTableName":"events","ReplicaUpdates":[{"Create":{"RegionName":"eu-west-1"}}]}`, "ReplicaAlreadyExistsException", "eu-west-1"},
		{`{"GlobalTableName":"events","ReplicaUpdates":[{"Create":{"RegionName":"ap-south-1"}}]}`, validationError, "must have a stream"},
		{`{"GlobalTableName":"events","ReplicaUpdates":[{"Create":{"RegionName":"us-west-2"}}]}`, validationError, "same key schema and indexes"},
		{`{"GlobalTableName":"events","ReplicaUpdates":[{"Delete":{"RegionName":"us-west-2"}}]}`, "ReplicaNotFoundException", "us-west-2"},
	} {
		_, err := e.s.UpdateGlobalTable(e.ctx, decode[gen.UpdateGlobalTableInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	_, err := e.s.ListGlobalTables(e.ctx, decode[gen.ListGlobalTablesInput](t, `{"Limit":0}`))
	wantError(t, err, validationError, "limit")
	_, err = e.s.DescribeGlobalTable(e.ctx, &gen.DescribeGlobalTableInput{GlobalTableName: "missing"})
	wantError(t, err, "GlobalTableNotFoundException", "missing")
}

func TestGlobalTableDatabaseFailuresAreReported(t *testing.T) {
	global := func(t *testing.T) (*env, *env) {
		e := newEnv(t)
		e.orders(t)
		if _, err := e.updateTable(t, `"ReplicaUpdates":[{"Create":{"RegionName":"us-west-2"}}]`); err != nil {
			t.Fatal(err)
		}
		return e, e.in("us-west-2")
	}
	inWest := `(SELECT region FROM tables WHERE id = NEW.table_id) = 'us-west-2'`
	t.Run("replicated write", func(t *testing.T) {
		e, _ := global(t)
		e.sabotage(t, `CREATE TRIGGER broken BEFORE INSERT ON items WHEN `+inWest+` BEGIN SELECT RAISE(ABORT, 'broken'); END`)
		if _, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"orders","Item":{"customer":{"S":"c9"},"order":{"N":"9"}}}`)); err == nil {
			t.Error("PutItem: no error")
		}
	})
	t.Run("new replica", func(t *testing.T) {
		e := newEnv(t)
		e.orders(t)
		e.sabotage(t, `CREATE TRIGGER broken BEFORE INSERT ON index_items WHEN `+inWest+` BEGIN SELECT RAISE(ABORT, 'broken'); END`)
		if _, err := e.updateTable(t, `"ReplicaUpdates":[{"Create":{"RegionName":"us-west-2"}}]`); err == nil {
			t.Error("UpdateTable: no error")
		}
	})
	t.Run("replica index", func(t *testing.T) {
		e, _ := global(t)
		e.sabotage(t, `CREATE TRIGGER broken BEFORE INSERT ON index_items WHEN `+inWest+` BEGIN SELECT RAISE(ABORT, 'broken'); END`)
		if _, err := e.updateTable(t, `"AttributeDefinitions":[{"AttributeName":"total","AttributeType":"N"}],
			"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"byTotal","KeySchema":[{"AttributeName":"total","KeyType":"HASH"}],"Projection":{"ProjectionType":"KEYS_ONLY"}}}]`); err == nil {
			t.Error("UpdateTable: no error")
		}
	})
	t.Run("missing replica", func(t *testing.T) {
		e, _ := global(t)
		e.sabotage(t, `DELETE FROM tables WHERE region = 'us-west-2'`)
		if _, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"orders","Item":{"customer":{"S":"c9"},"order":{"N":"9"}}}`)); err == nil {
			t.Error("PutItem: no error")
		}
		if _, err := e.updateTable(t, `"ReplicaUpdates":[{"Update":{"RegionName":"us-west-2"}}]`); err == nil {
			t.Error("UpdateTable: no error")
		}
		if _, err := e.s.UpdateTimeToLive(e.ctx, decode[gen.UpdateTimeToLiveInput](t, `{"TableName":"orders","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"exp"}}`)); err == nil {
			t.Error("UpdateTimeToLive: no error")
		}
	})
	t.Run("leaving the group", func(t *testing.T) {
		e, west := global(t)
		e.sabotage(t, `CREATE TRIGGER broken BEFORE UPDATE ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END`)
		if _, err := west.s.DeleteTable(west.ctx, &gen.DeleteTableInput{TableName: "orders"}); err == nil {
			t.Error("DeleteTable: no error")
		}
	})
	t.Run("legacy", func(t *testing.T) {
		e := newEnv(t)
		eu := e.in("eu-west-1")
		e.legacyTable(t, "events")
		eu.legacyTable(t, "events")
		if _, err := e.s.CreateGlobalTable(e.ctx, decode[gen.CreateGlobalTableInput](t, `{"GlobalTableName":"events","ReplicationGroup":[{"RegionName":"us-east-1"},{"RegionName":"eu-west-1"}]}`)); err != nil {
			t.Fatal(err)
		}
		e.sabotage(t, `CREATE TRIGGER broken BEFORE UPDATE ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END`)
		if _, err := e.s.UpdateGlobalTableSettings(e.ctx, decode[gen.UpdateGlobalTableSettingsInput](t, `{"GlobalTableName":"events"}`)); err == nil {
			t.Error("UpdateGlobalTableSettings: no error")
		}
		e.sabotage(t, `DROP TRIGGER broken; ALTER TABLE items RENAME TO old_items`)
		e.legacyTable(t, "audit")
		if _, err := e.s.CreateGlobalTable(e.ctx, decode[gen.CreateGlobalTableInput](t, `{"GlobalTableName":"audit","ReplicationGroup":[{"RegionName":"us-east-1"}]}`)); err == nil {
			t.Error("CreateGlobalTable with no items table: no error")
		}
		e.sabotage(t, `ALTER TABLE tables RENAME TO old_tables`)
		if _, err := e.s.CreateGlobalTable(e.ctx, decode[gen.CreateGlobalTableInput](t, `{"GlobalTableName":"audit","ReplicationGroup":[{"RegionName":"us-east-1"}]}`)); err == nil {
			t.Error("CreateGlobalTable with no tables table: no error")
		}
		if _, err := e.s.ListGlobalTables(e.ctx, &gen.ListGlobalTablesInput{}); err == nil {
			t.Error("ListGlobalTables with no tables table: no error")
		}
	})
}

func TestReplicaShapeIgnoresIndexOrderAndCapacity(t *testing.T) {
	a := table{indexes: []index{{Name: "b", Global: true, ReadUnits: 1}, {Name: "a"}}, vectors: []vectorIndex{{Name: "v2"}, {Name: "v1"}}}
	b := table{indexes: []index{{Name: "a", WriteUnits: 3}, {Name: "b", Global: true}}, vectors: []vectorIndex{{Name: "v1"}, {Name: "v2"}}}
	if shape(a) != shape(b) {
		t.Fatalf("shape(a) = %s, shape(b) = %s", shape(a), shape(b))
	}
	if b.indexes[0].WriteUnits != 3 {
		t.Fatal("shape changed the table's indexes")
	}
}
