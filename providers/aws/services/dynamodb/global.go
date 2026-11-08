package dynamodb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

// A global table keeps a replica of a table in each region of its group. The group is
// stored on every replica's row. A write is copied to the other replicas in the same
// transaction, so replication is immediate and writes never conflict. Replicas keep the same
// key schema and indexes, so an item that's valid in one is valid in all of them.
//
// Version 2019.11.21 global tables are managed with UpdateTable, and keep their capacity,
// indexes and TTL setting the same in every replica. Version 2017.11.29 global tables are
// managed with the global table operations, from existing empty tables.

const (
	versionCurrent  = "2019.11.21"
	versionLegacy   = "2017.11.29"
	maxGlobalTables = 100
)

var validRegion = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)

// globalGroup is a global table: its version, the regions with a replica, and when it was
// created, in milliseconds.
type globalGroup struct {
	Version string   `json:"version,omitempty"`
	Regions []string `json:"regions,omitempty"`
	Created int64    `json:"created,omitempty"`
}

// without returns the group with a region's replica gone. A version 2019.11.21 table left
// with one replica isn't global any more.
func (g globalGroup) without(region string) globalGroup {
	g.Regions = slices.DeleteFunc(slices.Clone(g.Regions), func(r string) bool { return r == region })
	if g.Version == versionCurrent && len(g.Regions) < 2 {
		return globalGroup{}
	}
	return g
}

// peers returns the regions of the table's other replicas.
func (t table) peers() []string {
	return slices.DeleteFunc(slices.Clone(t.global.Regions), func(r string) bool { return r == t.region })
}

func regionsJSON(regions []string) string {
	raw, _ := json.Marshal(append([]string{}, regions...)) // Strings always encode.
	return string(raw)
}

// setGroup records a global table on the replicas in members, except those in left, which
// are no longer in it.
func setGroup(ctx context.Context, x execer, account, name string, members, left []string, g globalGroup) error {
	raw, _ := json.Marshal(g) // Strings and numbers always encode.
	_, err := x.ExecContext(ctx, `
		UPDATE tables SET global = iif(region IN (SELECT value FROM json_each(?)), '{}', ?)
		WHERE account = ? AND name = ? AND region IN (SELECT value FROM json_each(?))`,
		regionsJSON(left), string(raw), account, name, regionsJSON(members))
	return err
}

// leaveGroup takes a deleted replica out of its global table.
func leaveGroup(ctx context.Context, x execer, t table) error {
	return setGroup(ctx, x, t.account, t.name, t.global.Regions, []string{t.region}, t.global.without(t.region))
}

// replicasOf reads the table's other replicas.
func replicasOf(ctx context.Context, q querier, t table) ([]table, error) {
	var out []table
	for _, region := range t.peers() {
		r, err := findTable(ctx, q, t.account, region, t.name)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// replicate copies a write to the table's other replicas, which hold the same items.
func replicate(ctx context.Context, tx *sql.Tx, t table, k itemKey, old, item attr.Item, now time.Time) error {
	replicas, err := replicasOf(ctx, tx, t)
	for _, r := range replicas {
		if item == nil {
			err = remove(ctx, tx, r, k)
		} else {
			entries, _ := indexEntries(r, item) // The replica's indexes are the table's, which accepted the item.
			err = save(ctx, tx, r, k, item, entries)
		}
		if err == nil {
			err = recordHistory(ctx, tx, r, k, item, now)
		}
		if err == nil {
			err = recordChange(ctx, tx, r, old, item, now, false)
		}
		if err != nil {
			break
		}
	}
	return err
}

func checkRegion(region string) error {
	if !validRegion.MatchString(region) {
		return validation("One or more parameter values were invalid: Invalid region name: %s", region)
	}
	return nil
}

// checkReplicaUpdates validates UpdateTable's replica changes before anything is read.
func checkReplicaUpdates(updates []gen.ReplicationGroupUpdate) error {
	for _, u := range updates {
		if u.Disassociate != nil {
			return awserr.Unsupported("Disassociating global table replicas")
		}
		n := 0
		for _, set := range []bool{u.Create != nil, u.Update != nil, u.Delete != nil} {
			if set {
				n++
			}
		}
		if n != 1 {
			return validation("One or more parameter values were invalid: A replica update must have exactly one of Create, Update and Delete")
		}
	}
	return nil
}

// applyReplicaUpdates adds, changes and deletes a version 2019.11.21 global table's replicas.
func (s *Service) applyReplicaUpdates(ctx context.Context, tx *sql.Tx, t *table, updates []gen.ReplicationGroupUpdate) error {
	if len(updates) > 0 && t.global.Version == versionLegacy {
		return validation("One or more parameter values were invalid: The table is a replica of a version 2017.11.29 global table. Change its replicas with UpdateGlobalTable.")
	}
	for _, u := range updates {
		var err error
		switch {
		case u.Create != nil:
			err = s.addReplica(ctx, tx, t, *u.Create)
		case u.Update != nil:
			err = updateReplica(ctx, tx, t, *u.Update)
		default:
			err = s.dropReplica(ctx, tx, t, u.Delete.RegionName)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// overrideCapacity applies a replica's read capacity overrides. Only provisioned tables have
// read capacity to override.
func overrideCapacity(r *table, pt *gen.ProvisionedThroughputOverride, indexes []gen.ReplicaGlobalSecondaryIndex) error {
	if pt != nil && pt.ReadCapacityUnits != nil && r.billing == provisioned {
		r.readUnits = *pt.ReadCapacityUnits
	}
	for _, o := range indexes {
		i := globalIndex(*r, o.IndexName)
		if i < 0 {
			return validation("One or more parameter values were invalid: The table has no global secondary index named %s", o.IndexName)
		}
		if pt := o.ProvisionedThroughputOverride; pt != nil && pt.ReadCapacityUnits != nil && r.billing == provisioned {
			r.indexes[i].ReadUnits = *pt.ReadCapacityUnits
		}
	}
	return nil
}

// globalIndex returns the position of a global secondary index in the table's indexes, or -1.
func globalIndex(t table, name string) int {
	return slices.IndexFunc(t.indexes, func(ix index) bool { return ix.Global && ix.Name == name })
}

// addReplica creates a replica of the table in another region, with the table's settings and
// a copy of its items, making the table a version 2019.11.21 global table if it isn't one.
func (s *Service) addReplica(ctx context.Context, tx *sql.Tx, t *table, c gen.CreateReplicationGroupMemberAction) error {
	if err := checkRegion(c.RegionName); err != nil {
		return err
	}
	if c.RegionName == t.region || slices.Contains(t.global.Regions, c.RegionName) {
		return validation("One or more parameter values were invalid: The table already has a replica in region %s", c.RegionName)
	}
	r := *t
	r.region, r.id, r.created, r.tags, r.deletionProtection = c.RegionName, uuid(), s.clock.Now().UnixMilli(), nil, false
	r.indexes = slices.Clone(t.indexes)
	if err := overrideCapacity(&r, c.ProvisionedThroughputOverride, c.GlobalSecondaryIndexes); err != nil {
		return err
	}
	inserted, err := insertTable(ctx, tx, &r)
	if err == nil && !inserted {
		return validation("One or more parameter values were invalid: A table named %s already exists in region %s", t.name, c.RegionName)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE tables SET ttl_attribute = ? WHERE id = ?`, r.ttl, r.rowID)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO items (table_id, hk, rk, segment, size, item, expires)
			SELECT ?, hk, rk, segment, size, item, expires FROM items WHERE table_id = ?`, r.rowID, t.rowID)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO index_items (table_id, idx, hk, rk, thk, trk, segment)
			SELECT ?, idx, hk, rk, thk, trk, segment FROM index_items WHERE table_id = ?`, r.rowID, t.rowID)
	}
	if err != nil {
		return err
	}
	g := t.global
	if g.Version == "" {
		g = globalGroup{Version: versionCurrent, Regions: []string{t.region}, Created: r.created}
	}
	g.Regions = append(slices.Clone(g.Regions), c.RegionName)
	slices.Sort(g.Regions)
	t.global = g
	return setGroup(ctx, tx, t.account, t.name, g.Regions, nil, g)
}

func noReplica(region string) error {
	return validation("One or more parameter values were invalid: The table has no replica in region %s", region)
}

// updateReplica changes a replica's read capacity overrides.
func updateReplica(ctx context.Context, tx *sql.Tx, t *table, u gen.UpdateReplicationGroupMemberAction) error {
	if !slices.Contains(t.global.Regions, u.RegionName) {
		return noReplica(u.RegionName)
	}
	r := t
	if u.RegionName != t.region {
		found, err := findTable(ctx, tx, t.account, u.RegionName, t.name)
		if err != nil {
			return err
		}
		r = &found
	}
	if err := overrideCapacity(r, u.ProvisionedThroughputOverride, u.GlobalSecondaryIndexes); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE tables SET read_units = ?, indexes = ? WHERE id = ?`, r.readUnits, mustJSON(r.indexes), r.rowID)
	return err
}

// dropReplica deletes the table's replica in another region.
func (s *Service) dropReplica(ctx context.Context, tx *sql.Tx, t *table, region string) error {
	switch {
	case region == t.region:
		return validation("One or more parameter values were invalid: Delete the replica in %s, the region of the request, with DeleteTable", region)
	case !slices.Contains(t.global.Regions, region):
		return noReplica(region)
	}
	r, err := findTable(ctx, tx, t.account, region, t.name)
	if err == nil && r.deletionProtection {
		return validation("Resource cannot be deleted as it is currently protected against deletion. Disable deletion protection first.")
	}
	if err == nil {
		err = s.dropTable(ctx, tx, r)
	}
	if err == nil {
		err = leaveGroup(ctx, tx, r)
	}
	t.global = t.global.without(region)
	return err
}

// syncReplicas copies capacity, index and vector index changes to the table's other replicas.
func (s *Service) syncReplicas(ctx context.Context, tx *sql.Tx, t table, in *gen.UpdateTableInput, created string) error {
	if in.BillingMode == "" && in.ProvisionedThroughput == nil && len(in.GlobalSecondaryIndexUpdates) == 0 && len(in.VectorIndexUpdates) == 0 {
		return nil
	}
	replicas, err := replicasOf(ctx, tx, t)
	for _, r := range replicas {
		r.indexes = t.indexes
		_, err = tx.ExecContext(ctx, `UPDATE tables SET billing_mode = ?, read_units = ?, write_units = ?, indexes = ?, vectors = ? WHERE id = ?`,
			t.billing, t.readUnits, t.writeUnits, mustJSON(t.indexes), vectorsJSON(t.vectors), r.rowID)
		if err == nil {
			err = s.applyIndexData(ctx, tx, r, in, created)
		}
		if err != nil {
			break
		}
	}
	return err
}

func globalTableARN(account, name string) string {
	return "arn:aws:dynamodb::" + account + ":global-table/" + name
}

func describeGlobal(account, name string, g globalGroup) *gen.GlobalTableDescription {
	created := awsjson.Time{Time: timeFromMillis(g.Created)}
	out := &gen.GlobalTableDescription{
		GlobalTableName: name, GlobalTableArn: globalTableARN(account, name), GlobalTableStatus: statusActive, CreationDateTime: &created,
	}
	for _, region := range g.Regions {
		out.ReplicationGroup = append(out.ReplicationGroup, gen.ReplicaDescription{RegionName: region})
	}
	return out
}

type rowsQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// membersOf reads the replicas of a version 2017.11.29 global table, by region.
func membersOf(ctx context.Context, q rowsQuerier, account, name string) ([]table, error) {
	if err := checkTableName(name); err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT `+tableColumns+` FROM tables
		WHERE account = ? AND name = ? AND json_extract(global, '$.version') = ? ORDER BY region`, account, name, versionLegacy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []table
	for rows.Next() {
		t, _ := scanTable(rows) // The query selects tableColumns.
		members = append(members, t)
	}
	if len(members) == 0 {
		return nil, gen.NewGlobalTableNotFoundExceptionError("Global table not found: Global table with name: " + name + " does not exist.")
	}
	return members, nil
}

// shape is a table's key schema, indexes and vector indexes, which every replica must share.
func shape(t table) string {
	indexes := slices.Clone(t.indexes)
	for i := range indexes {
		indexes[i].ReadUnits, indexes[i].WriteUnits = 0, 0
	}
	slices.SortFunc(indexes, func(a, b index) int { return strings.Compare(a.Name, b.Name) })
	vectors := slices.SortedFunc(slices.Values(t.vectors), func(a, b vectorIndex) int { return strings.Compare(a.Name, b.Name) })
	return fmt.Sprint(t.hash, t.rng) + mustJSON(indexes) + vectorsJSON(vectors)
}

// joinable checks that a region's table can join a version 2017.11.29 global table: it
// exists, isn't in a global table, streams new and old images, is empty, and has the same key
// schema and indexes as the other replicas.
func joinable(ctx context.Context, q querier, account, region, name string, like *table) (table, error) {
	if err := checkRegion(region); err != nil {
		return table{}, err
	}
	t, err := findTable(ctx, q, account, region, name)
	if errors.Is(err, sql.ErrNoRows) {
		err = gen.NewTableNotFoundExceptionError("Table not found: " + name + " in region " + region)
	}
	var used bool
	if err == nil {
		err = q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM items WHERE table_id = ?)`, t.rowID).Scan(&used)
	}
	if err != nil {
		return table{}, err
	}
	where := "Table " + name + " in region " + region
	switch {
	case t.global.Version != "":
		return table{}, validation("One or more parameter values were invalid: %s is already a replica of a global table", where)
	case t.streamID == 0 || t.streamView != "NEW_AND_OLD_IMAGES":
		return table{}, validation("One or more parameter values were invalid: %s must have a stream with view type NEW_AND_OLD_IMAGES", where)
	case used:
		return table{}, validation("One or more parameter values were invalid: %s must be empty", where)
	case like != nil && shape(t) != shape(*like):
		return table{}, validation("One or more parameter values were invalid: %s must have the same key schema and indexes as the other replicas", where)
	}
	return t, nil
}

// CreateGlobalTable makes a version 2017.11.29 global table from a table in each of the
// listed regions.
func (s *Service) CreateGlobalTable(ctx context.Context, in *gen.CreateGlobalTableInput) (*gen.CreateGlobalTableOutput, error) {
	if err := checkTableName(in.GlobalTableName); err != nil {
		return nil, err
	}
	if len(in.ReplicationGroup) == 0 {
		return nil, validation("1 validation error detected: Value '[]' at 'replicationGroup' failed to satisfy constraint: Member must have length greater than or equal to 1")
	}
	account, _ := scope(ctx)
	g := globalGroup{Version: versionLegacy, Created: s.clock.Now().UnixMilli()}
	for _, r := range in.ReplicationGroup {
		if slices.Contains(g.Regions, r.RegionName) {
			return nil, validation("One or more parameter values were invalid: Region %s is listed more than once", r.RegionName)
		}
		g.Regions = append(g.Regions, r.RegionName)
	}
	slices.Sort(g.Regions)
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		_, err := membersOf(ctx, tx, account, in.GlobalTableName)
		var e *awserr.Error
		switch {
		case err == nil:
			return gen.NewGlobalTableAlreadyExistsExceptionError("Global table already exists: " + in.GlobalTableName)
		case !errors.As(err, &e):
			return err
		}
		var like *table
		for _, region := range g.Regions {
			t, err := joinable(ctx, tx, account, region, in.GlobalTableName, like)
			if err != nil {
				return err
			}
			like = &t
		}
		return setGroup(ctx, tx, account, in.GlobalTableName, g.Regions, nil, g)
	})
	if err != nil {
		return nil, err
	}
	return &gen.CreateGlobalTableOutput{GlobalTableDescription: describeGlobal(account, in.GlobalTableName, g)}, nil
}

// DescribeGlobalTable describes a version 2017.11.29 global table.
func (s *Service) DescribeGlobalTable(ctx context.Context, in *gen.DescribeGlobalTableInput) (*gen.DescribeGlobalTableOutput, error) {
	account, _ := scope(ctx)
	members, err := membersOf(ctx, s.db, account, in.GlobalTableName)
	if err != nil {
		return nil, err
	}
	return &gen.DescribeGlobalTableOutput{GlobalTableDescription: describeGlobal(account, in.GlobalTableName, members[0].global)}, nil
}

// UpdateGlobalTable adds replicas to a version 2017.11.29 global table, from empty tables in
// other regions, or removes them, leaving the tables as they are.
func (s *Service) UpdateGlobalTable(ctx context.Context, in *gen.UpdateGlobalTableInput) (*gen.UpdateGlobalTableOutput, error) {
	if len(in.ReplicaUpdates) == 0 {
		return nil, validation("1 validation error detected: Value '[]' at 'replicaUpdates' failed to satisfy constraint: Member must have length greater than or equal to 1")
	}
	for _, u := range in.ReplicaUpdates {
		if (u.Create == nil) == (u.Delete == nil) {
			return nil, validation("One or more parameter values were invalid: A replica update must have exactly one of Create and Delete")
		}
	}
	account, _ := scope(ctx)
	var g globalGroup
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		members, err := membersOf(ctx, tx, account, in.GlobalTableName)
		if err != nil {
			return err
		}
		g = members[0].global
		var left []string
		for _, u := range in.ReplicaUpdates {
			if u.Create != nil {
				region := u.Create.RegionName
				if slices.Contains(g.Regions, region) {
					return gen.NewReplicaAlreadyExistsExceptionError("Replica already exists: " + region)
				}
				if _, err := joinable(ctx, tx, account, region, in.GlobalTableName, &members[0]); err != nil {
					return err
				}
				g.Regions = append(g.Regions, region)
				continue
			}
			region := u.Delete.RegionName
			if !slices.Contains(g.Regions, region) {
				return gen.NewReplicaNotFoundExceptionError("Replica not found: " + region)
			}
			g.Regions = slices.DeleteFunc(g.Regions, func(r string) bool { return r == region })
			left = append(left, region)
		}
		slices.Sort(g.Regions)
		return setGroup(ctx, tx, account, in.GlobalTableName, slices.Concat(g.Regions, left), left, g)
	})
	if err != nil {
		return nil, err
	}
	return &gen.UpdateGlobalTableOutput{GlobalTableDescription: describeGlobal(account, in.GlobalTableName, g)}, nil
}

// ListGlobalTables lists the caller's version 2017.11.29 global tables, optionally only those
// with a replica in one region.
func (s *Service) ListGlobalTables(ctx context.Context, in *gen.ListGlobalTablesInput) (*gen.ListGlobalTablesOutput, error) {
	limit := maxGlobalTables
	if in.Limit != nil {
		if *in.Limit < 1 {
			return nil, validation("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value greater than or equal to 1", *in.Limit)
		}
		limit = min(int(*in.Limit), maxGlobalTables)
	}
	account, _ := scope(ctx)
	var raw string
	err := s.db.QueryRowContext(ctx, `
		SELECT json_group_array(json_object('name', name, 'regions', json_extract(global, '$.regions'))) FROM (
			SELECT name, MIN(global) AS global FROM tables
			WHERE account = ? AND json_extract(global, '$.version') = ? AND name > ?
				AND (? = '' OR EXISTS (SELECT 1 FROM json_each(global, '$.regions') WHERE value = ?))
			GROUP BY name ORDER BY name LIMIT ?
		)`, account, versionLegacy, in.ExclusiveStartGlobalTableName, in.RegionName, in.RegionName, limit+1).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var found []struct {
		Name    string   `json:"name"`
		Regions []string `json:"regions"`
	}
	_ = json.Unmarshal([]byte(raw), &found) // SQLite produced this JSON from stored values.
	out := &gen.ListGlobalTablesOutput{}
	for i, f := range found {
		if i == limit {
			out.LastEvaluatedGlobalTableName = found[i-1].Name
			break
		}
		gt := gen.GlobalTable{GlobalTableName: f.Name}
		for _, region := range f.Regions {
			gt.ReplicationGroup = append(gt.ReplicationGroup, gen.Replica{RegionName: region})
		}
		out.GlobalTables = append(out.GlobalTables, gt)
	}
	return out, nil
}

func replicaSettings(members []table) []gen.ReplicaSettingsDescription {
	var out []gen.ReplicaSettingsDescription
	for _, t := range members {
		d := gen.ReplicaSettingsDescription{
			RegionName: t.region, ReplicaStatus: statusActive, ReplicaBillingModeSummary: &gen.BillingModeSummary{BillingMode: t.billing},
			ReplicaProvisionedReadCapacityUnits: &t.readUnits, ReplicaProvisionedWriteCapacityUnits: &t.writeUnits,
		}
		for _, ix := range t.indexes {
			if ix.Global {
				d.ReplicaGlobalSecondaryIndexSettings = append(d.ReplicaGlobalSecondaryIndexSettings, gen.ReplicaGlobalSecondaryIndexSettingsDescription{
					IndexName: ix.Name, IndexStatus: statusActive, ProvisionedReadCapacityUnits: &ix.ReadUnits, ProvisionedWriteCapacityUnits: &ix.WriteUnits,
				})
			}
		}
		out = append(out, d)
	}
	return out
}

// DescribeGlobalTableSettings reports the capacity settings of a version 2017.11.29 global
// table's replicas.
func (s *Service) DescribeGlobalTableSettings(ctx context.Context, in *gen.DescribeGlobalTableSettingsInput) (*gen.DescribeGlobalTableSettingsOutput, error) {
	account, _ := scope(ctx)
	members, err := membersOf(ctx, s.db, account, in.GlobalTableName)
	if err != nil {
		return nil, err
	}
	return &gen.DescribeGlobalTableSettingsOutput{GlobalTableName: in.GlobalTableName, ReplicaSettings: replicaSettings(members)}, nil
}

func noIndex(name string) error {
	return gen.NewIndexNotFoundExceptionError("Index not found: " + name)
}

// applyGlobalSettings applies UpdateGlobalTableSettings to one replica. Auto scaling settings
// are accepted but have no effect, as capacity isn't limited locally.
func applyGlobalSettings(t *table, in *gen.UpdateGlobalTableSettingsInput) error {
	if in.GlobalTableBillingMode != "" {
		t.billing = in.GlobalTableBillingMode
	}
	if w := in.GlobalTableProvisionedWriteCapacityUnits; w != nil {
		t.writeUnits = *w
	}
	for _, u := range in.GlobalTableGlobalSecondaryIndexSettingsUpdate {
		i := globalIndex(*t, u.IndexName)
		if i < 0 {
			return noIndex(u.IndexName)
		}
		if u.ProvisionedWriteCapacityUnits != nil {
			t.indexes[i].WriteUnits = *u.ProvisionedWriteCapacityUnits
		}
	}
	for _, u := range in.ReplicaSettingsUpdate {
		if u.RegionName != t.region {
			continue
		}
		if u.ReplicaProvisionedReadCapacityUnits != nil {
			t.readUnits = *u.ReplicaProvisionedReadCapacityUnits
		}
		for _, iu := range u.ReplicaGlobalSecondaryIndexSettingsUpdate {
			i := globalIndex(*t, iu.IndexName)
			if i < 0 {
				return noIndex(iu.IndexName)
			}
			if iu.ProvisionedReadCapacityUnits != nil {
				t.indexes[i].ReadUnits = *iu.ProvisionedReadCapacityUnits
			}
		}
	}
	if t.billing == payPerRequest {
		t.readUnits, t.writeUnits = 0, 0
		for i := range t.indexes {
			t.indexes[i].ReadUnits, t.indexes[i].WriteUnits = 0, 0
		}
		return nil
	}
	units := []int64{t.readUnits, t.writeUnits}
	for _, ix := range t.indexes {
		if ix.Global {
			units = append(units, ix.ReadUnits, ix.WriteUnits)
		}
	}
	if slices.Min(units) < 1 {
		return validation("One or more parameter values were invalid: A provisioned replica and its global secondary indexes need read and write capacity units of at least 1")
	}
	return nil
}

// UpdateGlobalTableSettings changes the billing mode and capacity of a version 2017.11.29
// global table's replicas.
func (s *Service) UpdateGlobalTableSettings(ctx context.Context, in *gen.UpdateGlobalTableSettingsInput) (*gen.UpdateGlobalTableSettingsOutput, error) {
	if mode := in.GlobalTableBillingMode; mode != "" && mode != provisioned && mode != payPerRequest {
		return nil, validation("1 validation error detected: Value '%s' at 'globalTableBillingMode' failed to satisfy constraint: Member must satisfy enum value set: [PROVISIONED, PAY_PER_REQUEST]", mode)
	}
	account, _ := scope(ctx)
	var members []table
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		if members, err = membersOf(ctx, tx, account, in.GlobalTableName); err != nil {
			return err
		}
		for _, u := range in.ReplicaSettingsUpdate {
			if !slices.ContainsFunc(members, func(t table) bool { return t.region == u.RegionName }) {
				return gen.NewReplicaNotFoundExceptionError("Replica not found: " + u.RegionName)
			}
		}
		for i := range members {
			t := &members[i]
			if err := applyGlobalSettings(t, in); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tables SET billing_mode = ?, read_units = ?, write_units = ?, indexes = ? WHERE id = ?`,
				t.billing, t.readUnits, t.writeUnits, mustJSON(t.indexes), t.rowID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.UpdateGlobalTableSettingsOutput{GlobalTableName: in.GlobalTableName, ReplicaSettings: replicaSettings(members)}, nil
}
