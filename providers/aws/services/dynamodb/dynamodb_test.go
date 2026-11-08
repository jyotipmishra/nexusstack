package dynamodb

import (
	"context"
	"encoding/json"
	"errors"
	"hash/crc32"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

type env struct {
	s     *Service
	ctx   context.Context
	clock *clock.Fake
	sched *scheduler.Scheduler
}

func principal(account, region string) kernel.Principal {
	return kernel.Principal{Scope: kernel.Scope{Provider: "aws", Path: []kernel.ScopeSegment{{Key: "account", Value: account}, {Key: "region", Value: region}}}}
}

func newEnv(t testing.TB) *env {
	t.Helper()
	m := store.New(t.TempDir(), store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	s := New()
	fake := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	sched := scheduler.New(scheduler.DefaultOptions(fake))
	if err := s.Start(context.Background(), kernel.Kernel{Store: m, Clock: fake, Scheduler: sched}); err != nil {
		t.Fatal(err)
	}
	return &env{s: s, ctx: kernel.WithPrincipal(context.Background(), principal("111", "us-east-1")), clock: fake, sched: sched}
}

// decode builds a request from DynamoDB JSON, so tests read like the API documentation.
func decode[T any](t testing.TB, s string) *T {
	t.Helper()
	v := new(T)
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatalf("decode %s: %v", s, err)
	}
	return v
}

func encode(t testing.TB, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// wantError checks an error's type, by the end of its shape ID, and part of its message.
func wantError(t testing.TB, err error, typ, message string) {
	t.Helper()
	var e *awserr.Error
	if !errors.As(err, &e) || !strings.HasSuffix(e.Type, typ) || !strings.Contains(e.Message, message) {
		t.Fatalf("err = %v, want %s containing %q", err, typ, message)
	}
}

const (
	validationError = "ValidationException"
	notImplemented  = "NotImplemented"
)

// createTable makes a table keyed by pk, and by sk if skType is set.
func (e *env) createTable(t testing.TB, name, pkType, skType string) {
	t.Helper()
	defs := `[{"AttributeName":"pk","AttributeType":"` + pkType + `"}`
	schema := `[{"AttributeName":"pk","KeyType":"HASH"}`
	if skType != "" {
		defs += `,{"AttributeName":"sk","AttributeType":"` + skType + `"}`
		schema += `,{"AttributeName":"sk","KeyType":"RANGE"}`
	}
	in := decode[gen.CreateTableInput](t, `{"TableName":"`+name+`","AttributeDefinitions":`+defs+`],"KeySchema":`+schema+`],"BillingMode":"PAY_PER_REQUEST"}`)
	if _, err := e.s.CreateTable(e.ctx, in); err != nil {
		t.Fatal(err)
	}
}

func TestCreateAndDescribeTable(t *testing.T) {
	e := newEnv(t)
	out, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{
		"TableName":"orders",
		"AttributeDefinitions":[{"AttributeName":"customer","AttributeType":"S"},{"AttributeName":"order","AttributeType":"N"}],
		"KeySchema":[{"AttributeName":"customer","KeyType":"HASH"},{"AttributeName":"order","KeyType":"RANGE"}],
		"ProvisionedThroughput":{"ReadCapacityUnits":5,"WriteCapacityUnits":3},
		"DeletionProtectionEnabled":true,
		"SSESpecification":{"Enabled":true},"TableClass":"STANDARD","StreamSpecification":{"StreamEnabled":false}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	d := out.TableDescription
	if d.TableStatus != "ACTIVE" || d.TableArn != "arn:aws:dynamodb:us-east-1:111:table/orders" || len(d.TableId) != 36 ||
		*d.ProvisionedThroughput.ReadCapacityUnits != 5 || *d.ProvisionedThroughput.WriteCapacityUnits != 3 ||
		d.BillingModeSummary != nil || !*d.DeletionProtectionEnabled || d.CreationDateTime.Unix() != 1767323045 || *d.ItemCount != 0 {
		t.Fatalf("description = %s", encode(t, d))
	}

	e.createTable(t, "simple", "S", "")
	e.put(t, "simple", `{"pk":{"S":"a"},"v":{"S":"12345"}}`)
	desc, err := e.s.DescribeTable(e.ctx, &gen.DescribeTableInput{TableName: "simple"})
	if err != nil {
		t.Fatal(err)
	}
	d = desc.Table
	if *d.ItemCount != 1 || *d.TableSizeBytes != 2+1+1+5 || d.BillingModeSummary.BillingMode != "PAY_PER_REQUEST" || len(d.KeySchema) != 1 {
		t.Fatalf("description = %s", encode(t, d))
	}
	_, err = e.s.DescribeTable(e.ctx, &gen.DescribeTableInput{TableName: "missing"})
	wantError(t, err, "ResourceNotFoundException", "Table: missing not found")
	_, err = e.s.DescribeTable(e.ctx, &gen.DescribeTableInput{TableName: "x"})
	wantError(t, err, validationError, "failed to satisfy constraint")
}

func TestTablesBelongToTheirAccountAndRegion(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "orders", "S", "")
	for _, p := range []kernel.Principal{principal("222", "us-east-1"), principal("111", "eu-west-1")} {
		ctx := kernel.WithPrincipal(context.Background(), p)
		_, err := e.s.DescribeTable(ctx, &gen.DescribeTableInput{TableName: "orders"})
		wantError(t, err, "ResourceNotFoundException", "not found")
	}
}

func TestCreateTableValidation(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "taken", "S", "")
	defs := `"AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}]`
	schema := `"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}]`
	ppr := `"BillingMode":"PAY_PER_REQUEST"`
	for _, tc := range []struct{ in, typ, want string }{
		{`{"TableName":"taken",` + defs + `,` + schema + `,` + ppr + `}`, "ResourceInUseException", "Table already exists: taken"},
		{`{"TableName":"a b c",` + defs + `,` + schema + `,` + ppr + `}`, validationError, "tableName"},
		{`{"TableName":"tt1","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"X"}],` + schema + `,` + ppr + `}`, validationError, "[B, N, S]"},
		{`{"TableName":"tt1","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"},{"AttributeName":"pk","AttributeType":"N"}],` + schema + `,` + ppr + `}`, validationError, "two attributes with the same name"},
		{`{"TableName":"tt1",` + defs + `,"KeySchema":[],` + ppr + `}`, validationError, "keySchema"},
		{`{"TableName":"tt1",` + defs + `,"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"},{"AttributeName":"a","KeyType":"RANGE"},{"AttributeName":"b","KeyType":"RANGE"}],` + ppr + `}`, validationError, "keySchema"},
		{`{"TableName":"tt1",` + defs + `,"KeySchema":[{"AttributeName":"pk","KeyType":"RANGE"}],` + ppr + `}`, validationError, "not a HASH key type"},
		{`{"TableName":"tt1",` + defs + `,"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"},{"AttributeName":"sk","KeyType":"HASH"}],` + ppr + `}`, validationError, "not a RANGE key type"},
		{`{"TableName":"tt1",` + defs + `,"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"},{"AttributeName":"pk","KeyType":"RANGE"}],` + ppr + `}`, validationError, "have the same name"},
		{`{"TableName":"tt1","AttributeDefinitions":[{"AttributeName":"other","AttributeType":"S"}],` + schema + `,` + ppr + `}`, validationError, "not defined in AttributeDefinitions"},
		{`{"TableName":"tt1","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"},{"AttributeName":"x","AttributeType":"S"}],` + schema + `,` + ppr + `}`, validationError, "does not exactly match"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `}`, validationError, "must both be specified"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,"ProvisionedThroughput":{"ReadCapacityUnits":1}}`, validationError, "must both be specified"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,"ProvisionedThroughput":{"WriteCapacityUnits":1}}`, validationError, "must both be specified"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,"ProvisionedThroughput":{"ReadCapacityUnits":0,"WriteCapacityUnits":1}}`, validationError, "at least 1"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":0}}`, validationError, "at least 1"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,` + ppr + `,"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1}}`, validationError, "Neither ReadCapacityUnits"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,"BillingMode":"FREE"}`, validationError, "billingMode"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,` + ppr + `,"StreamSpecification":{"StreamEnabled":true}}`, validationError, "StreamViewType must be set"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,` + ppr + `,"Tags":[{"Key":"aws:k","Value":"v"}]}`, validationError, "reserved prefix aws:"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,` + ppr + `,"VectorIndexes":[{}]}`, notImplemented, "Vector indexes"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,` + ppr + `,"ResourcePolicy":"{}"}`, validationError, "Invalid policy document"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,` + ppr + `,"GlobalTableSourceArn":"arn"}`, notImplemented, "Creating replicas with CreateTable"},
		{`{"TableName":"tt1",` + defs + `,` + schema + `,` + ppr + `,"GlobalTableSettingsReplicationMode":"x"}`, notImplemented, "Creating replicas with CreateTable"},
	} {
		_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
}

func TestListTables(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"ccc", "aaa", "bbb"} {
		e.createTable(t, name, "S", "")
	}
	all, err := e.s.ListTables(e.ctx, &gen.ListTablesInput{})
	if err != nil || encode(t, all) != `{"TableNames":["aaa","bbb","ccc"]}` {
		t.Fatalf("ListTables = %s, %v", encode(t, all), err)
	}
	first, err := e.s.ListTables(e.ctx, &gen.ListTablesInput{Limit: ptr(int32(2))})
	if err != nil || encode(t, first) != `{"LastEvaluatedTableName":"bbb","TableNames":["aaa","bbb"]}` {
		t.Fatalf("first page = %s, %v", encode(t, first), err)
	}
	rest, err := e.s.ListTables(e.ctx, &gen.ListTablesInput{Limit: ptr(int32(2)), ExclusiveStartTableName: "bbb"})
	if err != nil || encode(t, rest) != `{"TableNames":["ccc"]}` {
		t.Fatalf("second page = %s, %v", encode(t, rest), err)
	}
	none, err := newEnv(t).s.ListTables(e.ctx, &gen.ListTablesInput{})
	if err != nil || encode(t, none) != `{}` { // The SDK reads a missing list as empty.
		t.Fatalf("no tables = %s, %v", encode(t, none), err)
	}
	for _, limit := range []int32{0, 101} {
		_, err := e.s.ListTables(e.ctx, &gen.ListTablesInput{Limit: &limit})
		wantError(t, err, validationError, "'"+strconv.Itoa(int(limit))+"' at 'limit'")
	}
	if _, err := e.s.ListTables(e.ctx, &gen.ListTablesInput{Limit: ptr(int32(100))}); err != nil {
		t.Errorf("limit 100: %v", err)
	}
	one, err := e.s.ListTables(e.ctx, &gen.ListTablesInput{Limit: ptr(int32(1))})
	if err != nil || encode(t, one) != `{"LastEvaluatedTableName":"aaa","TableNames":["aaa"]}` {
		t.Errorf("limit 1 = %s, %v", encode(t, one), err)
	}
	// A page that's exactly full has nothing after it.
	full, err := e.s.ListTables(e.ctx, &gen.ListTablesInput{Limit: ptr(int32(3))})
	if err != nil || encode(t, full) != `{"TableNames":["aaa","bbb","ccc"]}` {
		t.Errorf("full page = %s, %v", encode(t, full), err)
	}
}

func TestDeleteTable(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "orders", "S", "")
	e.put(t, "orders", `{"pk":{"S":"a"}}`)
	out, err := e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "orders"})
	if err != nil || out.TableDescription.TableStatus != "DELETING" || *out.TableDescription.ItemCount != 1 {
		t.Fatalf("DeleteTable = %s, %v", encode(t, out), err)
	}
	var items int
	if err := e.s.db.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&items); err != nil || items != 0 {
		t.Fatalf("%d items remain, %v", items, err)
	}
	_, err = e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "orders"})
	wantError(t, err, "ResourceNotFoundException", "not found")

	_, err = e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{"TableName":"kept","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],
		"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST","DeletionProtectionEnabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "kept"})
	wantError(t, err, validationError, "protected against deletion")
}

func TestResponsesCarryTheirChecksum(t *testing.T) {
	e := newEnv(t)
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{}`)).WithContext(e.ctx)
	r.Header.Set("X-Amz-Target", "DynamoDB_20120810.ListTables")
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	want := strconv.FormatUint(uint64(crc32.ChecksumIEEE(w.Body.Bytes())), 10)
	if w.Code != 200 || w.Header().Get("X-Amz-Crc32") != want || w.Body.String() != `{}` {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	// Errors carry one too, with their status.
	r = httptest.NewRequest("POST", "/", strings.NewReader(`{"TableName":"missing"}`)).WithContext(e.ctx)
	r.Header.Set("X-Amz-Target", "DynamoDB_20120810.DescribeTable")
	w = httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	if w.Code != 400 || w.Header().Get("X-Amz-Crc32") == "" || !strings.Contains(w.Body.String(), "ResourceNotFoundException") {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
}

func TestDescriptorDeclaresTheImplementedOperations(t *testing.T) {
	d := New().Descriptor()
	if d.Name != "dynamodb" || d.Operations["PutItem"] != kernel.LevelPartial || d.Operations["ExportTableToPointInTime"] != kernel.LevelNone {
		t.Fatalf("descriptor = %+v", d)
	}
}

func TestMigrationsAreAppendOnly(t *testing.T) {
	lock, err := os.ReadFile("testdata/migrations.sum")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CheckMigrationLock(string(lock), migrations); err != nil {
		t.Fatal(err)
	}
}

func TestHealthAndStop(t *testing.T) {
	e := newEnv(t)
	if err := e.s.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestStartFailures(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New().Start(context.Background(), kernel.Kernel{Store: store.New(filepath.Join(file, "x"), store.Normal)}); err == nil {
		t.Fatal("expected an error for an unusable data directory")
	}
	m := store.New(t.TempDir(), store.Normal)
	defer m.Close()
	db, err := m.Open("dynamodb")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if err := New().Start(context.Background(), kernel.Kernel{Store: m}); err == nil {
		t.Fatal("expected an error for newer data")
	}
}

func TestCapacityUnitsRoundUp(t *testing.T) {
	for _, tc := range []struct {
		size              int
		write, consistent bool
		want              float64
	}{
		{0, true, true, 1}, {1024, true, true, 1}, {1025, true, true, 2}, {2048, true, true, 2},
		{0, false, true, 1}, {4096, false, true, 1}, {4097, false, true, 2}, {8192, false, true, 2},
		{4096, false, false, 0.5}, {4097, false, false, 1},
	} {
		if got := units(tc.size, tc.write, tc.consistent); got != tc.want {
			t.Errorf("units(%d, write %v, consistent %v) = %v, want %v", tc.size, tc.write, tc.consistent, got, tc.want)
		}
	}
}

func TestUUIDsAreVersion4(t *testing.T) {
	a, b := uuid(), uuid()
	if a == b || len(a) != 36 || a[14] != '4' || !strings.ContainsRune("89ab", rune(a[19])) {
		t.Fatalf("uuid() = %s, %s", a, b)
	}
}

// sabotage runs SQL that makes later database calls fail.
func (e *env) sabotage(t *testing.T, sql string) {
	t.Helper()
	if _, err := e.s.db.Exec(sql); err != nil {
		t.Fatal(err)
	}
}

func TestTableDatabaseFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "orders", "S", "")
	e.sabotage(t, `CREATE TRIGGER no_insert BEFORE INSERT ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_delete BEFORE DELETE ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END;`)
	_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, `{"TableName":"new","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],
		"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST"}`))
	wantInternal(t, err)
	_, err = e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "orders"})
	wantInternal(t, err)

	e.sabotage(t, `DROP TABLE items`)
	_, err = e.s.DescribeTable(e.ctx, &gen.DescribeTableInput{TableName: "orders"})
	wantInternal(t, err)
	_, err = e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "orders"})
	wantInternal(t, err)

	e.sabotage(t, `DROP TRIGGER no_delete; DROP TABLE tables`)
	_, err = e.s.ListTables(e.ctx, &gen.ListTablesInput{})
	wantInternal(t, err)
}

// wantInternal checks for an error that isn't one of the API's own, which the protocol
// reports as an internal failure without details.
func wantInternal(t testing.TB, err error) {
	t.Helper()
	var e *awserr.Error
	if err == nil || errors.As(err, &e) {
		t.Fatalf("err = %v, want an internal error", err)
	}
}

func ptr[T any](v T) *T { return &v }
