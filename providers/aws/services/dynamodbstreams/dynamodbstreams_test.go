package dynamodbstreams

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb"
	ddb "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodbstreams/api"
)

type env struct {
	tables *dynamodb.Service
	s      *Service
	clock  *clock.Fake
	ctx    context.Context
	db     *store.Manager
}

func newEnv(t *testing.T) *env {
	t.Helper()
	m := store.New(t.TempDir(), store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	fake := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	k := kernel.Kernel{Store: m, Clock: fake, Scheduler: scheduler.New(scheduler.DefaultOptions(fake))}
	tables := dynamodb.New()
	s := New(tables)
	for _, svc := range []kernel.Service{tables, s} {
		if err := svc.Start(context.Background(), k); err != nil {
			t.Fatal(err)
		}
	}
	p := kernel.Principal{Scope: kernel.Scope{Provider: "aws", Path: []kernel.ScopeSegment{{Key: "account", Value: "111"}, {Key: "region", Value: "us-east-1"}}}}
	return &env{tables: tables, s: s, clock: fake, ctx: kernel.WithPrincipal(context.Background(), p), db: m}
}

func decode[T any](t *testing.T, s string) *T {
	t.Helper()
	v := new(T)
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatalf("decode %s: %v", s, err)
	}
	return v
}

func encode(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func wantError(t *testing.T, err error, typ, message string) {
	t.Helper()
	var e *awserr.Error
	if !errors.As(err, &e) || !strings.HasSuffix(e.Type, typ) || !strings.Contains(e.Message, message) {
		t.Fatalf("err = %v, want %s containing %q", err, typ, message)
	}
}

// table creates a table with a stream and returns the stream's ARN.
func (e *env) table(t *testing.T, name string) string {
	t.Helper()
	out, err := e.tables.CreateTable(e.ctx, decode[ddb.CreateTableInput](t, `{"TableName":"`+name+`","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],
		"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST","StreamSpecification":{"StreamEnabled":true,"StreamViewType":"NEW_AND_OLD_IMAGES"}}`))
	if err != nil {
		t.Fatal(err)
	}
	return out.TableDescription.LatestStreamArn
}

func (e *env) put(t *testing.T, table, pk string) {
	t.Helper()
	if _, err := e.tables.PutItem(e.ctx, decode[ddb.PutItemInput](t, `{"TableName":"`+table+`","Item":{"pk":{"S":"`+pk+`"}}}`)); err != nil {
		t.Fatal(err)
	}
}

func (e *env) shard(t *testing.T, arn string) string {
	t.Helper()
	out, err := e.s.DescribeStream(e.ctx, &gen.DescribeStreamInput{StreamArn: arn})
	if err != nil {
		t.Fatal(err)
	}
	return out.StreamDescription.Shards[0].ShardId
}

func (e *env) iterator(t *testing.T, arn, kind, seq string) string {
	t.Helper()
	out, err := e.s.GetShardIterator(e.ctx, &gen.GetShardIteratorInput{StreamArn: arn, ShardId: e.shard(t, arn), ShardIteratorType: kind, SequenceNumber: seq})
	if err != nil {
		t.Fatal(err)
	}
	return out.ShardIterator
}

// keys returns the partition keys of records, with their event names.
func keys(out *gen.GetRecordsOutput) string {
	var got []string
	for _, r := range out.Records {
		got = append(got, r.EventName+":"+*r.Dynamodb.Keys["pk"].S)
	}
	return strings.Join(got, ",")
}

func TestReadingAStream(t *testing.T) {
	e := newEnv(t)
	arn := e.table(t, "tbl")
	for _, pk := range []string{"a", "b", "c"} {
		e.put(t, "tbl", pk)
	}
	if _, err := e.tables.DeleteItem(e.ctx, decode[ddb.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"a"}}}`)); err != nil {
		t.Fatal(err)
	}
	out, err := e.s.GetRecords(e.ctx, &gen.GetRecordsInput{ShardIterator: e.iterator(t, arn, "TRIM_HORIZON", ""), Limit: ptr(int32(2))})
	if err != nil || keys(out) != "INSERT:a,INSERT:b" {
		t.Fatalf("first page = %s, %v", keys(out), err)
	}
	r := out.Records[0]
	if r.EventSource != "aws:dynamodb" || r.AwsRegion != "us-east-1" || r.Dynamodb.SequenceNumber != "000000000000000000001" || r.Dynamodb.StreamViewType != "NEW_AND_OLD_IMAGES" || r.Dynamodb.NewImage == nil {
		t.Errorf("record = %s", encode(t, r))
	}
	next, err := e.s.GetRecords(e.ctx, &gen.GetRecordsInput{ShardIterator: out.NextShardIterator})
	if err != nil || keys(next) != "INSERT:c,REMOVE:a" || next.Records[1].Dynamodb.OldImage == nil {
		t.Fatalf("second page = %s, %v", keys(next), err)
	}
	// An open shard always has a next position, even with nothing new yet.
	empty, err := e.s.GetRecords(e.ctx, &gen.GetRecordsInput{ShardIterator: next.NextShardIterator})
	if err != nil || len(empty.Records) != 0 || empty.NextShardIterator == "" {
		t.Fatalf("empty page = %s, %v", encode(t, empty), err)
	}
	e.put(t, "tbl", "d")
	if got, _ := e.s.GetRecords(e.ctx, &gen.GetRecordsInput{ShardIterator: empty.NextShardIterator}); keys(got) != "INSERT:d" {
		t.Errorf("after a new write = %s", keys(got))
	}
	for kind, want := range map[string]string{"LATEST": "", "AT_SEQUENCE_NUMBER": "INSERT:b,INSERT:c,REMOVE:a,INSERT:d", "AFTER_SEQUENCE_NUMBER": "INSERT:c,REMOVE:a,INSERT:d"} {
		got, err := e.s.GetRecords(e.ctx, &gen.GetRecordsInput{ShardIterator: e.iterator(t, arn, kind, "000000000000000000002")})
		if err != nil || keys(got) != want {
			t.Errorf("%s = %s, %v", kind, keys(got), err)
		}
	}
}

func TestATurnedOffStreamCloses(t *testing.T) {
	e := newEnv(t)
	arn := e.table(t, "tbl")
	e.put(t, "tbl", "a")
	it := e.iterator(t, arn, "TRIM_HORIZON", "")
	if _, err := e.tables.UpdateTable(e.ctx, decode[ddb.UpdateTableInput](t, `{"TableName":"tbl","StreamSpecification":{"StreamEnabled":false}}`)); err != nil {
		t.Fatal(err)
	}
	out, err := e.s.GetRecords(e.ctx, &gen.GetRecordsInput{ShardIterator: it})
	if err != nil || keys(out) != "INSERT:a" || out.NextShardIterator != "" {
		t.Fatalf("closed shard = %s, %v", encode(t, out), err)
	}
	// Reading part of a closed shard still leaves a next position.
	e2 := newEnv(t)
	arn2 := e2.table(t, "tbl")
	e2.put(t, "tbl", "a")
	e2.put(t, "tbl", "b")
	it2 := e2.iterator(t, arn2, "TRIM_HORIZON", "")
	if _, err := e2.tables.DeleteTable(e2.ctx, &ddb.DeleteTableInput{TableName: "tbl"}); err != nil {
		t.Fatal(err)
	}
	partial, err := e2.s.GetRecords(e2.ctx, &gen.GetRecordsInput{ShardIterator: it2, Limit: ptr(int32(1))})
	if err != nil || keys(partial) != "INSERT:a" || partial.NextShardIterator == "" {
		t.Fatalf("partial read of a closed shard = %s, %v", encode(t, partial), err)
	}
}

func TestDescribeStream(t *testing.T) {
	e := newEnv(t)
	arn := e.table(t, "tbl")
	out, err := e.s.DescribeStream(e.ctx, &gen.DescribeStreamInput{StreamArn: arn})
	if err != nil {
		t.Fatal(err)
	}
	d := out.StreamDescription
	if d.StreamStatus != "ENABLED" || d.TableName != "tbl" || d.StreamViewType != "NEW_AND_OLD_IMAGES" || encode(t, d.KeySchema) != `[{"AttributeName":"pk","KeyType":"HASH"}]` ||
		len(d.Shards) != 1 || d.Shards[0].ShardId != "shardId-00000001767323045000-00000001" || d.Shards[0].SequenceNumberRange.EndingSequenceNumber != "" ||
		d.Shards[0].SequenceNumberRange.StartingSequenceNumber != "000000000000000000001" {
		t.Fatalf("description = %s", encode(t, d))
	}
	e.put(t, "tbl", "a")
	e.put(t, "tbl", "b")
	if _, err := e.tables.UpdateTable(e.ctx, decode[ddb.UpdateTableInput](t, `{"TableName":"tbl","StreamSpecification":{"StreamEnabled":false}}`)); err != nil {
		t.Fatal(err)
	}
	out, _ = e.s.DescribeStream(e.ctx, &gen.DescribeStreamInput{StreamArn: arn})
	if out.StreamDescription.StreamStatus != "DISABLED" || out.StreamDescription.Shards[0].SequenceNumberRange.EndingSequenceNumber != "000000000000000000002" {
		t.Errorf("after turning off = %s", encode(t, out.StreamDescription))
	}
	after, err := e.s.DescribeStream(e.ctx, &gen.DescribeStreamInput{StreamArn: arn, ExclusiveStartShardId: d.Shards[0].ShardId, Limit: ptr(int32(100))})
	if err != nil || after.StreamDescription.Shards != nil {
		t.Errorf("after the only shard = %s, %v", encode(t, after), err)
	}
	_, err = e.s.DescribeStream(e.ctx, &gen.DescribeStreamInput{StreamArn: arn + "x"})
	wantError(t, err, "ResourceNotFoundException", "Stream: "+arn+"x not found")
	_, err = e.s.DescribeStream(e.ctx, &gen.DescribeStreamInput{StreamArn: arn, Limit: ptr(int32(0))})
	wantError(t, err, "ValidationException", "'0' at 'limit'")
}

func TestListStreams(t *testing.T) {
	e := newEnv(t)
	a := e.table(t, "aaa")
	b := e.table(t, "bbb")
	c := e.table(t, "ccc")
	out, err := e.s.ListStreams(e.ctx, &gen.ListStreamsInput{})
	if err != nil || len(out.Streams) != 3 || out.Streams[0].StreamArn != a || out.Streams[2].TableName != "ccc" || out.LastEvaluatedStreamArn != "" {
		t.Fatalf("all = %s, %v", encode(t, out), err)
	}
	page, err := e.s.ListStreams(e.ctx, &gen.ListStreamsInput{Limit: ptr(int32(2))})
	if err != nil || len(page.Streams) != 2 || page.LastEvaluatedStreamArn != b {
		t.Fatalf("first page = %s, %v", encode(t, page), err)
	}
	rest, err := e.s.ListStreams(e.ctx, &gen.ListStreamsInput{Limit: ptr(int32(2)), ExclusiveStartStreamArn: page.LastEvaluatedStreamArn})
	if err != nil || len(rest.Streams) != 1 || rest.Streams[0].StreamArn != c {
		t.Fatalf("second page = %s, %v", encode(t, rest), err)
	}
	one, err := e.s.ListStreams(e.ctx, &gen.ListStreamsInput{TableName: "bbb"})
	if err != nil || len(one.Streams) != 1 || one.Streams[0].StreamArn != b {
		t.Fatalf("one table = %s, %v", encode(t, one), err)
	}
	for _, limit := range []int32{0, 101} {
		_, err := e.s.ListStreams(e.ctx, &gen.ListStreamsInput{Limit: &limit})
		wantError(t, err, "ValidationException", "at 'limit'")
	}
	_, err = e.s.ListStreams(e.ctx, &gen.ListStreamsInput{ExclusiveStartStreamArn: "nope"})
	wantError(t, err, "ResourceNotFoundException", "not found")
}

func TestGetShardIteratorValidation(t *testing.T) {
	e := newEnv(t)
	arn := e.table(t, "tbl")
	shard := e.shard(t, arn)
	for _, tc := range []struct {
		in       gen.GetShardIteratorInput
		typ, msg string
	}{
		{gen.GetShardIteratorInput{StreamArn: "nope", ShardId: shard, ShardIteratorType: "LATEST"}, "ResourceNotFoundException", "Stream: nope not found"},
		{gen.GetShardIteratorInput{StreamArn: arn, ShardId: "shardId-x", ShardIteratorType: "LATEST"}, "ResourceNotFoundException", "Shard does not exist"},
		{gen.GetShardIteratorInput{StreamArn: arn, ShardId: shard, ShardIteratorType: "OLDEST"}, "ValidationException", "shardIteratorType"},
		{gen.GetShardIteratorInput{StreamArn: arn, ShardId: shard, ShardIteratorType: "AT_SEQUENCE_NUMBER", SequenceNumber: "x"}, "ValidationException", "Invalid SequenceNumber: x"},
		{gen.GetShardIteratorInput{StreamArn: arn, ShardId: shard, ShardIteratorType: "AFTER_SEQUENCE_NUMBER", SequenceNumber: "0"}, "ValidationException", "Invalid SequenceNumber: 0"},
	} {
		_, err := e.s.GetShardIterator(e.ctx, &tc.in)
		wantError(t, err, tc.typ, tc.msg)
	}
	// Records pruned after 24 hours can't be read.
	e.put(t, "tbl", "a")
	e.clock.Advance(25 * time.Hour)
	e.put(t, "tbl", "b")
	if _, err := e.tables.UpdateTimeToLive(e.ctx, decode[ddb.UpdateTimeToLiveInput](t, `{"TableName":"tbl","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"exp"}}`)); err != nil {
		t.Fatal(err)
	}
	prune(t, e)
	_, err := e.s.GetShardIterator(e.ctx, &gen.GetShardIteratorInput{StreamArn: arn, ShardId: shard, ShardIteratorType: "AT_SEQUENCE_NUMBER", SequenceNumber: "000000000000000000001"})
	wantError(t, err, "TrimmedDataAccessException", "oldest stream record")
	if got, err := e.s.GetRecords(e.ctx, &gen.GetRecordsInput{ShardIterator: e.iterator(t, arn, "TRIM_HORIZON", "")}); err != nil || keys(got) != "INSERT:b" {
		t.Errorf("after pruning = %s, %v", keys(got), err)
	}
}

// prune runs DynamoDB's housekeeping through a request that triggers nothing else; the
// scheduler runs it in production.
func prune(t *testing.T, e *env) {
	t.Helper()
	k := kernel.Kernel{Store: e.db, Clock: e.clock, Scheduler: scheduler.New(scheduler.DefaultOptions(e.clock))}
	tables := dynamodb.New()
	if err := tables.Start(context.Background(), k); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Minute)
	if _, err := k.Scheduler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestGetRecordsValidation(t *testing.T) {
	e := newEnv(t)
	arn := e.table(t, "tbl")
	it := e.iterator(t, arn, "LATEST", "")
	for _, tc := range []struct {
		in       gen.GetRecordsInput
		typ, msg string
	}{
		{gen.GetRecordsInput{ShardIterator: it, Limit: ptr(int32(1001))}, "ValidationException", "at 'limit'"},
		{gen.GetRecordsInput{ShardIterator: "%%%"}, "ValidationException", "Invalid ShardIterator"},
		{gen.GetRecordsInput{ShardIterator: base64.RawURLEncoding.EncodeToString([]byte("a|b"))}, "ValidationException", "Invalid ShardIterator"},
		{gen.GetRecordsInput{ShardIterator: base64.RawURLEncoding.EncodeToString([]byte("a|x|1"))}, "ValidationException", "Invalid ShardIterator"},
		{gen.GetRecordsInput{ShardIterator: base64.RawURLEncoding.EncodeToString([]byte("a|1|x"))}, "ValidationException", "Invalid ShardIterator"},
		{gen.GetRecordsInput{ShardIterator: base64.RawURLEncoding.EncodeToString([]byte("nope|0|99999999999999"))}, "ResourceNotFoundException", "not found"},
	} {
		_, err := e.s.GetRecords(e.ctx, &tc.in)
		wantError(t, err, tc.typ, tc.msg)
	}
	e.clock.Advance(iteratorLifetime)
	_, err := e.s.GetRecords(e.ctx, &gen.GetRecordsInput{ShardIterator: it})
	wantError(t, err, "ExpiredIteratorException", "Iterator expired")
}

func TestServiceBasics(t *testing.T) {
	e := newEnv(t)
	d := e.s.Descriptor()
	if d.Name != Name || d.Operations["GetRecords"] != kernel.LevelPartial || len(d.Operations) != 4 {
		t.Errorf("descriptor = %+v", d)
	}
	if err := e.s.Health(context.Background()); err != nil {
		t.Error(err)
	}
	if err := e.s.Stop(context.Background()); err != nil {
		t.Error(err)
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{}`)).WithContext(e.ctx)
	r.Header.Set("X-Amz-Target", "DynamoDBStreams_20120810.ListStreams")
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != `{}` {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestDatabaseFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	arn := e.table(t, "tbl")
	shard := e.shard(t, arn)
	it := e.iterator(t, arn, "LATEST", "")
	db, err := e.db.Open("dynamodb")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE stream_records`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DescribeStream(e.ctx, &gen.DescribeStreamInput{StreamArn: arn}); err == nil {
		t.Error("DescribeStream: no error")
	}
	if _, err := e.s.GetShardIterator(e.ctx, &gen.GetShardIteratorInput{StreamArn: arn, ShardId: shard, ShardIteratorType: "LATEST"}); err == nil {
		t.Error("GetShardIterator: no error")
	}
	if _, err := e.s.GetRecords(e.ctx, &gen.GetRecordsInput{ShardIterator: it}); err == nil {
		t.Error("GetRecords: no error")
	}
	if _, err := db.Exec(`CREATE TABLE stream_records (seq INTEGER PRIMARY KEY, stream_id, created_at, record);
		CREATE VIEW broken AS SELECT 1; CREATE TRIGGER t INSTEAD OF INSERT ON broken BEGIN SELECT 1; END`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE streams`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.ListStreams(e.ctx, &gen.ListStreamsInput{}); err == nil {
		t.Error("ListStreams: no error")
	}
	if _, err := e.s.GetRecords(e.ctx, &gen.GetRecordsInput{ShardIterator: it}); err == nil {
		t.Error("GetRecords after losing streams: no error")
	}
}

func ptr[T any](v T) *T { return &v }
