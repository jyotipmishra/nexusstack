package dynamodb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

// Backups are snapshots of a table's settings and items. Point-in-time recovery keeps every
// version of every item for the recovery period, so a table can be restored as it was at any
// moment in that period.

const (
	defaultRecoveryDays = 35
	maxListBackups      = 100
	day                 = 24 * time.Hour
)

// recordHistory keeps an item's new version, or its deletion, while point-in-time recovery
// is on.
func recordHistory(ctx context.Context, x execer, t table, k itemKey, item attr.Item, now time.Time) error {
	if t.pitrDays == 0 {
		return nil
	}
	var raw any
	if item != nil {
		raw = mustEncode(item)
	}
	_, err := x.ExecContext(ctx, `INSERT INTO item_history (table_id, hk, rk, at, item) VALUES (?, ?, ?, ?, ?)`, t.rowID, k.hk, k.rk, now.UnixMilli(), raw)
	return err
}

// pruneHistory drops versions older than each table's recovery period, keeping for each item
// the last version before the period starts, which the earliest restore needs.
func (s *Service) pruneHistory(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM item_history AS h WHERE h.at < (
			SELECT ? - t.pitr_days * 86400000 FROM tables t WHERE t.id = h.table_id
		) AND h.seq < (
			SELECT MAX(n.seq) FROM item_history n WHERE n.table_id = h.table_id AND n.hk = h.hk AND n.rk = h.rk
			AND n.at <= (SELECT ? - t.pitr_days * 86400000 FROM tables t WHERE t.id = h.table_id)
		)`, now.UnixMilli(), now.UnixMilli())
	return err
}

// tableSettings is what a backup keeps of its table, so a restore can recreate it.
type tableSettings struct {
	Name       string        `json:"name"`
	ID         string        `json:"id"`
	ARN        string        `json:"arn"`
	Created    int64         `json:"created"`
	HashName   string        `json:"hashName"`
	HashType   string        `json:"hashType"`
	RangeName  string        `json:"rangeName,omitempty"`
	RangeType  string        `json:"rangeType,omitempty"`
	Billing    string        `json:"billing"`
	ReadUnits  int64         `json:"readUnits"`
	WriteUnits int64         `json:"writeUnits"`
	Indexes    []index       `json:"indexes,omitempty"`
	TTL        string        `json:"ttl,omitempty"`
	StreamView string        `json:"streamView,omitempty"`
	Vectors    []vectorIndex `json:"vectors,omitempty"`
}

func settingsOf(t table) tableSettings {
	return tableSettings{
		Name: t.name, ID: t.id, ARN: t.arn(), Created: t.created, HashName: t.hash.name, HashType: t.hash.kind,
		RangeName: t.rng.name, RangeType: t.rng.kind, Billing: t.billing, ReadUnits: t.readUnits, WriteUnits: t.writeUnits,
		Indexes: t.indexes, TTL: t.ttl, StreamView: t.streamView, Vectors: t.vectors,
	}
}

func checkBackupName(name string) error {
	if !validTableName.MatchString(name) {
		return validation("1 validation error detected: Value '%s' at 'backupName' failed to satisfy constraint: Member must satisfy regular expression pattern: [a-zA-Z0-9_.-]+ and have length between 3 and 255", name)
	}
	return nil
}

// backup is a stored backup's details.
type backup struct {
	id                 int64
	arn, name          string
	tableName, tableID string
	settings           tableSettings
	count, size        int64
	created            int64
}

const backupColumns = `id, arn, name, table_name, table_uuid, settings, item_count, size, created_at`

func scanBackup(row scanner) (backup, error) {
	var b backup
	var settings string
	err := row.Scan(&b.id, &b.arn, &b.name, &b.tableName, &b.tableID, &settings, &b.count, &b.size, &b.created)
	_ = json.Unmarshal([]byte(settings), &b.settings) // This package wrote it.
	return b, err
}

func (s *Service) findBackup(ctx context.Context, q querier, arn string) (backup, error) {
	account, region := scope(ctx)
	b, err := scanBackup(q.QueryRowContext(ctx, `SELECT `+backupColumns+` FROM backups WHERE account = ? AND region = ? AND arn = ?`, account, region, arn))
	if errors.Is(err, sql.ErrNoRows) {
		return backup{}, gen.NewBackupNotFoundExceptionError("Backup not found: " + arn)
	}
	return b, err
}

func ms(t int64) *awsjson.Time { return &awsjson.Time{Time: timeFromMillis(t)} }

func (b backup) details(status string) *gen.BackupDetails {
	return &gen.BackupDetails{BackupArn: b.arn, BackupName: b.name, BackupStatus: status, BackupType: "USER",
		BackupCreationDateTime: ms(b.created), BackupSizeBytes: &b.size}
}

func (b backup) description(status string) *gen.BackupDescription {
	st := b.settings
	t := tableFromSettings(st)
	source := &gen.SourceTableDetails{
		TableName: st.Name, TableId: st.ID, TableArn: st.ARN, KeySchema: schemaOf(t.hash, t.rng), TableCreationDateTime: ms(st.Created),
		BillingMode: st.Billing, ItemCount: &b.count, TableSizeBytes: &b.size,
		ProvisionedThroughput: &gen.ProvisionedThroughput{ReadCapacityUnits: &st.ReadUnits, WriteCapacityUnits: &st.WriteUnits},
	}
	features := &gen.SourceTableFeatureDetails{}
	for _, ix := range st.Indexes {
		projection := &gen.Projection{ProjectionType: ix.Projection, NonKeyAttributes: ix.NonKey}
		if ix.Global {
			read, write := ix.ReadUnits, ix.WriteUnits
			features.GlobalSecondaryIndexes = append(features.GlobalSecondaryIndexes, gen.GlobalSecondaryIndexInfo{
				IndexName: ix.Name, KeySchema: schemaOf(ix.hash(), ix.rng()), Projection: projection,
				ProvisionedThroughput: &gen.ProvisionedThroughput{ReadCapacityUnits: &read, WriteCapacityUnits: &write},
			})
		} else {
			features.LocalSecondaryIndexes = append(features.LocalSecondaryIndexes, gen.LocalSecondaryIndexInfo{
				IndexName: ix.Name, KeySchema: schemaOf(ix.hash(), ix.rng()), Projection: projection,
			})
		}
	}
	features.VectorIndexes = vectorInfo(st.Vectors)
	if st.TTL != "" {
		features.TimeToLiveDescription = &gen.TimeToLiveDescription{AttributeName: st.TTL, TimeToLiveStatus: "ENABLED"}
	}
	if st.StreamView != "" {
		enabled := true
		features.StreamDescription = &gen.StreamSpecification{StreamEnabled: &enabled, StreamViewType: st.StreamView}
	}
	return &gen.BackupDescription{BackupDetails: b.details(status), SourceTableDetails: source, SourceTableFeatureDetails: features}
}

// tableFromSettings rebuilds the parts of a table a backup describes.
func tableFromSettings(st tableSettings) table {
	return table{name: st.Name, hash: key{st.HashName, st.HashType}, rng: key{st.RangeName, st.RangeType},
		billing: st.Billing, readUnits: st.ReadUnits, writeUnits: st.WriteUnits, indexes: st.Indexes, vectors: st.Vectors}
}

// CreateBackup copies a table's settings and items. It's available at once.
func (s *Service) CreateBackup(ctx context.Context, in *gen.CreateBackupInput) (*gen.CreateBackupOutput, error) {
	if err := checkBackupName(in.BackupName); err != nil {
		return nil, err
	}
	var b backup
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		t, err := lookup(ctx, tx, in.TableName)
		var e *awserr.Error
		if errors.As(err, &e) {
			return gen.NewTableNotFoundExceptionError("Table not found: " + in.TableName)
		}
		if err != nil {
			return err
		}
		now := s.clock.Now().UnixMilli()
		raw, _ := json.Marshal(settingsOf(t)) // The settings always encode.
		b = backup{arn: fmt.Sprintf("%s/backup/%014d-%s", t.arn(), now, randomHex(4)), name: in.BackupName, tableName: t.name,
			tableID: t.id, settings: settingsOf(t), created: now}
		account, region := scope(ctx)
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO backups (account, region, arn, name, table_name, table_uuid, settings, item_count, size, created_at)
			SELECT ?, ?, ?, ?, ?, ?, ?, COUNT(*), COALESCE(SUM(size), 0), ? FROM items WHERE table_id = ?
			RETURNING id, item_count, size`, account, region, b.arn, b.name, t.name, t.id, string(raw), now, t.rowID).Scan(&b.id, &b.count, &b.size); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO backup_items (backup_id, item) SELECT ?, item FROM items WHERE table_id = ?`, b.id, t.rowID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.CreateBackupOutput{BackupDetails: b.details("AVAILABLE")}, nil
}

// DescribeBackup describes a backup and the table it came from.
func (s *Service) DescribeBackup(ctx context.Context, in *gen.DescribeBackupInput) (*gen.DescribeBackupOutput, error) {
	b, err := s.findBackup(ctx, s.db, in.BackupArn)
	if err != nil {
		return nil, err
	}
	return &gen.DescribeBackupOutput{BackupDescription: b.description("AVAILABLE")}, nil
}

// DeleteBackup deletes a backup.
func (s *Service) DeleteBackup(ctx context.Context, in *gen.DeleteBackupInput) (*gen.DeleteBackupOutput, error) {
	var b backup
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		if b, err = s.findBackup(ctx, tx, in.BackupArn); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM backups WHERE id = ?`, b.id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.DeleteBackupOutput{BackupDescription: b.description("DELETED")}, nil
}

// ListBackups lists the caller's backups, oldest first, optionally only one table's or those
// made in a time range.
func (s *Service) ListBackups(ctx context.Context, in *gen.ListBackupsInput) (*gen.ListBackupsOutput, error) {
	limit, err := listLimit(in.Limit)
	if err != nil {
		return nil, err
	}
	switch in.BackupType {
	case "", "USER", "ALL":
	case "SYSTEM", "AWS_BACKUP":
		return &gen.ListBackupsOutput{}, nil // This build only makes backups on request.
	default:
		return nil, validation("1 validation error detected: Value '%s' at 'backupType' failed to satisfy constraint: Member must satisfy enum value set: [USER, SYSTEM, AWS_BACKUP, ALL]", in.BackupType)
	}
	lower, upper := int64(0), int64(1<<62)
	if in.TimeRangeLowerBound != nil {
		lower = in.TimeRangeLowerBound.UnixMilli()
	}
	if in.TimeRangeUpperBound != nil {
		upper = in.TimeRangeUpperBound.UnixMilli()
	}
	var after int64
	if in.ExclusiveStartBackupArn != "" {
		b, err := s.findBackup(ctx, s.db, in.ExclusiveStartBackupArn)
		if err != nil {
			return nil, err
		}
		after = b.id
	}
	account, region := scope(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT `+backupColumns+` FROM backups
		WHERE account = ? AND region = ? AND (? = '' OR table_name = ?) AND created_at >= ? AND created_at < ? AND id > ?
		ORDER BY id LIMIT ?`, account, region, in.TableName, in.TableName, lower, upper, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &gen.ListBackupsOutput{}
	for rows.Next() {
		b, _ := scanBackup(rows) // The columns always fit.
		if len(out.BackupSummaries) == limit {
			out.LastEvaluatedBackupArn = out.BackupSummaries[limit-1].BackupArn
			break
		}
		out.BackupSummaries = append(out.BackupSummaries, gen.BackupSummary{
			BackupArn: b.arn, BackupName: b.name, BackupStatus: "AVAILABLE", BackupType: "USER", BackupCreationDateTime: ms(b.created),
			BackupSizeBytes: &b.size, TableName: b.tableName, TableId: b.tableID, TableArn: b.settings.ARN,
		})
	}
	return out, rows.Err()
}

func listLimit(limit *int32) (int, error) {
	if limit == nil {
		return maxListBackups, nil
	}
	if *limit < 1 || *limit > maxListBackups {
		return 0, validation("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value less than or equal to 100 and greater than or equal to 1", *limit)
	}
	return int(*limit), nil
}

// restoreOverrides are what a restore can change about the table it recreates.
type restoreOverrides struct {
	billing    string
	throughput *gen.ProvisionedThroughput
	globals    []gen.GlobalSecondaryIndex
	locals     []gen.LocalSecondaryIndex
	vectors    []gen.VectorIndex
}

// restore creates a table from saved settings and items. As on AWS, it doesn't carry over
// TTL, streams, tags or deletion protection; those are set again on the new table.
func (s *Service) restore(ctx context.Context, target string, st tableSettings, o restoreOverrides, items func(tx *sql.Tx) ([]string, error), summary *gen.RestoreSummary) (*gen.TableDescription, error) {
	if err := checkTableName(target); err != nil {
		return nil, err
	}
	account, region := scope(ctx)
	t := tableFromSettings(st)
	t.name, t.id, t.account, t.region, t.created = target, uuid(), account, region, s.clock.Now().UnixMilli()
	if o.billing != "" || o.throughput != nil {
		mode := o.billing
		if mode == "" {
			mode = t.billing
		}
		var err error
		if t.billing, t.readUnits, t.writeUnits, err = checkBilling(mode, o.throughput); err != nil {
			return nil, err
		}
	}
	if o.globals != nil || o.locals != nil {
		types := map[string]string{t.hash.name: t.hash.kind}
		if t.rng.name != "" {
			types[t.rng.name] = t.rng.kind
		}
		for _, ix := range t.indexes {
			for _, k := range ix.keys() {
				types[k.name] = k.kind
			}
		}
		globals, locals := o.globals, o.locals
		var kept []index
		for _, ix := range t.indexes {
			if ix.Global && globals == nil || !ix.Global && locals == nil {
				kept = append(kept, ix)
			}
		}
		built, err := buildIndexes(t, types, globals, locals)
		if err != nil {
			return nil, err
		}
		t.indexes = append(kept, built...)
	}
	if o.vectors != nil {
		var err error
		if t.vectors, err = buildVectorIndexes(o.vectors); err != nil {
			return nil, err
		}
	}
	if err := checkVectorIndexes(t); err != nil {
		return nil, err
	}
	var out *gen.TableDescription
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		raw, err := items(tx)
		if err != nil {
			return err
		}
		inserted, err := insertTable(ctx, tx, &t)
		if err == nil && !inserted {
			return gen.NewTableAlreadyExistsExceptionError("Table already exists: " + target)
		}
		if err != nil {
			return err
		}
		var st tableStats
		for _, r := range raw {
			item := decodeItem(r)
			k, _ := t.keyOf(item) // The item came from a table with these keys.
			var entries []entry
			for _, ix := range t.indexes {
				if e, in, err := ix.entry(item); err == nil && in {
					entries = append(entries, e)
				}
			}
			if err := save(ctx, tx, t, k, item, entries); err != nil {
				return err
			}
			st.count++
			st.size += int64(attr.ItemSize(item))
		}
		out = describe(t, st)
		out.RestoreSummary = summary
		return nil
	})
	return out, err
}

// RestoreTableFromBackup creates a new table from a backup.
func (s *Service) RestoreTableFromBackup(ctx context.Context, in *gen.RestoreTableFromBackupInput) (*gen.RestoreTableFromBackupOutput, error) {
	b, err := s.findBackup(ctx, s.db, in.BackupArn)
	if err != nil {
		return nil, err
	}
	o := restoreOverrides{billing: in.BillingModeOverride, throughput: in.ProvisionedThroughputOverride, globals: in.GlobalSecondaryIndexOverride, locals: in.LocalSecondaryIndexOverride, vectors: in.VectorIndexOverride}
	summary := &gen.RestoreSummary{SourceBackupArn: b.arn, SourceTableArn: b.settings.ARN, RestoreDateTime: ms(s.clock.Now().UnixMilli()), RestoreInProgress: new(bool)}
	d, err := s.restore(ctx, in.TargetTableName, b.settings, o, func(tx *sql.Tx) ([]string, error) {
		return textColumn(ctx, tx, `SELECT item FROM backup_items WHERE backup_id = ?`, b.id)
	}, summary)
	if err != nil {
		return nil, err
	}
	return &gen.RestoreTableFromBackupOutput{TableDescription: d}, nil
}

// textColumn runs a query that returns one text column.
func textColumn(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s) // The column is text.
		out = append(out, s)
	}
	return out, rows.Err()
}

func (t table) continuousBackups(now time.Time) *gen.ContinuousBackupsDescription {
	d := &gen.PointInTimeRecoveryDescription{PointInTimeRecoveryStatus: "DISABLED"}
	if t.pitrDays > 0 {
		days := int32(t.pitrDays)
		earliest := max(t.pitrSince, now.Add(-time.Duration(t.pitrDays)*day).UnixMilli())
		d.PointInTimeRecoveryStatus, d.RecoveryPeriodInDays = "ENABLED", &days
		d.EarliestRestorableDateTime, d.LatestRestorableDateTime = ms(earliest), ms(now.UnixMilli())
	}
	return &gen.ContinuousBackupsDescription{ContinuousBackupsStatus: "ENABLED", PointInTimeRecoveryDescription: d}
}

// tableOrNotFound looks a table up for the operations that report a missing table as
// TableNotFoundException.
func tableOrNotFound(ctx context.Context, q querier, name string) (table, error) {
	t, err := lookup(ctx, q, name)
	var e *awserr.Error
	if errors.As(err, &e) {
		return table{}, gen.NewTableNotFoundExceptionError("Table not found: " + name)
	}
	return t, err
}

// DescribeContinuousBackups reports whether point-in-time recovery is on, and its window.
func (s *Service) DescribeContinuousBackups(ctx context.Context, in *gen.DescribeContinuousBackupsInput) (*gen.DescribeContinuousBackupsOutput, error) {
	t, err := tableOrNotFound(ctx, s.db, in.TableName)
	if err != nil {
		return nil, err
	}
	return &gen.DescribeContinuousBackupsOutput{ContinuousBackupsDescription: t.continuousBackups(s.clock.Now())}, nil
}

// UpdateContinuousBackups turns point-in-time recovery on or off. Turning it on records every
// current item as the starting point; turning it off discards the history.
func (s *Service) UpdateContinuousBackups(ctx context.Context, in *gen.UpdateContinuousBackupsInput) (*gen.UpdateContinuousBackupsOutput, error) {
	spec := in.PointInTimeRecoverySpecification
	if spec == nil || spec.PointInTimeRecoveryEnabled == nil {
		return nil, validation("1 validation error detected: Value null at 'pointInTimeRecoverySpecification.pointInTimeRecoveryEnabled' failed to satisfy constraint: Member must not be null")
	}
	days := int64(defaultRecoveryDays)
	if spec.RecoveryPeriodInDays != nil {
		days = int64(*spec.RecoveryPeriodInDays)
		if days < 1 || days > defaultRecoveryDays {
			return nil, validation("1 validation error detected: Value '%d' at 'pointInTimeRecoverySpecification.recoveryPeriodInDays' failed to satisfy constraint: Member must have value less than or equal to 35 and greater than or equal to 1", days)
		}
	}
	now := s.clock.Now()
	var out *gen.ContinuousBackupsDescription
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		t, err := tableOrNotFound(ctx, tx, in.TableName)
		if err != nil {
			return err
		}
		switch {
		case *spec.PointInTimeRecoveryEnabled && t.pitrDays == 0:
			t.pitrDays, t.pitrSince = days, now.UnixMilli()
			_, err = tx.ExecContext(ctx, `INSERT INTO item_history (table_id, hk, rk, at, item) SELECT table_id, hk, rk, ?, item FROM items WHERE table_id = ?`, t.pitrSince, t.rowID)
		case *spec.PointInTimeRecoveryEnabled:
			t.pitrDays = days // Already on: only the period changes.
		case t.pitrDays != 0:
			t.pitrDays, t.pitrSince = 0, 0
			_, err = tx.ExecContext(ctx, `DELETE FROM item_history WHERE table_id = ?`, t.rowID)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tables SET pitr_days = ?, pitr_since = ? WHERE id = ?`, t.pitrDays, t.pitrSince, t.rowID); err != nil {
			return err
		}
		out = t.continuousBackups(now)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.UpdateContinuousBackupsOutput{ContinuousBackupsDescription: out}, nil
}

// RestoreTableToPointInTime creates a new table holding a table's items as they were at a
// moment in its recovery window.
func (s *Service) RestoreTableToPointInTime(ctx context.Context, in *gen.RestoreTableToPointInTimeInput) (*gen.RestoreTableToPointInTimeOutput, error) {
	name := in.SourceTableName
	if name == "" {
		account, region := scope(ctx)
		prefix := "arn:aws:dynamodb:" + region + ":" + account + ":table/"
		if len(in.SourceTableArn) <= len(prefix) || in.SourceTableArn[:len(prefix)] != prefix {
			return nil, gen.NewTableNotFoundExceptionError("Table not found: " + in.SourceTableArn)
		}
		name = in.SourceTableArn[len(prefix):]
	}
	source, err := tableOrNotFound(ctx, s.db, name)
	if err != nil {
		return nil, err
	}
	if source.pitrDays == 0 {
		return nil, gen.NewPointInTimeRecoveryUnavailableExceptionError("Point in time recovery is not enabled for table '" + source.name + "'")
	}
	now := s.clock.Now()
	window := source.continuousBackups(now).PointInTimeRecoveryDescription
	at := now
	switch {
	case in.UseLatestRestorableTime != nil && *in.UseLatestRestorableTime:
	case in.RestoreDateTime == nil:
		return nil, validation("One or more parameter values were invalid: RestoreDateTime must be set unless UseLatestRestorableTime is true")
	default:
		at = in.RestoreDateTime.Time
		if at.Before(window.EarliestRestorableDateTime.Time) || at.After(window.LatestRestorableDateTime.Time) {
			return nil, gen.NewInvalidRestoreTimeExceptionError(fmt.Sprintf("Restore time %s isn't between %s and %s",
				at.UTC().Format(time.RFC3339), window.EarliestRestorableDateTime.UTC().Format(time.RFC3339), window.LatestRestorableDateTime.UTC().Format(time.RFC3339)))
		}
	}
	o := restoreOverrides{billing: in.BillingModeOverride, throughput: in.ProvisionedThroughputOverride, globals: in.GlobalSecondaryIndexOverride, locals: in.LocalSecondaryIndexOverride, vectors: in.VectorIndexOverride}
	summary := &gen.RestoreSummary{SourceTableArn: source.arn(), RestoreDateTime: ms(at.UnixMilli()), RestoreInProgress: new(bool)}
	d, err := s.restore(ctx, in.TargetTableName, settingsOf(source), o, func(tx *sql.Tx) ([]string, error) {
		// Each item's latest version at the restore time, unless that version is its deletion.
		return textColumn(ctx, tx, `
			SELECT h.item FROM item_history h WHERE h.table_id = ? AND h.item IS NOT NULL AND h.seq = (
				SELECT MAX(n.seq) FROM item_history n WHERE n.table_id = h.table_id AND n.hk = h.hk AND n.rk = h.rk AND n.at <= ?
			)`, source.rowID, at.UnixMilli())
	}, summary)
	if err != nil {
		return nil, err
	}
	return &gen.RestoreTableToPointInTimeOutput{TableDescription: d}, nil
}
