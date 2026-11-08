package dynamodb

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

func (e *env) backup(t testing.TB, table, name string) *gen.BackupDetails {
	t.Helper()
	out, err := e.s.CreateBackup(e.ctx, &gen.CreateBackupInput{TableName: table, BackupName: name})
	if err != nil {
		t.Fatal(err)
	}
	return out.BackupDetails
}

func TestBackups(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	if err := func() error {
		_, err := e.s.UpdateTimeToLive(e.ctx, decode[gen.UpdateTimeToLiveInput](t, `{"TableName":"orders","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"exp"}}`))
		return err
	}(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"orders","StreamSpecification":{"StreamEnabled":true,"StreamViewType":"KEYS_ONLY"}}`)); err != nil {
		t.Fatal(err)
	}
	b := e.backup(t, "orders", "nightly")
	if b.BackupStatus != "AVAILABLE" || b.BackupType != "USER" || !strings.HasPrefix(b.BackupArn, "arn:aws:dynamodb:us-east-1:111:table/orders/backup/01767323045000-") || *b.BackupSizeBytes == 0 {
		t.Fatalf("backup = %s", encode(t, b))
	}
	d, err := e.s.DescribeBackup(e.ctx, &gen.DescribeBackupInput{BackupArn: b.BackupArn})
	if err != nil {
		t.Fatal(err)
	}
	src, feat := d.BackupDescription.SourceTableDetails, d.BackupDescription.SourceTableFeatureDetails
	if src.TableName != "orders" || *src.ItemCount != 6 || len(src.KeySchema) != 2 || len(feat.GlobalSecondaryIndexes) != 1 || len(feat.LocalSecondaryIndexes) != 1 ||
		feat.TimeToLiveDescription.AttributeName != "exp" || feat.StreamDescription.StreamViewType != "KEYS_ONLY" {
		t.Fatalf("description = %s", encode(t, d))
	}
	// Changing the table afterwards doesn't change the backup.
	e.put(t, "orders", `{"customer":{"S":"c9"},"order":{"N":"9"}}`)
	if d2, _ := e.s.DescribeBackup(e.ctx, &gen.DescribeBackupInput{BackupArn: b.BackupArn}); *d2.BackupDescription.SourceTableDetails.ItemCount != 6 {
		t.Error("the backup changed")
	}
	del, err := e.s.DeleteBackup(e.ctx, &gen.DeleteBackupInput{BackupArn: b.BackupArn})
	if err != nil || del.BackupDescription.BackupDetails.BackupStatus != "DELETED" {
		t.Fatalf("DeleteBackup = %s, %v", encode(t, del), err)
	}
	for _, call := range []func() error{
		func() error {
			_, err := e.s.DescribeBackup(e.ctx, &gen.DescribeBackupInput{BackupArn: b.BackupArn})
			return err
		},
		func() error {
			_, err := e.s.DeleteBackup(e.ctx, &gen.DeleteBackupInput{BackupArn: b.BackupArn})
			return err
		},
		func() error {
			_, err := e.s.RestoreTableFromBackup(e.ctx, &gen.RestoreTableFromBackupInput{BackupArn: b.BackupArn, TargetTableName: "new"})
			return err
		},
	} {
		wantError(t, call(), "BackupNotFoundException", "Backup not found")
	}
	_, err = e.s.CreateBackup(e.ctx, &gen.CreateBackupInput{TableName: "missing", BackupName: "bkp"})
	wantError(t, err, "TableNotFoundException", "Table not found: missing")
	_, err = e.s.CreateBackup(e.ctx, &gen.CreateBackupInput{TableName: "orders", BackupName: "x"})
	wantError(t, err, validationError, "backupName")
}

func TestListBackups(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "one", "S", "")
	e.createTable(t, "two", "S", "")
	first := e.backup(t, "one", "b-1")
	e.clock.Advance(time.Hour)
	second := e.backup(t, "two", "b-2")
	e.clock.Advance(time.Hour)
	third := e.backup(t, "one", "b-3")
	list := func(in string) *gen.ListBackupsOutput {
		t.Helper()
		out, err := e.s.ListBackups(e.ctx, decode[gen.ListBackupsInput](t, in))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		return out
	}
	names := func(out *gen.ListBackupsOutput) string {
		var n []string
		for _, b := range out.BackupSummaries {
			n = append(n, b.BackupName)
		}
		return strings.Join(n, ",")
	}
	if got := names(list(`{}`)); got != "b-1,b-2,b-3" {
		t.Errorf("all = %s", got)
	}
	if got := names(list(`{"TableName":"one","BackupType":"ALL"}`)); got != "b-1,b-3" {
		t.Errorf("one table = %s", got)
	}
	lower, upper := second.BackupCreationDateTime.Unix(), third.BackupCreationDateTime.Unix()
	if got := names(list(fmt.Sprintf(`{"TimeRangeLowerBound":%d,"TimeRangeUpperBound":%d,"BackupType":"USER"}`, lower, upper))); got != "b-2" {
		t.Errorf("time range = %s", got)
	}
	if got := list(`{"BackupType":"SYSTEM"}`); len(got.BackupSummaries) != 0 {
		t.Errorf("system backups = %s", encode(t, got))
	}
	page := list(`{"Limit":2}`)
	if names(page) != "b-1,b-2" || page.LastEvaluatedBackupArn != second.BackupArn {
		t.Fatalf("first page = %s", encode(t, page))
	}
	rest := list(`{"Limit":2,"ExclusiveStartBackupArn":"` + page.LastEvaluatedBackupArn + `"}`)
	if names(rest) != "b-3" || rest.LastEvaluatedBackupArn != "" || rest.BackupSummaries[0].TableArn != "arn:aws:dynamodb:us-east-1:111:table/one" {
		t.Errorf("second page = %s", encode(t, rest))
	}
	_ = first
	for _, tc := range []struct{ in, typ, want string }{
		{`{"BackupType":"OTHER"}`, validationError, "backupType"},
		{`{"Limit":0}`, validationError, "'0' at 'limit'"},
		{`{"Limit":101}`, validationError, "'101' at 'limit'"},
		{`{"ExclusiveStartBackupArn":"nope"}`, "BackupNotFoundException", "Backup not found"},
	} {
		_, err := e.s.ListBackups(e.ctx, decode[gen.ListBackupsInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
}

func TestRestoreTableFromBackup(t *testing.T) {
	e := newEnv(t)
	e.orders(t)
	b := e.backup(t, "orders", "bkp")
	out, err := e.s.RestoreTableFromBackup(e.ctx, &gen.RestoreTableFromBackupInput{BackupArn: b.BackupArn, TargetTableName: "copy"})
	if err != nil {
		t.Fatal(err)
	}
	d := out.TableDescription
	if d.TableName != "copy" || *d.ItemCount != 6 || d.RestoreSummary.SourceBackupArn != b.BackupArn || *d.RestoreSummary.RestoreInProgress ||
		len(d.GlobalSecondaryIndexes) != 1 || d.TableId == "" {
		t.Fatalf("restored = %s", encode(t, d))
	}
	// The indexes are rebuilt, so queries on them work.
	q, err := e.s.Query(e.ctx, decode[gen.QueryInput](t, `{"TableName":"copy","IndexName":"byStatus","KeyConditionExpression":"#s = :o","ExpressionAttributeNames":{"#s":"status"},"ExpressionAttributeValues":{":o":{"S":"open"}}}`))
	if err != nil || *q.Count != 4 {
		t.Fatalf("query on the restored index = %s, %v", encode(t, q), err)
	}
	// Overrides replace the billing and the indexes.
	over, err := e.s.RestoreTableFromBackup(e.ctx, decode[gen.RestoreTableFromBackupInput](t, `{"BackupArn":"`+b.BackupArn+`","TargetTableName":"provisioned",
		"BillingModeOverride":"PROVISIONED","ProvisionedThroughputOverride":{"ReadCapacityUnits":3,"WriteCapacityUnits":4},
		"GlobalSecondaryIndexOverride":[],"LocalSecondaryIndexOverride":[]}`))
	if err != nil || over.TableDescription.BillingModeSummary != nil || *over.TableDescription.ProvisionedThroughput.ReadCapacityUnits != 3 ||
		over.TableDescription.GlobalSecondaryIndexes != nil || over.TableDescription.LocalSecondaryIndexes != nil {
		t.Fatalf("with overrides = %s, %v", encode(t, over), err)
	}
	// Only the throughput is enough when the backup was already provisioned.
	b2 := e.backup(t, "provisioned", "prov")
	more, err := e.s.RestoreTableFromBackup(e.ctx, decode[gen.RestoreTableFromBackupInput](t, `{"BackupArn":"`+b2.BackupArn+`","TargetTableName":"more",
		"ProvisionedThroughputOverride":{"ReadCapacityUnits":9,"WriteCapacityUnits":9},
		"GlobalSecondaryIndexOverride":[{"IndexName":"byOrder","KeySchema":[{"AttributeName":"order","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"},"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1}}]}`))
	if err != nil || *more.TableDescription.ProvisionedThroughput.WriteCapacityUnits != 9 || len(more.TableDescription.GlobalSecondaryIndexes) != 1 {
		t.Fatalf("throughput override = %s, %v", encode(t, more), err)
	}
	for _, tc := range []struct{ in, typ, want string }{
		{`{"BackupArn":"` + b.BackupArn + `","TargetTableName":"copy"}`, "TableAlreadyExistsException", "Table already exists: copy"},
		{`{"BackupArn":"` + b.BackupArn + `","TargetTableName":"x"}`, validationError, "tableName"},
		{`{"BackupArn":"` + b.BackupArn + `","TargetTableName":"bad","BillingModeOverride":"FREE"}`, validationError, "billingMode"},
		{`{"BackupArn":"` + b.BackupArn + `","TargetTableName":"bad","GlobalSecondaryIndexOverride":[{"IndexName":"g","KeySchema":[{"AttributeName":"status","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}]}`, validationError, "indexName"},
	} {
		_, err := e.s.RestoreTableFromBackup(e.ctx, decode[gen.RestoreTableFromBackupInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
}

func (e *env) pitr(t testing.TB, in string) *gen.ContinuousBackupsDescription {
	t.Helper()
	out, err := e.s.UpdateContinuousBackups(e.ctx, decode[gen.UpdateContinuousBackupsInput](t, `{"TableName":"tbl",`+in+`}`))
	if err != nil {
		t.Fatalf("%s: %v", in, err)
	}
	return out.ContinuousBackupsDescription
}

func TestContinuousBackups(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	out, err := e.s.DescribeContinuousBackups(e.ctx, &gen.DescribeContinuousBackupsInput{TableName: "tbl"})
	if err != nil || encode(t, out) != `{"ContinuousBackupsDescription":{"ContinuousBackupsStatus":"ENABLED","PointInTimeRecoveryDescription":{"PointInTimeRecoveryStatus":"DISABLED"}}}` {
		t.Fatalf("before = %s, %v", encode(t, out), err)
	}
	d := e.pitr(t, `"PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true}`).PointInTimeRecoveryDescription
	if d.PointInTimeRecoveryStatus != "ENABLED" || *d.RecoveryPeriodInDays != 35 || !d.EarliestRestorableDateTime.Equal(e.clock.Now()) {
		t.Fatalf("enabled = %s", encode(t, d))
	}
	// Changing the period keeps the history; after it, the window is bounded by the period.
	e.clock.Advance(10 * day)
	d = e.pitr(t, `"PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true,"RecoveryPeriodInDays":7}`).PointInTimeRecoveryDescription
	if *d.RecoveryPeriodInDays != 7 || !d.EarliestRestorableDateTime.Equal(e.clock.Now().Add(-7*day)) || !d.LatestRestorableDateTime.Equal(e.clock.Now()) {
		t.Fatalf("after changing the period = %s", encode(t, d))
	}
	if d := e.pitr(t, `"PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":false}`); d.PointInTimeRecoveryDescription.PointInTimeRecoveryStatus != "DISABLED" {
		t.Fatalf("disabled = %s", encode(t, d))
	}
	// Turning it off when it's off changes nothing.
	e.pitr(t, `"PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":false}`)
	for _, tc := range []struct{ in, typ, want string }{
		{`{"TableName":"tbl"}`, validationError, "pointInTimeRecoveryEnabled"},
		{`{"TableName":"tbl","PointInTimeRecoverySpecification":{}}`, validationError, "pointInTimeRecoveryEnabled"},
		{`{"TableName":"tbl","PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true,"RecoveryPeriodInDays":0}}`, validationError, "recoveryPeriodInDays"},
		{`{"TableName":"tbl","PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true,"RecoveryPeriodInDays":36}}`, validationError, "recoveryPeriodInDays"},
		{`{"TableName":"missing","PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true}}`, "TableNotFoundException", "Table not found: missing"},
	} {
		_, err := e.s.UpdateContinuousBackups(e.ctx, decode[gen.UpdateContinuousBackupsInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
	_, err = e.s.DescribeContinuousBackups(e.ctx, &gen.DescribeContinuousBackupsInput{TableName: "missing"})
	wantError(t, err, "TableNotFoundException", "Table not found")
}

func (e *env) restoreAt(t testing.TB, target string, at time.Time) string {
	t.Helper()
	out, err := e.s.RestoreTableToPointInTime(e.ctx, decode[gen.RestoreTableToPointInTimeInput](t, fmt.Sprintf(`{"SourceTableName":"tbl","TargetTableName":%q,"RestoreDateTime":%d.%03d}`, target, at.Unix(), at.Nanosecond()/1e6)))
	if err != nil {
		t.Fatalf("restore at %v: %v", at, err)
	}
	if *out.TableDescription.ItemCount == 0 {
		return ""
	}
	scan, err := e.s.Scan(e.ctx, decode[gen.ScanInput](t, `{"TableName":"`+target+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range scan.Items {
		got = append(got, *item["pk"].S+"="+*item["v"].S)
	}
	return strings.Join(got, ",")
}

func TestRestoreTableToPointInTime(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	e.put(t, "tbl", `{"pk":{"S":"a"},"v":{"S":"1"}}`)
	e.put(t, "tbl", `{"pk":{"S":"gone"},"v":{"S":"1"}}`)
	e.pitr(t, `"PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true}`)
	start := e.clock.Now()
	e.clock.Advance(time.Minute)
	e.put(t, "tbl", `{"pk":{"S":"a"},"v":{"S":"2"}}`)
	e.put(t, "tbl", `{"pk":{"S":"b"},"v":{"S":"1"}}`)
	middle := e.clock.Now()
	e.clock.Advance(time.Minute)
	if _, err := e.s.DeleteItem(e.ctx, decode[gen.DeleteItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"gone"}}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.UpdateItem(e.ctx, decode[gen.UpdateItemInput](t, `{"TableName":"tbl","Key":{"pk":{"S":"b"}},"UpdateExpression":"SET v = :v","ExpressionAttributeValues":{":v":{"S":"3"}}}`)); err != nil {
		t.Fatal(err)
	}
	for at, want := range map[time.Time]string{
		start:         "a=1,gone=1",
		middle:        "a=2,b=1,gone=1",
		e.clock.Now(): "a=2,b=3",
	} {
		if got := e.restoreAt(t, fmt.Sprintf("at-%d", at.Unix()), at); got != want {
			t.Errorf("at %v = %s, want %s", at, got, want)
		}
	}
	latest, err := e.s.RestoreTableToPointInTime(e.ctx, decode[gen.RestoreTableToPointInTimeInput](t,
		`{"SourceTableArn":"arn:aws:dynamodb:us-east-1:111:table/tbl","TargetTableName":"latest","UseLatestRestorableTime":true}`))
	if err != nil || *latest.TableDescription.ItemCount != 2 || latest.TableDescription.RestoreSummary.SourceTableArn != "arn:aws:dynamodb:us-east-1:111:table/tbl" {
		t.Fatalf("latest = %s, %v", encode(t, latest), err)
	}
	e.createTable(t, "off", "S", "")
	for _, tc := range []struct{ in, typ, want string }{
		{`{"SourceTableName":"missing","TargetTableName":"x1"}`, "TableNotFoundException", "Table not found: missing"},
		{`{"SourceTableArn":"arn:aws:dynamodb:eu-west-1:111:table/tbl","TargetTableName":"x1"}`, "TableNotFoundException", "Table not found"},
		{`{"SourceTableArn":"short","TargetTableName":"x1"}`, "TableNotFoundException", "Table not found"},
		{`{"SourceTableName":"off","TargetTableName":"x1","UseLatestRestorableTime":true}`, "PointInTimeRecoveryUnavailableException", "not enabled for table 'off'"},
		{`{"SourceTableName":"tbl","TargetTableName":"x1"}`, validationError, "RestoreDateTime must be set"},
		{fmt.Sprintf(`{"SourceTableName":"tbl","TargetTableName":"x1","RestoreDateTime":%d}`, start.Add(-time.Second).Unix()), "InvalidRestoreTimeException", "isn't between"},
		{fmt.Sprintf(`{"SourceTableName":"tbl","TargetTableName":"x1","RestoreDateTime":%d}`, e.clock.Now().Add(time.Second).Unix()), "InvalidRestoreTimeException", "isn't between"},
		{`{"SourceTableName":"tbl","TargetTableName":"latest","UseLatestRestorableTime":true}`, "TableAlreadyExistsException", "already exists"},
	} {
		_, err := e.s.RestoreTableToPointInTime(e.ctx, decode[gen.RestoreTableToPointInTimeInput](t, tc.in))
		wantError(t, err, tc.typ, tc.want)
	}
}

func TestHistoryIsPrunedAndFollowsTheTable(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	e.put(t, "tbl", `{"pk":{"S":"a"},"v":{"S":"1"}}`)
	e.pitr(t, `"PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true,"RecoveryPeriodInDays":1}`)
	if err := e.ttl(t, true, "exp"); err != nil {
		t.Fatal(err)
	}
	e.put(t, "tbl", `{"pk":{"S":"a"},"v":{"S":"2"}}`)
	e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"x"},"v":{"S":"1"},"exp":{"N":"%d"}}`, e.clock.Now().Unix()+60))
	history := func() int {
		var n int
		if err := e.s.db.QueryRow(`SELECT COUNT(*) FROM item_history`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// The baseline, two writes, and later the TTL deletion.
	e.clock.Advance(2 * day)
	if err := e.s.expireItems(context.Background(), schedulerTimer()); err != nil {
		t.Fatal(err)
	}
	// Past the period, only each item's last version before it is kept: a=2 and x=1, plus x's
	// deletion, which happened when expiry ran, inside the period.
	if n := history(); n != 3 {
		t.Errorf("%d versions after pruning, want 3", n)
	}
	if got := e.restoreAt(t, "after-prune", e.clock.Now().Add(-day)); got != "a=2,x=1" {
		t.Errorf("restore at the start of the window = %s", got)
	}
	if _, err := e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "tbl"}); err != nil {
		t.Fatal(err)
	}
	if n := history(); n != 0 {
		t.Errorf("%d versions remain after deleting the table", n)
	}
}

func TestBackupDatabaseFailuresAreReported(t *testing.T) {
	type call func(e *env) error
	backupCall := func(e *env) error {
		_, err := e.s.CreateBackup(e.ctx, &gen.CreateBackupInput{TableName: "tbl", BackupName: "bkp"})
		return err
	}
	for name, tc := range map[string]struct {
		sabotage string
		run      call
	}{
		"backup row":   {`CREATE TRIGGER broken BEFORE INSERT ON backups BEGIN SELECT RAISE(ABORT, 'broken'); END`, backupCall},
		"backup items": {`CREATE TRIGGER broken BEFORE INSERT ON backup_items BEGIN SELECT RAISE(ABORT, 'broken'); END`, backupCall},
		"table lookup": {`DROP TABLE tables`, backupCall},
		"history insert": {`CREATE TRIGGER broken BEFORE INSERT ON item_history BEGIN SELECT RAISE(ABORT, 'broken'); END`, func(e *env) error {
			_, err := e.s.UpdateContinuousBackups(e.ctx, decode[gen.UpdateContinuousBackupsInput](t, `{"TableName":"tbl","PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true}}`))
			return err
		}},
		"pitr update": {`CREATE TRIGGER broken BEFORE UPDATE ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END`, func(e *env) error {
			_, err := e.s.UpdateContinuousBackups(e.ctx, decode[gen.UpdateContinuousBackupsInput](t, `{"TableName":"tbl","PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true}}`))
			return err
		}},
		"list": {`DROP TABLE backups`, func(e *env) error { _, err := e.s.ListBackups(e.ctx, &gen.ListBackupsInput{}); return err }},
	} {
		e := newEnv(t)
		e.createTable(t, "tbl", "S", "")
		e.put(t, "tbl", `{"pk":{"S":"a"}}`)
		e.sabotage(t, tc.sabotage)
		if err := tc.run(e); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// Restoring fails when the items can't be read or written, and history writes can fail.
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	e.put(t, "tbl", `{"pk":{"S":"a"}}`)
	b := e.backup(t, "tbl", "bkp")
	e.pitr(t, `"PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true}`)
	e.put(t, "tbl", `{"pk":{"S":"a"},"v":{"S":"2"}}`) // A second version, for pruning to remove later.
	e.sabotage(t, `CREATE TRIGGER broken BEFORE INSERT ON items BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	if _, err := e.s.RestoreTableFromBackup(e.ctx, &gen.RestoreTableFromBackupInput{BackupArn: b.BackupArn, TargetTableName: "copy"}); err == nil {
		t.Error("restore with a broken items table: no error")
	}
	e.sabotage(t, `DROP TRIGGER broken; CREATE TRIGGER broken BEFORE INSERT ON item_history BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	if _, err := e.s.PutItem(e.ctx, decode[gen.PutItemInput](t, `{"TableName":"tbl","Item":{"pk":{"S":"b"}}}`)); err == nil {
		t.Error("write with a broken history: no error")
	}
	e.sabotage(t, `DROP TRIGGER broken; CREATE TRIGGER broken BEFORE DELETE ON item_history BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	if _, err := e.s.DeleteTable(e.ctx, &gen.DeleteTableInput{TableName: "tbl"}); err == nil {
		t.Error("table delete with a broken history: no error")
	}
	e.clock.Advance(40 * day)
	if err := e.s.expireItems(context.Background(), schedulerTimer()); err == nil {
		t.Error("pruning with a broken history: no error")
	}
	e.sabotage(t, `DROP TRIGGER broken; DROP TABLE item_history`)
	_, err := e.s.RestoreTableToPointInTime(e.ctx, decode[gen.RestoreTableToPointInTimeInput](t, `{"SourceTableName":"tbl","TargetTableName":"x1","UseLatestRestorableTime":true}`))
	if err == nil {
		t.Error("point-in-time restore with no history: no error")
	}
	e.sabotage(t, `CREATE TRIGGER no_tables BEFORE INSERT ON tables BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	if _, err := e.s.RestoreTableFromBackup(e.ctx, &gen.RestoreTableFromBackupInput{BackupArn: b.BackupArn, TargetTableName: "copy3"}); err == nil {
		t.Error("restore that can't create the table: no error")
	}
	e.sabotage(t, `DROP TRIGGER no_tables; DROP TABLE backup_items`)
	if _, err := e.s.RestoreTableFromBackup(e.ctx, &gen.RestoreTableFromBackupInput{BackupArn: b.BackupArn, TargetTableName: "copy2"}); err == nil {
		t.Error("restore with no backup items: no error")
	}
}

func TestExpiryRecordsHistoryFailure(t *testing.T) {
	e := newEnv(t)
	e.createTable(t, "tbl", "S", "")
	e.pitr(t, `"PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true}`)
	if err := e.ttl(t, true, "exp"); err != nil {
		t.Fatal(err)
	}
	e.put(t, "tbl", fmt.Sprintf(`{"pk":{"S":"a"},"exp":{"N":"%d"}}`, e.clock.Now().Unix()-1))
	e.sabotage(t, `CREATE TRIGGER broken BEFORE INSERT ON item_history BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	if err := e.s.expireItems(context.Background(), schedulerTimer()); err == nil {
		t.Error("no error")
	}
}
