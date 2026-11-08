package dynamodb

import (
	"testing"
	"time"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

const tablePolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111:role/app"},"Action":"dynamodb:GetItem","Resource":"arn:aws:dynamodb:us-east-1:111:table/tbl"}]}`

func TestResourcePolicies(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	arn := "arn:aws:dynamodb:us-east-1:111:table/tbl"
	_, err := e.s.GetResourcePolicy(e.ctx, &gen.GetResourcePolicyInput{ResourceArn: arn})
	wantError(t, err, "PolicyNotFoundException", "Resource-based policy not found")

	put, err := e.s.PutResourcePolicy(e.ctx, &gen.PutResourcePolicyInput{ResourceArn: arn, Policy: tablePolicy})
	if err != nil || put.RevisionId == "" {
		t.Fatalf("PutResourcePolicy = %+v, %v", put, err)
	}
	got, err := e.s.GetResourcePolicy(e.ctx, &gen.GetResourcePolicyInput{ResourceArn: arn})
	if err != nil || got.Policy != tablePolicy || got.RevisionId != put.RevisionId {
		t.Fatalf("GetResourcePolicy = %+v, %v", got, err)
	}
	// Replacing with the current revision works; a stale one is refused.
	e.clock.Advance(time.Second)
	second, err := e.s.PutResourcePolicy(e.ctx, &gen.PutResourcePolicyInput{ResourceArn: arn, Policy: tablePolicy, ExpectedRevisionId: put.RevisionId})
	if err != nil || second.RevisionId == put.RevisionId {
		t.Fatalf("second put = %+v, %v", second, err)
	}
	_, err = e.s.PutResourcePolicy(e.ctx, &gen.PutResourcePolicyInput{ResourceArn: arn, Policy: tablePolicy, ExpectedRevisionId: put.RevisionId})
	wantError(t, err, "PolicyNotFoundException", "has revision id "+second.RevisionId)
	_, err = e.s.DeleteResourcePolicy(e.ctx, &gen.DeleteResourcePolicyInput{ResourceArn: arn, ExpectedRevisionId: put.RevisionId})
	wantError(t, err, "PolicyNotFoundException", "not found")
	del, err := e.s.DeleteResourcePolicy(e.ctx, &gen.DeleteResourcePolicyInput{ResourceArn: arn})
	if err != nil || del.RevisionId != second.RevisionId {
		t.Fatalf("DeleteResourcePolicy = %+v, %v", del, err)
	}
	for _, call := range []func() error{
		func() error {
			_, err := e.s.DeleteResourcePolicy(e.ctx, &gen.DeleteResourcePolicyInput{ResourceArn: arn})
			return err
		},
		func() error {
			_, err := e.s.PutResourcePolicy(e.ctx, &gen.PutResourcePolicyInput{ResourceArn: arn, Policy: tablePolicy, ExpectedRevisionId: "1"})
			return err
		},
	} {
		wantError(t, call(), "PolicyNotFoundException", "not found")
	}
	_, err = e.s.PutResourcePolicy(e.ctx, &gen.PutResourcePolicyInput{ResourceArn: arn, Policy: `{"Statement":[{"Effect":"Allow","Action":"dynamodb:GetItem","Resource":"*"}]}`})
	wantError(t, err, validationError, "needs a Principal")
	for _, call := range []func() error{
		func() error {
			_, err := e.s.PutResourcePolicy(e.ctx, &gen.PutResourcePolicyInput{ResourceArn: arn + "x", Policy: tablePolicy})
			return err
		},
		func() error {
			_, err := e.s.GetResourcePolicy(e.ctx, &gen.GetResourcePolicyInput{ResourceArn: "nope"})
			return err
		},
		func() error {
			_, err := e.s.DeleteResourcePolicy(e.ctx, &gen.DeleteResourcePolicyInput{ResourceArn: "nope"})
			return err
		},
	} {
		wantError(t, call(), "ResourceNotFoundException", "not found")
	}
	// CreateTable can attach one too.
	out, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{"TableName":"withpolicy","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],
		"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST","ResourcePolicy":`+quote(tablePolicy)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := e.s.GetResourcePolicy(e.ctx, &gen.GetResourcePolicyInput{ResourceArn: out.TableDescription.TableArn}); err != nil || got.Policy != tablePolicy {
		t.Fatalf("policy from CreateTable = %+v, %v", got, err)
	}
}

func TestContributorInsights(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	e.createTable(t, "other", "S", "")
	describe := func(index string) *gen.DescribeContributorInsightsOutput {
		t.Helper()
		out, err := e.s.DescribeContributorInsights(e.ctx, &gen.DescribeContributorInsightsInput{TableName: "orders", IndexName: index})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if d := describe(""); d.ContributorInsightsStatus != "DISABLED" || d.ContributorInsightsRuleList != nil {
		t.Fatalf("before = %s", encode(t, d))
	}
	up, err := e.s.UpdateContributorInsights(e.ctx, &gen.UpdateContributorInsightsInput{TableName: "orders", ContributorInsightsAction: "ENABLE"})
	if err != nil || up.ContributorInsightsStatus != "ENABLED" || up.ContributorInsightsMode != insightsAccessed {
		t.Fatalf("enable = %s, %v", encode(t, up), err)
	}
	if _, err := e.s.UpdateContributorInsights(e.ctx, &gen.UpdateContributorInsightsInput{TableName: "orders", IndexName: "byStatus", ContributorInsightsAction: "ENABLE", ContributorInsightsMode: insightsThrottled}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.UpdateContributorInsights(e.ctx, &gen.UpdateContributorInsightsInput{TableName: "other", ContributorInsightsAction: "ENABLE"}); err != nil {
		t.Fatal(err)
	}
	if d := describe("byStatus"); d.ContributorInsightsMode != insightsThrottled || d.ContributorInsightsRuleList[0] != "DynamoDBContributorInsights-PKC-orders-byStatus" {
		t.Fatalf("index = %s", encode(t, d))
	}
	if d := describe(""); d.ContributorInsightsRuleList[1] != "DynamoDBContributorInsights-PKT-orders" {
		t.Fatalf("table = %s", encode(t, d))
	}
	list, err := e.s.ListContributorInsights(e.ctx, &gen.ListContributorInsightsInput{})
	if err != nil || len(list.ContributorInsightsSummaries) != 3 || list.NextToken != "" {
		t.Fatalf("list = %s, %v", encode(t, list), err)
	}
	page, err := e.s.ListContributorInsights(e.ctx, &gen.ListContributorInsightsInput{MaxResults: ptr(int32(2))})
	if err != nil || len(page.ContributorInsightsSummaries) != 2 || page.NextToken != "2" {
		t.Fatalf("first page = %s, %v", encode(t, page), err)
	}
	rest, err := e.s.ListContributorInsights(e.ctx, &gen.ListContributorInsightsInput{MaxResults: ptr(int32(2)), NextToken: page.NextToken})
	if err != nil || len(rest.ContributorInsightsSummaries) != 1 || rest.ContributorInsightsSummaries[0].TableName != "other" {
		t.Fatalf("second page = %s, %v", encode(t, rest), err)
	}
	one, err := e.s.ListContributorInsights(e.ctx, &gen.ListContributorInsightsInput{TableName: "orders"})
	if err != nil || len(one.ContributorInsightsSummaries) != 2 {
		t.Fatalf("one table = %s, %v", encode(t, one), err)
	}
	down, err := e.s.UpdateContributorInsights(e.ctx, &gen.UpdateContributorInsightsInput{TableName: "orders", ContributorInsightsAction: "DISABLE"})
	if err != nil || down.ContributorInsightsStatus != "DISABLED" || describe("").ContributorInsightsStatus != "DISABLED" {
		t.Fatalf("disable = %s, %v", encode(t, down), err)
	}
	for _, tc := range []struct {
		in       gen.UpdateContributorInsightsInput
		typ, msg string
	}{
		{gen.UpdateContributorInsightsInput{TableName: "orders", ContributorInsightsAction: "PAUSE"}, validationError, "contributorInsightsAction"},
		{gen.UpdateContributorInsightsInput{TableName: "orders", ContributorInsightsAction: "ENABLE", ContributorInsightsMode: "ALL"}, validationError, "contributorInsightsMode"},
		{gen.UpdateContributorInsightsInput{TableName: "orders", IndexName: "nope", ContributorInsightsAction: "ENABLE"}, "ResourceNotFoundException", "Index: nope not found"},
		{gen.UpdateContributorInsightsInput{TableName: "missing", ContributorInsightsAction: "ENABLE"}, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.s.UpdateContributorInsights(e.ctx, &tc.in)
		wantError(t, err, tc.typ, tc.msg)
	}
	_, err = e.s.DescribeContributorInsights(e.ctx, &gen.DescribeContributorInsightsInput{TableName: "orders", IndexName: "nope"})
	wantError(t, err, "ResourceNotFoundException", "Index: nope not found")
	_, err = e.s.DescribeContributorInsights(e.ctx, &gen.DescribeContributorInsightsInput{TableName: "missing"})
	wantError(t, err, "ResourceNotFoundException", "not found")
	for _, tc := range []struct {
		in       gen.ListContributorInsightsInput
		typ, msg string
	}{
		{gen.ListContributorInsightsInput{MaxResults: ptr(int32(0))}, validationError, "maxResults"},
		{gen.ListContributorInsightsInput{MaxResults: ptr(int32(101))}, validationError, "maxResults"},
		{gen.ListContributorInsightsInput{NextToken: "x"}, validationError, "Invalid NextToken"},
		{gen.ListContributorInsightsInput{NextToken: "99"}, validationError, "Invalid NextToken"},
		{gen.ListContributorInsightsInput{TableName: "missing"}, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.s.ListContributorInsights(e.ctx, &tc.in)
		wantError(t, err, tc.typ, tc.msg)
	}
}

func TestReplicaAutoScaling(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	d, err := e.s.DescribeTableReplicaAutoScaling(e.ctx, &gen.DescribeTableReplicaAutoScalingInput{TableName: "orders"})
	if err != nil || encode(t, d) != `{"TableAutoScalingDescription":{"TableName":"orders","TableStatus":"ACTIVE"}}` {
		t.Fatalf("describe = %s, %v", encode(t, d), err)
	}
	if _, err := e.s.UpdateTableReplicaAutoScaling(e.ctx, decode[gen.UpdateTableReplicaAutoScalingInput](t, `{"TableName":"orders","GlobalSecondaryIndexUpdates":[{"IndexName":"byStatus"}]}`)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ in, typ, want string }{
		{`{"TableName":"orders","ReplicaUpdates":[{"RegionName":"eu-west-1"}]}`, validationError, "no replica in region eu-west-1"},
		{`{"TableName":"orders","GlobalSecondaryIndexUpdates":[{"IndexName":"nope"}]}`, "ResourceNotFoundException", "Index: nope not found"},
		{`{"TableName":"missing"}`, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.s.UpdateTableReplicaAutoScaling(e.ctx, decode[gen.UpdateTableReplicaAutoScalingInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	_, err = e.s.DescribeTableReplicaAutoScaling(e.ctx, &gen.DescribeTableReplicaAutoScalingInput{TableName: "missing"})
	wantError(t, err, "ResourceNotFoundException", "not found")
}

func TestAdminDatabaseFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	arn := "arn:aws:dynamodb:us-east-1:111:table/tbl"
	if _, err := e.s.PutResourcePolicy(e.ctx, &gen.PutResourcePolicyInput{ResourceArn: arn, Policy: tablePolicy}); err != nil {
		t.Fatal(err)
	}
	e.sabotage(t, `CREATE TRIGGER broken BEFORE UPDATE ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	if _, err := e.s.PutResourcePolicy(e.ctx, &gen.PutResourcePolicyInput{ResourceArn: arn, Policy: tablePolicy}); err == nil {
		t.Error("PutResourcePolicy: no error")
	}
	if _, err := e.s.DeleteResourcePolicy(e.ctx, &gen.DeleteResourcePolicyInput{ResourceArn: arn}); err == nil {
		t.Error("DeleteResourcePolicy: no error")
	}
	if _, err := e.s.UpdateContributorInsights(e.ctx, &gen.UpdateContributorInsightsInput{TableName: "tbl", ContributorInsightsAction: "ENABLE"}); err == nil {
		t.Error("UpdateContributorInsights: no error")
	}
	// A table that's listed but can't be read, then no tables table at all.
	e.sabotage(t, `DROP TRIGGER broken; ALTER TABLE tables RENAME TO old_tables; CREATE TABLE tables (name, account, region);
		INSERT INTO tables VALUES ('tbl', '111', 'us-east-1')`)
	if _, err := e.s.ListContributorInsights(e.ctx, &gen.ListContributorInsightsInput{}); err == nil {
		t.Error("ListContributorInsights with a broken table row: no error")
	}
	e.sabotage(t, `DROP TABLE tables`)
	if _, err := e.s.ListContributorInsights(e.ctx, &gen.ListContributorInsightsInput{}); err == nil {
		t.Error("ListContributorInsights with no tables table: no error")
	}
}
