package dynamodb

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

func (e *env) streamTable(t testing.TB, view string) {
	t.Helper()
	_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{"TableName":"tbl","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],
		"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST","StreamSpecification":{"StreamEnabled":true,"StreamViewType":"`+view+`"}}`))
	if err != nil {
		t.Fatal(err)
	}
}

// events returns a stream's records as "NAME keys new old" lines.
func (e *env) events(t testing.TB, st Stream) []string {
	t.Helper()
	got, err := e.s.StreamEvents(e.ctx, st.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range got {
		var r streamRecord
		if err := json.Unmarshal(ev.Record, &r); err != nil {
			t.Fatal(err)
		}
		line := r.EventName + " " + encode(t, r.Dynamodb.Keys) + " new=" + encode(t, r.Dynamodb.NewImage) + " old=" + encode(t, r.Dynamodb.OldImage)
		if r.UserIdentity != nil {
			line += " by=" + r.UserIdentity.PrincipalID
		}
		out = append(out, line)
	}
	return out
}

func (e *env) onlyStream(t testing.TB) Stream {
	t.Helper()
	streams, err := e.s.StreamsOf(e.ctx, "tbl", 0, 10)
	if err != nil || len(streams) == 0 {
		t.Fatalf("streams = %v, %v", streams, err)
	}
	return streams[len(streams)-1]
}

func TestStreamsRecordEveryChange(t *testing.T) {
	for _, tc := range []struct {
		view string
		want []string
	}{
		{viewBoth, []string{
			`INSERT {"pk":{"S":"a"}} new={"pk":{"S":"a"},"v":{"N":"1"}} old=null`,
			`MODIFY {"pk":{"S":"a"}} new={"pk":{"S":"a"},"v":{"N":"2"}} old={"pk":{"S":"a"},"v":{"N":"1"}}`,
			`REMOVE {"pk":{"S":"a"}} new=null old={"pk":{"S":"a"},"v":{"N":"2"}}`,
		}},
		{viewKeys, []string{`INSERT {"pk":{"S":"a"}} new=null old=null`, `MODIFY {"pk":{"S":"a"}} new=null old=null`, `REMOVE {"pk":{"S":"a"}} new=null old=null`}},
		{viewNew, []string{`INSERT {"pk":{"S":"a"}} new={"pk":{"S":"a"},"v":{"N":"1"}} old=null`, `MODIFY {"pk":{"S":"a"}} new={"pk":{"S":"a"},"v":{"N":"2"}} old=null`, `REMOVE {"pk":{"S":"a"}} new=null old=null`}},
		{viewOld, []string{`INSERT {"pk":{"S":"a"}} new=null old=null`, `MODIFY {"pk":{"S":"a"}} new=null old={"pk":{"S":"a"},"v":{"N":"1"}}`, `REMOVE {"pk":{"S":"a"}} new=null old={"pk":{"S":"a"},"v":{"N":"2"}}`}},
	} {
		e := newEnv(t)
		e.streamTable(t, tc.view)
		e.put(t, "tbl", `{"pk":{"S":"a"},"v":{"N":"1"}}`)
		e.put(t, "tbl", `{"pk":{"S":"a"},"v":{"N":"1"}}`) // Unchanged, so not recorded.
		if _, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}},"UpdateExpression":"SET v = :two","ExpressionAttributeValues":{":two":{"N":"2"}}}`)); err != nil {
			t.Fatal(err)
		}
		for range 2 { // The second delete finds nothing, so it isn't recorded.
			if _, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}}}`)); err != nil {
				t.Fatal(err)
			}
		}
		if got := e.events(t, e.onlyStream(t)); strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
			t.Errorf("%s:\n%s\nwant\n%s", tc.view, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
		}
	}
}

func TestStreamRecordsCarryTheirMetadata(t *testing.T) {
	e := newEnv(t)
	e.streamTable(t, viewKeys)
	e.put(t, "tbl", `{"pk":{"S":"a"}}`)
	got, err := e.s.StreamEvents(e.ctx, e.onlyStream(t).ID, 0, 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("events = %v, %v", got, err)
	}
	var r map[string]any
	if err := json.Unmarshal(got[0].Record, &r); err != nil {
		t.Fatal(err)
	}
	ddb := r["dynamodb"].(map[string]any)
	if r["awsRegion"] != "us-east-1" || r["eventSource"] != "aws:dynamodb" || r["eventVersion"] != "1.1" || len(r["eventID"].(string)) != 32 ||
		ddb["StreamViewType"] != "KEYS_ONLY" || ddb["SizeBytes"] != float64(3) || ddb["ApproximateCreationDateTime"] != float64(1767323045) {
		t.Errorf("record = %s", got[0].Record)
	}
}

func TestBatchesTransactionsAndTTLAreRecorded(t *testing.T) {
	e := newEnv(t)
	e.streamTable(t, viewNew)
	if err := e.ttl(t, true, "exp"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.BatchWriteItem(e.ctx, decode[gen.BatchWriteItemInput](t, `{"RequestItems":{"tbl":[{"PutRequest":{"Item":{"pk":{"S":"b"}}}}]}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.transact(t, `{"Put":{"TableName":"tbl","Item":{"pk":{"S":"t"}}}},{"ConditionCheck":{"TableName":"tbl","Key":{"pk":{"S":"b"}},"ConditionExpression":"attribute_exists(pk)"}}`); err != nil {
		t.Fatal(err)
	}
	e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"x"},"exp":{"N":"%d"}}`, e.clock.Now().Unix()-1))
	e.clock.Advance(time.Minute)
	if _, err := e.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := e.events(t, e.onlyStream(t))
	want := []string{
		`INSERT {"pk":{"S":"b"}} new={"pk":{"S":"b"}} old=null`,
		`INSERT {"pk":{"S":"t"}} new={"pk":{"S":"t"}} old=null`,
		fmt.Sprintf(`INSERT {"pk":{"S":"x"}} new={"exp":{"N":"%d"},"pk":{"S":"x"}} old=null`, e.clock.Now().Add(-time.Minute).Unix()-1),
		`REMOVE {"pk":{"S":"x"}} new=null old=null by=dynamodb.amazonaws.com`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestStreamLifecycle(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	desc := func() *gen.TableDescription {
		out, err := e.s.DescribeTable(e.ctx, &gen.DescribeTableInput{TableName: "tbl"})
		if err != nil {
			t.Fatal(err)
		}
		return out.Table
	}
	if d := desc(); d.LatestStreamArn != "" || d.StreamSpecification != nil {
		t.Fatalf("before = %s", encode(t, d))
	}
	out, err := e.updateTbl(t, `"StreamSpecification":{"StreamEnabled":true,"StreamViewType":"NEW_IMAGE"}`)
	if err != nil {
		t.Fatal(err)
	}
	wantARN := "arn:aws:dynamodb:us-east-1:111:table/tbl/stream/2026-01-02T03:04:05.000"
	if d := out.TableDescription; d.LatestStreamArn != wantARN || d.LatestStreamLabel != "2026-01-02T03:04:05.000" || d.StreamSpecification.StreamViewType != "NEW_IMAGE" {
		t.Fatalf("after enabling = %s", encode(t, d))
	}
	st, err := e.s.StreamByARN(e.ctx, wantARN)
	if err != nil || !st.Enabled || st.ViewType != viewNew || st.TableName != "tbl" || string(st.KeySchema) != `[{"AttributeName":"pk","KeyType":"HASH"}]` {
		t.Fatalf("stream = %+v, %v", st, err)
	}
	_, err = e.updateTbl(t, `"StreamSpecification":{"StreamEnabled":true,"StreamViewType":"KEYS_ONLY"}`)
	wantError(t, err, validationError, "Table already has an enabled stream: "+wantARN)
	// Turning it off keeps the stream, now disabled, as the latest.
	if out, err = e.updateTbl(t, `"StreamSpecification":{"StreamEnabled":false}`); err != nil || out.TableDescription.StreamSpecification != nil || out.TableDescription.LatestStreamArn != wantARN {
		t.Fatalf("after disabling = %s, %v", encode(t, out), err)
	}
	if st, _ := e.s.StreamByARN(e.ctx, wantARN); st.Enabled {
		t.Error("the stream is still enabled")
	}
	_, err = e.updateTbl(t, `"StreamSpecification":{"StreamEnabled":false}`)
	wantError(t, err, validationError, "doesn't have an enabled stream")
	// A new stream gets a new label, and deleting the table turns it off.
	e.clock.Advance(time.Second)
	if _, err := e.updateTbl(t, `"StreamSpecification":{"StreamEnabled":true,"StreamViewType":"KEYS_ONLY"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "tbl"}); err != nil {
		t.Fatal(err)
	}
	streams, err := e.s.StreamsOf(e.ctx, "", 0, 10)
	if err != nil || len(streams) != 2 || streams[1].Enabled || streams[1].Label != "2026-01-02T03:04:06.000" {
		t.Fatalf("streams after delete = %+v, %v", streams, err)
	}
	// Streams and records go 24 hours after they're turned off or written.
	e.clock.Advance(streamRetention)
	if err := e.s.expireItems(context.Background(), schedulerTimer()); err != nil {
		t.Fatal(err)
	}
	if streams, _ := e.s.StreamsOf(e.ctx, "", 0, 10); len(streams) != 0 {
		t.Errorf("%d streams remain", len(streams))
	}
}

func TestStreamSpecValidation(t *testing.T) {
	e := newEnv(t)
	base := `"TableName":"tbl","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST"`
	for spec, want := range map[string]string{
		`{"StreamEnabled":true}`:                               "StreamViewType must be set",
		`{"StreamEnabled":true,"StreamViewType":"ALL"}`:        "streamSpecification.streamViewType",
		`{"StreamEnabled":false,"StreamViewType":"NEW_IMAGE"}`: "can't be set when StreamEnabled is false",
		`{"StreamViewType":"NEW_IMAGE"}`:                       "can't be set when StreamEnabled is false",
	} {
		_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{`+base+`,"StreamSpecification":`+spec+`}`))
		wantError(t, err, validationError, want)
	}
	if _, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{`+base+`,"StreamSpecification":{"StreamEnabled":false}}`)); err != nil {
		t.Errorf("disabled stream: %v", err)
	}
}

func TestStreamLookups(t *testing.T) {
	e := newEnv(t)
	e.streamTable(t, viewKeys)
	e.createTable(t, "other", "S", "")
	st := e.onlyStream(t)
	for _, arn := range []string{"nope", st.ARN + "x", strings.Replace(st.ARN, "us-east-1", "eu-west-1", 1), strings.TrimSuffix(st.ARN, "/stream/"+st.Label)} {
		if _, err := e.s.StreamByARN(e.ctx, arn); err != ErrNoStream {
			t.Errorf("%s: err = %v", arn, err)
		}
	}
	if streams, err := e.s.StreamsOf(e.ctx, "other", 0, 10); err != nil || len(streams) != 0 {
		t.Errorf("other table's streams = %v, %v", streams, err)
	}
	if first, last, err := e.s.StreamBounds(e.ctx, st.ID); err != nil || first != 0 || last != 0 {
		t.Errorf("empty bounds = %d, %d, %v", first, last, err)
	}
	e.put(t, "tbl", `{"pk":{"S":"a"}}`)
	e.put(t, "tbl", `{"pk":{"S":"b"}}`)
	if first, last, err := e.s.StreamBounds(e.ctx, st.ID); err != nil || first != 1 || last != 2 {
		t.Errorf("bounds = %d, %d, %v", first, last, err)
	}
	if got, err := e.s.StreamEvents(e.ctx, st.ID, 1, 10); err != nil || len(got) != 1 || got[0].Seq != 2 {
		t.Errorf("events after 1 = %v, %v", got, err)
	}
}

func TestStreamDatabaseFailuresAreReported(t *testing.T) {
	for name, sabotage := range map[string]string{
		"record insert": `CREATE TRIGGER broken BEFORE INSERT ON stream_records BEGIN SELECT RAISE(ABORT, 'broken'); END`,
		"stream insert": `CREATE TRIGGER broken BEFORE INSERT ON streams BEGIN SELECT RAISE(ABORT, 'broken'); END`,
		"table update":  `CREATE TRIGGER broken AFTER UPDATE OF stream_id ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END`,
		"stream update": `CREATE TRIGGER broken BEFORE UPDATE ON streams BEGIN SELECT RAISE(ABORT, 'broken'); END`,
	} {
		e := newEnv(t)
		e.streamTable(t, viewKeys)
		e.sabotage(t, sabotage)
		var err error
		switch name {
		case "record insert":
			_, err = e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"tbl","Item":{"pk":{"S":"a"}}}`))
		case "stream insert", "table update":
			_, err = e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{"TableName":"two","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],
				"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST","StreamSpecification":{"StreamEnabled":true,"StreamViewType":"KEYS_ONLY"}}`))
		default:
			_, err = e.updateTbl(t, `"StreamSpecification":{"StreamEnabled":false}`)
		}
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// Disabling can also fail at the table, during a table delete, and while pruning or reading.
	e := newEnv(t)
	e.streamTable(t, viewKeys)
	e.sabotage(t, `CREATE TRIGGER broken AFTER UPDATE OF stream_id ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	if _, err := e.updateTbl(t, `"StreamSpecification":{"StreamEnabled":false}`); err == nil {
		t.Error("no error disabling")
	}
	e.sabotage(t, `DROP TRIGGER broken; CREATE TRIGGER broken BEFORE UPDATE ON streams BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	if _, err := e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "tbl"}); err == nil {
		t.Error("no error deleting")
	}
	e.sabotage(t, `DROP TRIGGER broken; CREATE TRIGGER broken BEFORE DELETE ON stream_records BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	e.put(t, "tbl", `{"pk":{"S":"a"}}`)
	e.clock.Advance(streamRetention)
	if err := e.s.expireItems(context.Background(), schedulerTimer()); err == nil {
		t.Error("no error pruning")
	}
	e.sabotage(t, `DROP TABLE stream_records`)
	if _, err := e.s.StreamEvents(e.ctx, 1, 0, 10); err == nil {
		t.Error("no error reading events")
	}
	if _, _, err := e.s.StreamBounds(e.ctx, 1); err == nil {
		t.Error("no error reading bounds")
	}
	e.sabotage(t, `DROP TABLE streams`)
	if _, err := e.s.StreamsOf(e.ctx, "", 0, 10); err == nil {
		t.Error("no error listing")
	}
	if _, err := e.s.StreamByARN(e.ctx, "arn:aws:dynamodb:us-east-1:111:table/tbl/stream/x"); err == nil || err == ErrNoStream {
		t.Errorf("lookup err = %v", err)
	}
	if _, err := e.s.DescribeTable(e.ctx, &gen.DescribeTableInput{TableName: "tbl"}); err == nil {
		t.Error("no error describing")
	}
}

func (e *env) updateTbl(t testing.TB, in string) (*gen.UpdateTableOutput, error) {
	t.Helper()
	return e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"tbl",`+in+`}`))
}

func TestExpiryFailuresAreReported(t *testing.T) {
	for name, sabotage := range map[string]string{
		"table lookup":  `ALTER TABLE tables RENAME TO old_tables`,
		"item read":     `ALTER TABLE items RENAME TO old_items; CREATE TABLE items (table_id, hk, rk, segment, size, item, expires); INSERT INTO items SELECT table_id, hk, rk, segment, size, NULL, expires FROM old_items`,
		"stream record": `CREATE TRIGGER broken BEFORE INSERT ON stream_records BEGIN SELECT RAISE(ABORT, 'broken'); END`,
	} {
		e := newEnv(t)
		e.streamTable(t, viewKeys)
		if err := e.ttl(t, true, "exp"); err != nil {
			t.Fatal(err)
		}
		e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"a"},"exp":{"N":"%d"}}`, e.clock.Now().Unix()-1))
		e.sabotage(t, sabotage)
		if err := e.s.expireItems(context.Background(), schedulerTimer()); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
