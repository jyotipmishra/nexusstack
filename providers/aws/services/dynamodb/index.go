package dynamodb

import (
	"context"
	"database/sql"
	"hash/fnv"
	"maps"
	"slices"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

const (
	maxLocalIndexes  = 5
	maxGlobalIndexes = 20
	projectAll       = "ALL"
	projectKeys      = "KEYS_ONLY"
	projectInclude   = "INCLUDE"
)

// index is a secondary index's settings, stored as JSON with its table.
type index struct {
	Name       string   `json:"name"`
	Global     bool     `json:"global"`
	HashName   string   `json:"hashName"`
	HashType   string   `json:"hashType"`
	RangeName  string   `json:"rangeName,omitempty"`
	RangeType  string   `json:"rangeType,omitempty"`
	Projection string   `json:"projection"`
	NonKey     []string `json:"nonKey,omitempty"`
	ReadUnits  int64    `json:"readUnits,omitempty"`
	WriteUnits int64    `json:"writeUnits,omitempty"`
}

func (ix index) hash() key { return key{ix.HashName, ix.HashType} }
func (ix index) rng() key  { return key{ix.RangeName, ix.RangeType} }

func (ix index) keys() []key {
	if ix.RangeName == "" {
		return []key{ix.hash()}
	}
	return []key{ix.hash(), ix.rng()}
}

func (ix index) arn(t table) string { return t.arn() + "/index/" + ix.Name }

// project returns the attributes of an item the index holds: the table and index keys, and
// the index's other attributes.
func (ix index) project(t table, item attr.Item) attr.Item {
	if ix.Projection == projectAll {
		return item
	}
	out := attr.Item{}
	names := slices.Concat(ix.NonKey, []string{t.hash.name, t.rng.name, ix.HashName, ix.RangeName})
	for _, name := range names {
		if v, ok := item[name]; ok {
			out[name] = v
		}
	}
	return out
}

// findIndex returns a table's index by name.
func (t table) findIndex(name string) (index, bool) {
	i := slices.IndexFunc(t.indexes, func(ix index) bool { return ix.Name == name })
	if i < 0 {
		return index{}, false
	}
	return t.indexes[i], true
}

// attributeTypes reads attribute definitions.
func attributeTypes(defs []gen.AttributeDefinition) (map[string]string, error) {
	types := map[string]string{}
	for _, d := range defs {
		switch {
		case d.AttributeType != attr.S && d.AttributeType != attr.N && d.AttributeType != attr.B:
			return nil, validation("1 validation error detected: Value '%s' at 'attributeDefinitions.member.attributeType' failed to satisfy constraint: Member must satisfy enum value set: [B, N, S]", d.AttributeType)
		case types[d.AttributeName] != "":
			return nil, validation("Cannot have two attributes with the same name")
		}
		types[d.AttributeName] = d.AttributeType
	}
	return types, nil
}

// keySchema validates a table's or index's key schema against the attribute definitions.
func keySchema(schema []gen.KeySchemaElement, types map[string]string) (hash, rng key, err error) {
	switch {
	case len(schema) == 0 || len(schema) > 2:
		return key{}, key{}, validation("1 validation error detected: Value at 'keySchema' failed to satisfy constraint: Member must have length less than or equal to 2 and greater than or equal to 1")
	case schema[0].KeyType != "HASH":
		return key{}, key{}, validation("Invalid KeySchema: The first KeySchemaElement is not a HASH key type")
	case len(schema) == 2 && schema[1].KeyType != "RANGE":
		return key{}, key{}, validation("Invalid KeySchema: The second KeySchemaElement is not a RANGE key type")
	case len(schema) == 2 && schema[0].AttributeName == schema[1].AttributeName:
		return key{}, key{}, validation("Both the Hash Key and the Range Key element in the KeySchema have the same name")
	}
	for _, k := range schema {
		if types[k.AttributeName] == "" {
			return key{}, key{}, validation("One or more parameter values were invalid: Some index key attributes are not defined in AttributeDefinitions. Keys: [%s], AttributeDefinitions: %v", k.AttributeName, slices.Sorted(maps.Keys(types)))
		}
	}
	hash = key{schema[0].AttributeName, types[schema[0].AttributeName]}
	if len(schema) == 2 {
		rng = key{schema[1].AttributeName, types[schema[1].AttributeName]}
	}
	return hash, rng, nil
}

// checkDefinitionsUsed requires every attribute definition to be a key of the table or one
// of its indexes.
func checkDefinitionsUsed(types map[string]string, t table) error {
	used := map[string]bool{t.hash.name: true, t.rng.name: true}
	for _, ix := range t.indexes {
		used[ix.HashName], used[ix.RangeName] = true, true
	}
	for name := range types {
		if used[name] {
			continue
		}
		if len(t.indexes) == 0 {
			return validation("One or more parameter values were invalid: Number of attributes in KeySchema does not exactly match number of attributes defined in AttributeDefinitions")
		}
		return validation("One or more parameter values were invalid: Some AttributeDefinitions are not used. AttributeDefinitions: %v", slices.Sorted(maps.Keys(types)))
	}
	return nil
}

// checkProjection validates an index's projection.
func checkProjection(name string, p *gen.Projection) error {
	switch {
	case p == nil:
		return validation("One or more parameter values were invalid: Projection must be specified for index: %s", name)
	case p.ProjectionType != projectAll && p.ProjectionType != projectKeys && p.ProjectionType != projectInclude:
		return validation("1 validation error detected: Value '%s' at 'projection.projectionType' failed to satisfy constraint: Member must satisfy enum value set: [ALL, INCLUDE, KEYS_ONLY]", p.ProjectionType)
	case p.ProjectionType != projectInclude && len(p.NonKeyAttributes) > 0:
		return validation("One or more parameter values were invalid: ProjectionType is %s, but NonKeyAttributes is specified", p.ProjectionType)
	case p.ProjectionType == projectInclude && len(p.NonKeyAttributes) == 0:
		return validation("One or more parameter values were invalid: NonKeyAttributes must be specified when ProjectionType is INCLUDE")
	}
	return nil
}

// newIndex validates one index definition.
func newIndex(name string, schema []gen.KeySchemaElement, p *gen.Projection, types map[string]string, global bool) (index, error) {
	if !validTableName.MatchString(name) {
		return index{}, validation("1 validation error detected: Value '%s' at 'indexName' failed to satisfy constraint: Member must satisfy regular expression pattern: [a-zA-Z0-9_.-]+ and have length between 3 and 255", name)
	}
	hash, rng, err := keySchema(schema, types)
	if err != nil {
		return index{}, err
	}
	if err := checkProjection(name, p); err != nil {
		return index{}, err
	}
	return index{Name: name, Global: global, HashName: hash.name, HashType: hash.kind, RangeName: rng.name, RangeType: rng.kind,
		Projection: p.ProjectionType, NonKey: p.NonKeyAttributes}, nil
}

// checkIndexThroughput applies the billing rules to a global index's throughput.
func checkIndexThroughput(ix *index, billing string, pt *gen.ProvisionedThroughput) error {
	if billing == payPerRequest {
		if pt != nil {
			return validation("One or more parameter values were invalid: ProvisionedThroughput should not be specified for index: %s when BillingMode is PAY_PER_REQUEST", ix.Name)
		}
		return nil
	}
	if pt == nil || pt.ReadCapacityUnits == nil || pt.WriteCapacityUnits == nil || *pt.ReadCapacityUnits < 1 || *pt.WriteCapacityUnits < 1 {
		return validation("One or more parameter values were invalid: ProvisionedThroughput must be specified for index: %s", ix.Name)
	}
	ix.ReadUnits, ix.WriteUnits = *pt.ReadCapacityUnits, *pt.WriteCapacityUnits
	return nil
}

// buildIndexes validates the indexes of a new table.
func buildIndexes(t table, types map[string]string, globals []gen.GlobalSecondaryIndex, locals []gen.LocalSecondaryIndex) ([]index, error) {
	switch {
	case len(locals) > maxLocalIndexes:
		return nil, validation("One or more parameter values were invalid: Number of LocalSecondaryIndexes exceeds per-table limit of 5")
	case len(globals) > maxGlobalIndexes:
		return nil, validation("One or more parameter values were invalid: Number of GlobalSecondaryIndexes exceeds per-table limit of 20")
	case len(locals) > 0 && t.rng.name == "":
		return nil, validation("One or more parameter values were invalid: Table KeySchema does not have a range key, which is required when specifying a LocalSecondaryIndex")
	}
	var out []index
	for _, l := range locals {
		ix, err := newIndex(l.IndexName, l.KeySchema, l.Projection, types, false)
		if err != nil {
			return nil, err
		}
		if ix.HashName != t.hash.name || ix.RangeName == "" {
			return nil, validation("One or more parameter values were invalid: Index KeySchema does not have the same leading hash key as table KeySchema for index: %s. index hash key: %s, table hash key: %s", ix.Name, ix.HashName, t.hash.name)
		}
		out = append(out, ix)
	}
	for _, g := range globals {
		ix, err := newIndex(g.IndexName, g.KeySchema, g.Projection, types, true)
		if err != nil {
			return nil, err
		}
		if err := checkIndexThroughput(&ix, t.billing, g.ProvisionedThroughput); err != nil {
			return nil, err
		}
		out = append(out, ix)
	}
	for i, ix := range out {
		if slices.ContainsFunc(out[:i], func(o index) bool { return o.Name == ix.Name }) {
			return nil, validation("One or more parameter values were invalid: Duplicate index name: %s", ix.Name)
		}
	}
	return out, nil
}

// entry is one item's place in one index.
type entry struct {
	index  string
	hk, rk []byte
}

// indexEntries returns where an item belongs in each index. An item without an index's key
// attributes isn't in that index. A key attribute of the wrong type, or an empty one, is an
// error, as on AWS.
func indexEntries(t table, item attr.Item) ([]entry, error) {
	var out []entry
	for _, ix := range t.indexes {
		e, in, err := ix.entry(item)
		if err != nil {
			return nil, err
		}
		if in {
			out = append(out, e)
		}
	}
	return out, nil
}

func (ix index) entry(item attr.Item) (entry, bool, error) {
	e := entry{index: ix.Name, rk: []byte{}}
	for i, k := range ix.keys() {
		v, ok := item[k.name]
		if !ok {
			return entry{}, false, nil
		}
		switch {
		case attr.Kind(v) != k.kind:
			return entry{}, false, validation("One or more parameter values were invalid: Type mismatch for Index Key %s Expected: %s Actual: %s IndexName: %s", k.name, k.kind, attr.Kind(v), ix.Name)
		case len(attr.KeyBytes(v)) == 0:
			return entry{}, false, validation("One or more parameter values are not valid. A value specified for a secondary index key is not supported. The AttributeValue for a key attribute cannot contain an empty %s value. IndexName: %s, IndexKey: %s", map[string]string{attr.S: "string", attr.B: "binary"}[k.kind], ix.Name, k.name)
		}
		if i == 0 {
			e.hk = attr.KeyBytes(v)
		} else {
			e.rk = attr.KeyBytes(v)
		}
	}
	return e, true, nil
}

func segmentOf(b []byte) uint32 {
	h := fnv.New32a()
	_, _ = h.Write(b)
	return h.Sum32()
}

// writeEntries replaces an item's index entries.
func writeEntries(ctx context.Context, x execer, t table, k itemKey, entries []entry) error {
	if err := deleteEntries(ctx, x, t, k); err != nil {
		return err
	}
	for _, e := range entries {
		_, err := x.ExecContext(ctx, `INSERT INTO index_items (table_id, idx, hk, rk, thk, trk, segment) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			t.rowID, e.index, e.hk, e.rk, k.hk, k.rk, segmentOf(e.hk))
		if err != nil {
			return err
		}
	}
	return nil
}

func deleteEntries(ctx context.Context, x execer, t table, k itemKey) error {
	_, err := x.ExecContext(ctx, `DELETE FROM index_items WHERE table_id = ? AND thk = ? AND trk = ?`, t.rowID, k.hk, k.rk)
	return err
}

// indexStats is an index's item count and size.
type indexStats struct{ count, size int64 }

// tableStats is a table's item count and size, and its indexes'.
type tableStats struct {
	count, size int64
	indexes     map[string]indexStats
	streamLabel string // The table's most recent stream, if it has had one.
}

func stats(ctx context.Context, q interface {
	querier
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, t table) (tableStats, error) {
	st := tableStats{indexes: map[string]indexStats{}}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size), 0) FROM items WHERE table_id = ?`, t.rowID).Scan(&st.count, &st.size); err != nil {
		return st, err
	}
	var err error
	if st.streamLabel, err = latestStream(ctx, q, t); err != nil {
		return st, err
	}
	var rows *sql.Rows
	rows, err = q.QueryContext(ctx, `
		SELECT x.idx, COUNT(*), COALESCE(SUM(i.size), 0) FROM index_items x
		JOIN items i ON i.table_id = x.table_id AND i.hk = x.thk AND i.rk = x.trk
		WHERE x.table_id = ? GROUP BY x.idx`, t.rowID)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var s indexStats
		_ = rows.Scan(&name, &s.count, &s.size) // The query's columns always fit.
		st.indexes[name] = s
	}
	return st, rows.Err()
}

func schemaOf(hash, rng key) []gen.KeySchemaElement {
	out := []gen.KeySchemaElement{{AttributeName: hash.name, KeyType: "HASH"}}
	if rng.name != "" {
		out = append(out, gen.KeySchemaElement{AttributeName: rng.name, KeyType: "RANGE"})
	}
	return out
}

// describeIndexes fills in a table description's indexes.
func describeIndexes(out *gen.TableDescription, t table, st tableStats) {
	for _, ix := range t.indexes {
		s := st.indexes[ix.Name]
		projection := &gen.Projection{ProjectionType: ix.Projection, NonKeyAttributes: ix.NonKey}
		if !ix.Global {
			out.LocalSecondaryIndexes = append(out.LocalSecondaryIndexes, gen.LocalSecondaryIndexDescription{
				IndexName: ix.Name, IndexArn: ix.arn(t), KeySchema: schemaOf(ix.hash(), ix.rng()), Projection: projection,
				ItemCount: &s.count, IndexSizeBytes: &s.size,
			})
			continue
		}
		read, write := ix.ReadUnits, ix.WriteUnits
		out.GlobalSecondaryIndexes = append(out.GlobalSecondaryIndexes, gen.GlobalSecondaryIndexDescription{
			IndexName: ix.Name, IndexArn: ix.arn(t), KeySchema: schemaOf(ix.hash(), ix.rng()), Projection: projection,
			ItemCount: &s.count, IndexSizeBytes: &s.size, IndexStatus: statusActive, Backfilling: new(bool),
			ProvisionedThroughput: &gen.ProvisionedThroughputDescription{ReadCapacityUnits: &read, WriteCapacityUnits: &write, NumberOfDecreasesToday: new(int64)},
		})
	}
}
