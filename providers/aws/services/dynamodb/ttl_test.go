package dynamodb

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

func (e *env) ttl(t testing.TB, enabled bool, attribute string) error {
	t.Helper()
	_, err := e.s.UpdateTimeToLive(e.ctx, decode[gen.UpdateTimeToLiveInput](t, fmt.Sprintf(`{"TableName":"tbl","TimeToLiveSpecification":{"Enabled":%v,"AttributeName":%q}}`, enabled, attribute)))
	return err
}

func (e *env) keys(t testing.TB) string {
	t.Helper()
	out, err := e.s.Scan(e.ctx, decode[gen.ScanInput](t, `{"TableName":"tbl","ProjectionExpression":"pk"}`))
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, item := range out.Items {
		keys = append(keys, *item["pk"].S)
	}
	return strings.Join(keys, ",")
}

func TestTimeToLiveDeletesExpiredItems(t *testing.T) {
	e := newEnv(t)
	_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{"TableName":"tbl","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"},{"AttributeName":"g","AttributeType":"S"}],
		"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST",
		"GlobalSecondaryIndexes":[{"IndexName":"byG","KeySchema":[{"AttributeName":"g","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	now := e.clock.Now().Unix()
	// Before TTL is on, an item with a past expiry stays.
	e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"past"},"g":{"S":"x"},"exp":{"N":"%d.9"}}`, now-10))
	e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"future"},"exp":{"N":"%d"}}`, now+120))
	e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"ancient"},"exp":{"N":"%d"}}`, now-6*365*24*3600))
	e.put(t, "tbl", `{"pk":{"S":"text"},"exp":{"S":"soon"}}`)
	e.put(t, "tbl", `{"pk":{"S":"huge"},"exp":{"N":"1e30"}}`)
	e.put(t, "tbl", `{"pk":{"S":"none"}}`)
	if _, err := e.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := e.keys(t); got != "ancient,future,huge,none,past,text" {
		t.Fatalf("before TTL = %s", got)
	}
	if err := e.ttl(t, true, "exp"); err != nil {
		t.Fatal(err)
	}
	// An item written after TTL is on expires too.
	e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"later"},"exp":{"N":"%d"}}`, now+30))
	e.clock.Advance(time.Minute)
	if _, err := e.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := e.keys(t); got != "ancient,future,huge,none,text" {
		t.Errorf("after a minute = %s", got)
	}
	var entries int
	if err := e.s.db.QueryRow(`SELECT COUNT(*) FROM index_items`).Scan(&entries); err != nil || entries != 0 {
		t.Errorf("%d index entries remain, %v", entries, err)
	}
	// Turning TTL off stops expiry.
	if err := e.ttl(t, false, "exp"); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(5 * time.Minute)
	if err := e.s.expireItems(context.Background(), schedulerTimer()); err != nil {
		t.Fatal(err)
	}
	if got := e.keys(t); got != "ancient,future,huge,none,text" {
		t.Errorf("after turning TTL off = %s", got)
	}
}

func TestTimeToLiveExpiresInBatches(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	if err := e.ttl(t, true, "exp"); err != nil {
		t.Fatal(err)
	}
	past := e.clock.Now().Unix() - 1
	for i := 0; i < expireBatch+1; i += 25 {
		var puts []string
		for j := i; j < min(i+25, expireBatch+1); j++ {
			puts = append(puts, fmt.Sprintf(`{"PutRequest":{"Item":{"pk":{"S":"k%d"},"exp":{"N":"%d"}}}}`, j, past))
		}
		if _, err := e.s.BatchWriteItem(e.ctx, decode[gen.BatchWriteItemInput](t, `{"RequestItems":{"tbl":[`+strings.Join(puts, ",")+`]}}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.s.expireItems(context.Background(), schedulerTimer()); err != nil {
		t.Fatal(err)
	}
	if got := e.keys(t); got != "" {
		t.Errorf("left after expiry: %d items", strings.Count(got, ",")+1)
	}
}

func TestExpiryStopsWhenItsDeadlinePasses(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.s.expireItems(ctx, schedulerTimer()); err != context.Canceled {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestDescribeAndValidateTimeToLive(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	describe := func() string {
		out, err := e.s.DescribeTimeToLive(e.ctx, &gen.DescribeTimeToLiveInput{TableName: "tbl"})
		if err != nil {
			t.Fatal(err)
		}
		return encode(t, out)
	}
	if got := describe(); got != `{"TimeToLiveDescription":{"TimeToLiveStatus":"DISABLED"}}` {
		t.Errorf("before = %s", got)
	}
	out, err := e.s.UpdateTimeToLive(e.ctx, decode[gen.UpdateTimeToLiveInput](t, `{"TableName":"tbl","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"exp"}}`))
	if err != nil || encode(t, out) != `{"TimeToLiveSpecification":{"AttributeName":"exp","Enabled":true}}` {
		t.Fatalf("UpdateTimeToLive = %s, %v", encode(t, out), err)
	}
	if got := describe(); got != `{"TimeToLiveDescription":{"AttributeName":"exp","TimeToLiveStatus":"ENABLED"}}` {
		t.Errorf("after = %s", got)
	}
	for _, tc := range []struct{ in, typ, want string }{
		{`{"TableName":"tbl"}`, validationError, "must have both Enabled and AttributeName"},
		{`{"TableName":"tbl","TimeToLiveSpecification":{"AttributeName":"exp"}}`, validationError, "must have both Enabled and AttributeName"},
		{`{"TableName":"tbl","TimeToLiveSpecification":{"Enabled":true}}`, validationError, "must have both Enabled and AttributeName"},
		{`{"TableName":"tbl","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"` + strings.Repeat("a", 65536) + `"}}`, validationError, "longer than 65535 bytes"},
		{`{"TableName":"tbl","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"other"}}`, validationError, "TimeToLive is already enabled"},
		{`{"TableName":"tbl","TimeToLiveSpecification":{"Enabled":false,"AttributeName":"other"}}`, validationError, "active on a different AttributeName: current AttributeName is exp"},
		{`{"TableName":"missing","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"exp"}}`, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.s.UpdateTimeToLive(e.ctx, decode[gen.UpdateTimeToLiveInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	if err := e.ttl(t, false, "exp"); err != nil {
		t.Fatal(err)
	}
	wantError(t, e.ttl(t, false, "exp"), validationError, "TimeToLive is already disabled")
	_, err = e.s.DescribeTimeToLive(e.ctx, &gen.DescribeTimeToLiveInput{TableName: "missing"})
	wantError(t, err, "ResourceNotFoundException", "not found")
}

func TestTimeToLiveDatabaseFailuresAreReported(t *testing.T) {
	for name, sabotage := range map[string]string{
		"table update":  `CREATE TRIGGER broken BEFORE UPDATE ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END`,
		"item update":   `CREATE TRIGGER broken BEFORE UPDATE ON items BEGIN SELECT RAISE(ABORT, 'broken'); END`,
		"item read":     `ALTER TABLE items RENAME TO old_items; CREATE TABLE items (table_id, hk, rk, size, expires)`,
		"expiry delete": `CREATE TRIGGER broken BEFORE DELETE ON items BEGIN SELECT RAISE(ABORT, 'broken'); END`,
	} {
		e := newEnv(t)
		e.createTable(t, "tbl", "S", "")
		e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"a"},"exp":{"N":"%d"}}`, e.clock.Now().Unix()-1))
		if name == "expiry delete" {
			if err := e.ttl(t, true, "exp"); err != nil {
				t.Fatal(err)
			}
			e.sabotage(t, sabotage)
			if err := e.s.expireItems(context.Background(), schedulerTimer()); err == nil {
				t.Errorf("%s: no error", name)
			}
			continue
		}
		e.sabotage(t, sabotage)
		if err := e.ttl(t, true, "exp"); err == nil {
			t.Errorf("%s: no error turning TTL on", name)
		}
	}
	// Turning TTL off can fail too, and so can finding expired items.
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	if err := e.ttl(t, true, "exp"); err != nil {
		t.Fatal(err)
	}
	e.sabotage(t, `CREATE TRIGGER broken BEFORE UPDATE ON items BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	e.put(t, "tbl", `{"pk":{"S":"a"}}`)
	if err := e.ttl(t, false, "exp"); err == nil {
		t.Error("no error turning TTL off")
	}
	e.sabotage(t, `DROP TABLE items`)
	if err := e.s.expireItems(context.Background(), schedulerTimer()); err == nil {
		t.Error("no error finding expired items")
	}
}

func (e *env) tags(t testing.TB) string {
	t.Helper()
	out, err := e.s.ListTagsOfResource(e.ctx, &gen.ListTagsOfResourceInput{ResourceArn: "arn:aws:dynamodb:us-east-1:111:table/tbl"})
	if err != nil {
		t.Fatal(err)
	}
	return encode(t, out)
}

func TestTags(t *testing.T) {
	e := newEnv(t)
	_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{"TableName":"tbl","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],
		"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST","Tags":[{"Key":"team","Value":"core"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := e.tags(t); got != `{"Tags":[{"Key":"team","Value":"core"}]}` {
		t.Errorf("after create = %s", got)
	}
	arn := "arn:aws:dynamodb:us-east-1:111:table/tbl"
	if _, err := e.s.TagResource(e.ctx, decode[gen.TagResourceInput](t, `{"ResourceArn":"`+arn+`","Tags":[{"Key":"env","Value":""},{"Key":"team","Value":"data"}]}`)); err != nil {
		t.Fatal(err)
	}
	if got := e.tags(t); got != `{"Tags":[{"Key":"env","Value":""},{"Key":"team","Value":"data"}]}` {
		t.Errorf("after tagging = %s", got)
	}
	if _, err := e.s.UntagResource(e.ctx, decode[gen.UntagResourceInput](t, `{"ResourceArn":"`+arn+`","TagKeys":["team","absent"]}`)); err != nil {
		t.Fatal(err)
	}
	if got := e.tags(t); got != `{"Tags":[{"Key":"env","Value":""}]}` {
		t.Errorf("after untagging = %s", got)
	}
	var fifty []string
	for i := range 49 {
		fifty = append(fifty, fmt.Sprintf(`{"Key":"k%d","Value":"v"}`, i))
	}
	if _, err := e.s.TagResource(e.ctx, decode[gen.TagResourceInput](t, `{"ResourceArn":"`+arn+`","Tags":[`+strings.Join(fifty, ",")+`]}`)); err != nil {
		t.Fatalf("50 tags: %v", err)
	}
	for _, tc := range []struct{ in, typ, want string }{
		{`{"ResourceArn":"` + arn + `","Tags":[{"Key":"one-more","Value":"v"}]}`, validationError, "Too many tags"},
		{`{"ResourceArn":"` + arn + `","Tags":[{"Key":"","Value":"v"}]}`, validationError, "tags.member.key"},
		{`{"ResourceArn":"` + arn + `","Tags":[{"Key":"` + strings.Repeat("k", 129) + `","Value":"v"}]}`, validationError, "tags.member.key"},
		{`{"ResourceArn":"` + arn + `","Tags":[{"Key":"k0","Value":"` + strings.Repeat("v", 257) + `"}]}`, validationError, "tags.member.value"},
		{`{"ResourceArn":"` + arn + `","Tags":[{"Key":"aws:x","Value":"v"}]}`, validationError, "reserved prefix aws:"},
		{`{"ResourceArn":"arn:aws:dynamodb:eu-west-1:111:table/tbl","Tags":[{"Key":"k","Value":"v"}]}`, "ResourceNotFoundException", "not found"},
		{`{"ResourceArn":"arn:aws:dynamodb:us-east-1:222:table/tbl","Tags":[{"Key":"k","Value":"v"}]}`, "ResourceNotFoundException", "not found"},
		{`{"ResourceArn":"` + arn + `/index/byG","Tags":[{"Key":"k","Value":"v"}]}`, "ResourceNotFoundException", "not found"},
		{`{"ResourceArn":"arn:aws:dynamodb:us-east-1:111:table/missing","Tags":[{"Key":"k","Value":"v"}]}`, "ResourceNotFoundException", "not found"},
		{`{"ResourceArn":"arn:aws:dynamodb:us-east-1:111:table/x","Tags":[{"Key":"k","Value":"v"}]}`, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.s.TagResource(e.ctx, decode[gen.TagResourceInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	_, err = e.s.ListTagsOfResource(e.ctx, &gen.ListTagsOfResourceInput{ResourceArn: "arn:aws:dynamodb:us-east-1:111:table/missing"})
	wantError(t, err, "ResourceNotFoundException", "not found")
	_, err = e.s.UntagResource(e.ctx, &gen.UntagResourceInput{ResourceArn: "nope", TagKeys: []string{"k"}})
	wantError(t, err, "ResourceNotFoundException", "not found")
}

func TestTagDatabaseFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	arn := "arn:aws:dynamodb:us-east-1:111:table/tbl"
	e.sabotage(t, `CREATE TRIGGER broken BEFORE UPDATE ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.s.TagResource(e.ctx, &gen.TagResourceInput{ResourceArn: arn, Tags: []gen.Tag{{Key: "k", Value: "v"}}})
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE tables`)
	_, err = e.s.ListTagsOfResource(e.ctx, &gen.ListTagsOfResourceInput{ResourceArn: arn})
	wantInternal(t, err)
}

func TestLimitsAndEndpoints(t *testing.T) {
	e := newEnv(t)
	limits, err := e.s.DescribeLimits(e.ctx, &gen.DescribeLimitsInput{})
	if err != nil || encode(t, limits) != `{"AccountMaxReadCapacityUnits":80000,"AccountMaxWriteCapacityUnits":80000,"TableMaxReadCapacityUnits":40000,"TableMaxWriteCapacityUnits":40000}` {
		t.Errorf("DescribeLimits = %s, %v", encode(t, limits), err)
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{}`)).WithContext(e.ctx)
	r.Host = "localhost:4750"
	r.Header.Set("X-Amz-Target", "DynamoDB_20120810.DescribeEndpoints")
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	if w.Body.String() != `{"Endpoints":[{"Address":"localhost:4750","CachePeriodInMinutes":1440}]}` {
		t.Errorf("DescribeEndpoints = %s", w.Body)
	}
	if out, err := e.s.DescribeEndpoints(e.ctx, &gen.DescribeEndpointsRequest{}); err != nil || out.Endpoints[0].Address != "" {
		t.Errorf("without a host = %s, %v", encode(t, out), err)
	}
}

// schedulerTimer is the timer the expiry job runs on.
func schedulerTimer() scheduler.Timer {
	return scheduler.Timer{Kind: expireTimerKind, Key: "all", Every: expireEvery}
}
