package dynamodb

import (
	"context"
	"errors"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/expr"
)

const (
	maxPageBytes     = 1024 * 1024
	maxTotalSegments = 1000000
	selectCount      = "COUNT"
	selectAll        = "ALL_ATTRIBUTES"
	selectProjected  = "ALL_PROJECTED_ATTRIBUTES"
	selectSpecific   = "SPECIFIC_ATTRIBUTES"
)

// source is what a read walks: a table, or one of its indexes.
type source struct {
	t  table
	ix *index
}

func (s source) hash() key {
	if s.ix != nil {
		return s.ix.hash()
	}
	return s.t.hash
}

func (s source) rng() key {
	if s.ix != nil {
		return s.ix.rng()
	}
	return s.t.rng
}

// from returns the item columns, and the FROM and base WHERE clauses. Both forms name the
// keys being read k.hk and k.rk.
func (s source) from() (string, string, string, []any) {
	if s.ix == nil {
		return "k.item, k.size", "items k", "k.table_id = ?", []any{s.t.rowID}
	}
	return "i.item, i.size", "index_items k JOIN items i ON i.table_id = k.table_id AND i.hk = k.thk AND i.rk = k.trk",
		"k.table_id = ? AND k.idx = ?", []any{s.t.rowID, s.ix.Name}
}

// order lists the columns that order a read. An index adds the table key, so items with the
// same index key keep a stable order and a page can resume between them.
func (s source) order(scan bool) []string {
	cols := []string{"k.rk"}
	if scan {
		cols = []string{"k.hk", "k.rk"}
	}
	if s.ix != nil {
		cols = append(cols, "k.thk", "k.trk")
	}
	return cols
}

// position returns the values of the ordering columns for a start key.
func (s source) position(start startKey, scan bool) []any {
	pos := []any{start.rk}
	if scan {
		pos = []any{start.hk, start.rk}
	}
	if s.ix != nil {
		pos = append(pos, start.table.hk, start.table.rk)
	}
	return pos
}

// startKey is a parsed ExclusiveStartKey: the keys being read, and the table key.
type startKey struct {
	hk, rk []byte
	table  itemKey
}

// parseStartKey validates an ExclusiveStartKey. For an index it holds both the table's and
// the index's key attributes.
func (s source) parseStartKey(raw map[string]gen.AttributeValue) (startKey, error) {
	invalid := func(err error) error {
		var e *awserr.Error
		errors.As(err, &e)
		return validation("The provided starting key is invalid: %s", e.Message)
	}
	item, err := attr.NormalizeItem(raw)
	if err != nil {
		return startKey{}, invalid(toValidation(err))
	}
	want := map[string]bool{}
	for _, k := range s.t.keys() {
		want[k.name] = true
	}
	if s.ix != nil {
		for _, k := range s.ix.keys() {
			want[k.name] = true
		}
	}
	for name := range item {
		if !want[name] {
			return startKey{}, invalid(validation("The provided key element does not match the schema"))
		}
	}
	if len(item) != len(want) {
		return startKey{}, invalid(validation("The provided key element does not match the schema"))
	}
	tk, err := s.t.keyOf(item)
	if err != nil {
		return startKey{}, invalid(err)
	}
	if s.ix == nil {
		return startKey{hk: tk.hk, rk: tk.rk, table: tk}, nil
	}
	// The check above means every index key attribute is present, so the item is in the index.
	e, _, err := s.ix.entry(item)
	if err != nil {
		return startKey{}, invalid(err)
	}
	return startKey{hk: e.hk, rk: e.rk, table: tk}, nil
}

// readRequest is what Query and Scan share.
type readRequest struct {
	source
	filter        expr.Cond
	projection    []attr.Path
	limit         int // Zero means no limit.
	count         bool
	allAttributes bool // Select is ALL_ATTRIBUTES, so an index read returns whole items.
	consistent    bool
	consumed      string
}

// visible is what a filter or projection expression sees: the whole item, except through a
// global index, which holds only its projected attributes. A local index fetches the rest
// from the table, as on AWS.
func (r readRequest) visible(item attr.Item) attr.Item {
	if r.ix != nil && r.ix.Global {
		return r.ix.project(r.t, item)
	}
	return item
}

func (r readRequest) result(item attr.Item) attr.Item {
	switch {
	case r.projection != nil:
		return attr.Project(r.visible(item), r.projection)
	case r.ix != nil && !r.allAttributes:
		return r.ix.project(r.t, item)
	}
	return item
}

// lastKey returns LastEvaluatedKey: the table's key attributes, and the index's for an index.
func (r readRequest) lastKey(item attr.Item) attr.Item {
	out := r.t.keyAttributes(item)
	if r.ix != nil {
		for _, k := range r.ix.keys() {
			out[k.name] = item[k.name]
		}
	}
	return out
}

// readOptions validates the options Query and Scan share and parses the filter and projection.
func (s *Service) readOptions(ctx context.Context, in readInput) (readRequest, *expressions, error) {
	if err := checkCapacityMode(in.consumed); err != nil {
		return readRequest{}, nil, err
	}
	t, err := lookup(ctx, s.db, in.tableName)
	if err != nil {
		return readRequest{}, nil, err
	}
	r := readRequest{source: source{t: t}, consistent: in.consistent != nil && *in.consistent, consumed: in.consumed}
	if in.indexName != "" {
		ix, ok := t.findIndex(in.indexName)
		if !ok {
			return readRequest{}, nil, validation("The table does not have the specified index: %s", in.indexName)
		}
		if ix.Global && r.consistent {
			return readRequest{}, nil, validation("Consistent reads are not supported on global secondary indexes")
		}
		r.ix = &ix
	}
	if in.limit != nil {
		if *in.limit < 1 {
			return readRequest{}, nil, validation("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value greater than or equal to 1", *in.limit)
		}
		r.limit = int(*in.limit)
	}
	if err := r.checkSelect(in.selectValue, in.projection != ""); err != nil {
		return readRequest{}, nil, err
	}
	exprs, err := newExpressions(in.names, in.values, in.projection != "" || in.filter != "" || in.keyCondition != "")
	if err != nil {
		return readRequest{}, nil, err
	}
	if r.filter, err = exprs.condition("FilterExpression", in.filter); err != nil {
		return readRequest{}, nil, err
	}
	if r.projection, err = exprs.projection(in.projection); err != nil {
		return readRequest{}, nil, err
	}
	return r, exprs, nil
}

// checkSelect validates Select against the projection and the source.
func (r *readRequest) checkSelect(value string, hasProjection bool) error {
	switch value {
	case "", selectSpecific:
	case selectAll:
		if hasProjection {
			return validation("Cannot specify the ProjectionExpression when choosing to get ALL_ATTRIBUTES")
		}
		if r.ix != nil && r.ix.Global && r.ix.Projection != projectAll {
			return validation("One or more parameter values were invalid: Select type ALL_ATTRIBUTES is not supported for global secondary index %s because its projection type is not ALL", r.ix.Name)
		}
		r.allAttributes = true
	case selectProjected:
		if r.ix == nil {
			return validation("ALL_PROJECTED_ATTRIBUTES can be used only when Querying using an IndexName")
		}
		if hasProjection {
			return validation("Cannot specify the ProjectionExpression when choosing to get ALL_PROJECTED_ATTRIBUTES")
		}
	case selectCount:
		if hasProjection {
			return validation("Cannot specify the ProjectionExpression when choosing to get only the COUNT")
		}
		r.count = true
	default:
		return validation("1 validation error detected: Value '%s' at 'select' failed to satisfy constraint: Member must satisfy enum value set: [SPECIFIC_ATTRIBUTES, COUNT, ALL_ATTRIBUTES, ALL_PROJECTED_ATTRIBUTES]", value)
	}
	return nil
}

// readInput is the part of a Query or Scan request that readOptions reads.
type readInput struct {
	tableName, indexName, selectValue, projection, filter, keyCondition, consumed string
	names                                                                         map[string]string
	values                                                                        map[string]gen.AttributeValue
	limit                                                                         *int32
	consistent                                                                    *bool
}

// page is one page of Query or Scan results.
type page struct {
	items        []map[string]gen.AttributeValue
	count        int32
	scanned      int32
	lastKey      attr.Item
	scannedBytes int
}

// readRows reads rows in order until the limit or the 1 MB page size is reached, filtering and
// projecting each item.
func (s *Service) readRows(ctx context.Context, r readRequest, where string, args []any, order string) (page, error) {
	cols, from, base, baseArgs := r.from()
	rows, err := s.db.QueryContext(ctx, `SELECT `+cols+` FROM `+from+` WHERE `+base+where+` ORDER BY `+order, append(baseArgs, args...)...)
	if err != nil {
		return page{}, err
	}
	defer rows.Close()
	var p page
	for rows.Next() {
		var raw string
		var size int
		if err := rows.Scan(&raw, &size); err != nil {
			return page{}, err
		}
		item := decodeItem(raw)
		p.scanned++
		p.scannedBytes += size
		if holds(r.filter, r.visible(item)) {
			p.count++
			if !r.count {
				p.items = append(p.items, r.result(item))
			}
		}
		if int(p.scanned) == r.limit || p.scannedBytes >= maxPageBytes {
			p.lastKey = r.lastKey(item)
			break
		}
	}
	return p, rows.Err()
}

func (r readRequest) consumedCapacity(p page) *gen.ConsumedCapacity {
	c, _ := capacity(r.consumed, r.t.name, units(p.scannedBytes, false, r.consistent), false) // Already validated.
	return c
}

// orderBy joins ordering columns, each in the given direction.
func orderBy(cols []string, direction string) string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c + " " + direction
	}
	return strings.Join(out, ", ")
}

// after returns a condition that's true past a position in the given direction.
func after(cols []string, op string) string {
	return " AND (" + strings.Join(cols, ", ") + ") " + op + " (" + strings.TrimSuffix(strings.Repeat("?, ", len(cols)), ", ") + ")"
}

// Query reads the items with one partition key, in sort key order, from a table or an index.
func (s *Service) Query(ctx context.Context, in *gen.QueryInput) (*gen.QueryOutput, error) {
	if err := translateLegacy(legacyIn{keyConditions: in.KeyConditions, filter: in.QueryFilter, filterName: "QueryFilter", attributesToGet: in.AttributesToGet, conditionalOperator: in.ConditionalOperator},
		exprOut{keyCondition: &in.KeyConditionExpression, filter: &in.FilterExpression, projection: &in.ProjectionExpression,
			names: &in.ExpressionAttributeNames, values: &in.ExpressionAttributeValues}); err != nil {
		return nil, err
	}
	r, exprs, err := s.readOptions(ctx, readInput{
		tableName: in.TableName, indexName: in.IndexName, selectValue: in.Select, projection: in.ProjectionExpression,
		filter: in.FilterExpression, keyCondition: in.KeyConditionExpression, consumed: in.ReturnConsumedCapacity,
		names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, limit: in.Limit, consistent: in.ConsistentRead,
	})
	if err != nil {
		return nil, err
	}
	if in.KeyConditionExpression == "" {
		return nil, validation("Either the KeyConditions or KeyConditionExpression parameter must be specified in the request.")
	}
	kc, err := expr.ParseKeyCondition(exprs.ctx, in.KeyConditionExpression, r.hash().name, r.rng().name)
	if err != nil {
		return nil, toValidation(err)
	}
	if err := exprs.done(); err != nil {
		return nil, err
	}
	where, args, err := r.keyConditionSQL(kc)
	if err != nil {
		return nil, err
	}
	direction, op := "ASC", ">"
	if in.ScanIndexForward != nil && !*in.ScanIndexForward {
		direction, op = "DESC", "<"
	}
	cols := r.order(false)
	if in.ExclusiveStartKey != nil {
		start, err := r.parseStartKey(in.ExclusiveStartKey)
		if err != nil {
			return nil, err
		}
		if string(start.hk) != string(attr.KeyBytes(kc.Hash)) {
			return nil, validation("The provided starting key is invalid: The provided starting key does not match the range key predicate")
		}
		where += after(cols, op)
		args = append(args, r.position(start, false)...)
	}
	p, err := s.readRows(ctx, r, where, args, orderBy(cols, direction))
	if err != nil {
		return nil, err
	}
	return &gen.QueryOutput{Items: p.items, Count: &p.count, ScannedCount: &p.scanned, LastEvaluatedKey: p.lastKey, ConsumedCapacity: r.consumedCapacity(p)}, nil
}

// keyConditionSQL turns a key condition into a WHERE clause over the encoded keys.
func (s source) keyConditionSQL(kc *expr.KeyCondition) (string, []any, error) {
	mismatch := validation("One or more parameter values were invalid: Condition parameter type does not match schema type")
	if err := checkKeyValue(s.hash(), kc.Hash, maxHashKeySize); err != nil {
		return "", nil, mismatch
	}
	where := " AND k.hk = ?"
	args := []any{attr.KeyBytes(kc.Hash)}
	rc := kc.Range
	if rc == nil {
		return where, args, nil
	}
	for _, v := range []attr.Value{rc.Low, rc.High} {
		if attr.Kind(v) != "" && attr.Kind(v) != s.rng().kind {
			return "", nil, mismatch
		}
	}
	low := attr.KeyBytes(rc.Low)
	switch rc.Op {
	case "BETWEEN":
		return where + " AND k.rk >= ? AND k.rk <= ?", append(args, low, attr.KeyBytes(rc.High)), nil
	case "begins_with":
		// The parser has rejected number operands, and the check above other kinds, so this
		// is a string or binary prefix.
		return where + " AND substr(k.rk, 1, ?) = ?", append(args, len(low), low), nil
	}
	return where + " AND k.rk " + rc.Op + " ?", append(args, low), nil
}

// Scan reads every item in a table or index, or one segment of a parallel scan.
func (s *Service) Scan(ctx context.Context, in *gen.ScanInput) (*gen.ScanOutput, error) {
	if err := translateLegacy(legacyIn{filter: in.ScanFilter, filterName: "ScanFilter", attributesToGet: in.AttributesToGet, conditionalOperator: in.ConditionalOperator},
		exprOut{filter: &in.FilterExpression, projection: &in.ProjectionExpression, names: &in.ExpressionAttributeNames, values: &in.ExpressionAttributeValues}); err != nil {
		return nil, err
	}
	r, exprs, err := s.readOptions(ctx, readInput{
		tableName: in.TableName, indexName: in.IndexName, selectValue: in.Select, projection: in.ProjectionExpression,
		filter: in.FilterExpression, consumed: in.ReturnConsumedCapacity, names: in.ExpressionAttributeNames,
		values: in.ExpressionAttributeValues, limit: in.Limit, consistent: in.ConsistentRead,
	})
	if err != nil {
		return nil, err
	}
	if err := exprs.done(); err != nil {
		return nil, err
	}
	var where string
	var args []any
	switch {
	case in.Segment != nil && in.TotalSegments == nil:
		return nil, validation("The TotalSegments parameter is required but was not present in the request when Segment parameter is present")
	case in.Segment == nil && in.TotalSegments != nil:
		return nil, validation("The Segment parameter is required but was not present in the request when parameter TotalSegments is present")
	case in.Segment != nil:
		total, segment := *in.TotalSegments, *in.Segment
		if total < 1 || total > maxTotalSegments {
			return nil, validation("1 validation error detected: Value '%d' at 'totalSegments' failed to satisfy constraint: Member must have value less than or equal to 1000000 and greater than or equal to 1", total)
		}
		if segment < 0 || segment >= total {
			return nil, validation("The Segment parameter is zero-based and must be less than parameter TotalSegments: Segment: %d is not less than TotalSegments: %d", segment, total)
		}
		where += " AND k.segment % ? = ?"
		args = append(args, total, segment)
	}
	cols := r.order(true)
	if in.ExclusiveStartKey != nil {
		start, err := r.parseStartKey(in.ExclusiveStartKey)
		if err != nil {
			return nil, err
		}
		where += after(cols, ">")
		args = append(args, r.position(start, true)...)
	}
	p, err := s.readRows(ctx, r, where, args, orderBy(cols, "ASC"))
	if err != nil {
		return nil, err
	}
	return &gen.ScanOutput{Items: p.items, Count: &p.count, ScannedCount: &p.scanned, LastEvaluatedKey: p.lastKey, ConsumedCapacity: r.consumedCapacity(p)}, nil
}
