package dynamodb

import (
	"context"
	"database/sql"
	"errors"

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
	selectSpecific   = "SPECIFIC_ATTRIBUTES"
)

// readRequest is what Query and Scan share.
type readRequest struct {
	t          table
	filter     expr.Cond
	projection []attr.Path
	limit      int // Zero means no limit.
	count      bool
	consistent bool
	consumed   string
}

// readOptions validates the options Query and Scan share and parses the filter and projection.
func (s *Service) readOptions(ctx context.Context, in readInput) (readRequest, *expressions, error) {
	if err := legacy(in.attributesToGet != nil || in.conditionalOperator != "" || in.legacyFilter); err != nil {
		return readRequest{}, nil, err
	}
	if err := checkCapacityMode(in.consumed); err != nil {
		return readRequest{}, nil, err
	}
	t, err := lookup(ctx, s.db, in.tableName)
	if err != nil {
		return readRequest{}, nil, err
	}
	if in.indexName != "" {
		return readRequest{}, nil, validation("The table does not have the specified index: %s", in.indexName)
	}
	r := readRequest{t: t, consistent: in.consistent != nil && *in.consistent, consumed: in.consumed}
	if in.limit != nil {
		if *in.limit < 1 {
			return readRequest{}, nil, validation("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value greater than or equal to 1", *in.limit)
		}
		r.limit = int(*in.limit)
	}
	switch in.selectValue {
	case "", selectAll, selectSpecific:
	case selectCount:
		if in.projection != "" {
			return readRequest{}, nil, validation("Cannot specify the ProjectionExpression when choosing to get only the COUNT")
		}
		r.count = true
	case "ALL_PROJECTED_ATTRIBUTES":
		return readRequest{}, nil, validation("ALL_PROJECTED_ATTRIBUTES can be used only when Querying using an IndexName")
	default:
		return readRequest{}, nil, validation("1 validation error detected: Value '%s' at 'select' failed to satisfy constraint: Member must satisfy enum value set: [SPECIFIC_ATTRIBUTES, COUNT, ALL_ATTRIBUTES, ALL_PROJECTED_ATTRIBUTES]", in.selectValue)
	}
	if in.selectValue == selectAll && in.projection != "" {
		return readRequest{}, nil, validation("Cannot specify the ProjectionExpression when choosing to get ALL_ATTRIBUTES")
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

// readInput is the part of a Query or Scan request that readOptions reads.
type readInput struct {
	tableName, indexName, selectValue, projection, filter, keyCondition, consumed string
	names                                                                         map[string]string
	values                                                                        map[string]gen.AttributeValue
	limit                                                                         *int32
	consistent                                                                    *bool
	attributesToGet                                                               []string
	conditionalOperator                                                           string
	legacyFilter                                                                  bool
}

// page is one page of Query or Scan results.
type page struct {
	items        []map[string]gen.AttributeValue
	count        int32
	scanned      int32
	lastKey      attr.Item
	scannedBytes int
}

// readPage reads rows in order until the limit or the 1 MB page size is reached, filtering
// and projecting each item.
func (r readRequest) readPage(rows *sql.Rows) (page, error) {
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
		if holds(r.filter, item) {
			p.count++
			if !r.count {
				if r.projection != nil {
					p.items = append(p.items, attr.Project(item, r.projection))
				} else {
					p.items = append(p.items, item)
				}
			}
		}
		if int(p.scanned) == r.limit || p.scannedBytes >= maxPageBytes {
			p.lastKey = r.t.keyAttributes(item)
			break
		}
	}
	return p, rows.Err()
}

func (r readRequest) consumedCapacity(p page) *gen.ConsumedCapacity {
	c, _ := capacity(r.consumed, r.t.name, units(p.scannedBytes, false, r.consistent), false) // Already validated.
	return c
}

// Query reads the items with one partition key, in sort key order.
func (s *Service) Query(ctx context.Context, in *gen.QueryInput) (*gen.QueryOutput, error) {
	r, exprs, err := s.readOptions(ctx, readInput{
		tableName: in.TableName, indexName: in.IndexName, selectValue: in.Select, projection: in.ProjectionExpression,
		filter: in.FilterExpression, keyCondition: in.KeyConditionExpression, consumed: in.ReturnConsumedCapacity,
		names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, limit: in.Limit, consistent: in.ConsistentRead,
		attributesToGet: in.AttributesToGet, conditionalOperator: in.ConditionalOperator, legacyFilter: in.KeyConditions != nil || in.QueryFilter != nil,
	})
	if err != nil {
		return nil, err
	}
	if in.KeyConditionExpression == "" {
		return nil, validation("Either the KeyConditions or KeyConditionExpression parameter must be specified in the request.")
	}
	kc, err := expr.ParseKeyCondition(exprs.ctx, in.KeyConditionExpression, r.t.hash.name, r.t.rng.name)
	if err != nil {
		return nil, toValidation(err)
	}
	if err := exprs.done(); err != nil {
		return nil, err
	}
	where, args, err := r.t.keyConditionSQL(kc)
	if err != nil {
		return nil, err
	}
	forward := in.ScanIndexForward == nil || *in.ScanIndexForward
	if in.ExclusiveStartKey != nil {
		_, start, err := r.t.parseStartKey(in.ExclusiveStartKey)
		if err != nil {
			return nil, err
		}
		if string(start.hk) != string(attr.KeyBytes(kc.Hash)) {
			return nil, validation("The provided starting key is invalid: The provided starting key does not match the range key predicate")
		}
		op := ">"
		if !forward {
			op = "<"
		}
		where += " AND rk " + op + " ?"
		args = append(args, start.rk)
	}
	order := "ASC"
	if !forward {
		order = "DESC"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT item, size FROM items WHERE `+where+` ORDER BY rk `+order, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	p, err := r.readPage(rows)
	if err != nil {
		return nil, err
	}
	return &gen.QueryOutput{Items: p.items, Count: &p.count, ScannedCount: &p.scanned, LastEvaluatedKey: p.lastKey, ConsumedCapacity: r.consumedCapacity(p)}, nil
}

// keyConditionSQL turns a key condition into a WHERE clause over the encoded keys.
func (t table) keyConditionSQL(kc *expr.KeyCondition) (string, []any, error) {
	if err := checkKeyValue(t.hash, kc.Hash, maxHashKeySize); err != nil {
		return "", nil, validation("One or more parameter values were invalid: Condition parameter type does not match schema type")
	}
	where := "table_id = ? AND hk = ?"
	args := []any{t.rowID, attr.KeyBytes(kc.Hash)}
	rc := kc.Range
	if rc == nil {
		return where, args, nil
	}
	for _, v := range []attr.Value{rc.Low, rc.High} {
		if attr.Kind(v) != "" && attr.Kind(v) != t.rng.kind {
			return "", nil, validation("One or more parameter values were invalid: Condition parameter type does not match schema type")
		}
	}
	low := attr.KeyBytes(rc.Low)
	switch rc.Op {
	case "BETWEEN":
		return where + " AND rk >= ? AND rk <= ?", append(args, low, attr.KeyBytes(rc.High)), nil
	case "begins_with":
		// The parser has rejected number operands, and the check above other kinds, so this
		// is a string or binary prefix.
		return where + " AND substr(rk, 1, ?) = ?", append(args, len(low), low), nil
	}
	return where + " AND rk " + rc.Op + " ?", append(args, low), nil
}

// parseStartKey validates an ExclusiveStartKey.
func (t table) parseStartKey(raw map[string]gen.AttributeValue) (attr.Item, itemKey, error) {
	item, k, err := t.parseKey(raw)
	var e *awserr.Error
	if errors.As(err, &e) {
		return nil, itemKey{}, validation("The provided starting key is invalid: %s", e.Message)
	}
	return item, k, nil
}

// Scan reads every item in the table, or one segment of a parallel scan.
func (s *Service) Scan(ctx context.Context, in *gen.ScanInput) (*gen.ScanOutput, error) {
	r, exprs, err := s.readOptions(ctx, readInput{
		tableName: in.TableName, indexName: in.IndexName, selectValue: in.Select, projection: in.ProjectionExpression,
		filter: in.FilterExpression, consumed: in.ReturnConsumedCapacity, names: in.ExpressionAttributeNames,
		values: in.ExpressionAttributeValues, limit: in.Limit, consistent: in.ConsistentRead,
		attributesToGet: in.AttributesToGet, conditionalOperator: in.ConditionalOperator, legacyFilter: in.ScanFilter != nil,
	})
	if err != nil {
		return nil, err
	}
	if err := exprs.done(); err != nil {
		return nil, err
	}
	where := "table_id = ?"
	args := []any{r.t.rowID}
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
		where += " AND segment % ? = ?"
		args = append(args, total, segment)
	}
	if in.ExclusiveStartKey != nil {
		_, start, err := r.t.parseStartKey(in.ExclusiveStartKey)
		if err != nil {
			return nil, err
		}
		where += " AND (hk > ? OR (hk = ? AND rk > ?))"
		args = append(args, start.hk, start.hk, start.rk)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT item, size FROM items WHERE `+where+` ORDER BY hk, rk`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	p, err := r.readPage(rows)
	if err != nil {
		return nil, err
	}
	return &gen.ScanOutput{Items: p.items, Count: &p.count, ScannedCount: &p.scanned, LastEvaluatedKey: p.lastKey, ConsumedCapacity: r.consumedCapacity(p)}, nil
}
