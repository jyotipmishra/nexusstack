package dynamodb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/expr"
)

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// load reads an item. A missing item is returned as nil.
func load(ctx context.Context, q querier, t table, k itemKey) (attr.Item, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT item FROM items WHERE table_id = ? AND hk = ? AND rk = ?`, t.rowID, k.hk, k.rk).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeItem(raw), nil
}

// decodeItem reads a stored item. Items are stored by this package as valid JSON.
func decodeItem(raw string) attr.Item {
	var item attr.Item
	_ = json.Unmarshal([]byte(raw), &item)
	return item
}

// save writes an item, replacing any item with the same key, and its index entries, which
// indexEntries has computed and checked.
func save(ctx context.Context, x execer, t table, k itemKey, item attr.Item, entries []entry) error {
	raw, _ := json.Marshal(item) // Attribute values always encode.
	_, err := x.ExecContext(ctx, `INSERT OR REPLACE INTO items (table_id, hk, rk, segment, size, item, expires) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.rowID, k.hk, k.rk, segmentOf(k.hk), attr.ItemSize(item), string(raw), expiresAt(t.ttl, item))
	if err != nil {
		return err
	}
	return writeEntries(ctx, x, t, k, entries)
}

func remove(ctx context.Context, x execer, t table, k itemKey) error {
	_, err := x.ExecContext(ctx, `DELETE FROM items WHERE table_id = ? AND hk = ? AND rk = ?`, t.rowID, k.hk, k.rk)
	if err != nil {
		return err
	}
	return deleteEntries(ctx, x, t, k)
}

func checkReturnValues(value string, allowed ...string) error {
	if value == "" || slices.Contains(allowed, value) {
		return nil
	}
	return validation("Return values set to invalid value")
}

// checkOnFailure validates ReturnValuesOnConditionCheckFailure.
func checkOnFailure(value string) error {
	if value == "" || value == "NONE" || value == "ALL_OLD" {
		return nil
	}
	return validation("1 validation error detected: Value '%s' at 'returnValuesOnConditionCheckFailure' failed to satisfy constraint: Member must satisfy enum value set: [ALL_OLD, NONE]", value)
}

// checkWriteOptions validates the options every single-item write shares.
func checkWriteOptions(returnValues, onFailure, consumed string, allowed ...string) error {
	if err := checkReturnValues(returnValues, allowed...); err != nil {
		return err
	}
	if err := checkOnFailure(onFailure); err != nil {
		return err
	}
	return checkCapacityMode(consumed)
}

const (
	actionPut    = "Put"
	actionDelete = "Delete"
	actionUpdate = "Update"
	actionCheck  = "ConditionCheck"
)

// writeSpec is one write as a request describes it.
type writeSpec struct {
	kind, table, condition, update string
	names                          map[string]string
	values                         map[string]gen.AttributeValue
	item, key                      map[string]gen.AttributeValue
	onFailure                      string
}

// writeAction is a validated write, ready to run in a transaction.
type writeAction struct {
	kind      string
	t         table
	key       itemKey
	keyAttrs  attr.Item
	cond      expr.Cond
	item      attr.Item    // For a put.
	entries   []entry      // For a put.
	update    *expr.Update // For an update.
	onFailure string
}

// prepare validates a write without touching the data.
func (s *Service) prepare(ctx context.Context, spec writeSpec) (*writeAction, error) {
	t, err := lookup(ctx, s.db, spec.table)
	if err != nil {
		return nil, err
	}
	exprs, err := newExpressions(spec.names, spec.values, spec.condition != "" || spec.update != "")
	if err != nil {
		return nil, err
	}
	a := &writeAction{kind: spec.kind, t: t, onFailure: spec.onFailure, update: &expr.Update{}}
	if a.cond, err = exprs.condition("ConditionExpression", spec.condition); err != nil {
		return nil, err
	}
	if spec.update != "" {
		if a.update, err = expr.ParseUpdate(exprs.ctx, spec.update); err != nil {
			return nil, toValidation(err)
		}
	}
	if err := exprs.done(); err != nil {
		return nil, err
	}
	if spec.kind == actionPut {
		return a, a.preparePut(spec.item)
	}
	if a.keyAttrs, a.key, err = t.parseKey(spec.key); err != nil {
		return nil, err
	}
	for _, p := range a.update.Paths() {
		for _, k := range t.keys() {
			if p[0].Name == k.name {
				return nil, validation("One or more parameter values were invalid: Cannot update attribute %s. This attribute is part of the key", k.name)
			}
		}
	}
	return a, nil
}

func (a *writeAction) preparePut(raw map[string]gen.AttributeValue) error {
	item, err := attr.NormalizeItem(raw)
	if err != nil {
		return toValidation(err)
	}
	if a.key, err = a.t.keyOf(item); err != nil {
		return err
	}
	if attr.ItemSize(item) > attr.MaxItemSize {
		return toValidation(attr.ErrTooLarge)
	}
	a.item = item
	a.entries, err = indexEntries(a.t, item)
	return err
}

// check reads the current item and evaluates the condition.
func (a *writeAction) check(ctx context.Context, q querier) (old attr.Item, ok bool, err error) {
	old, err = load(ctx, q, a.t, a.key)
	if err != nil {
		return nil, false, err
	}
	return old, holds(a.cond, old), nil
}

// conditionFailed is the error for a failed condition, with the item when the request asked
// for it.
func (a *writeAction) conditionFailed(old attr.Item) error {
	err := gen.NewConditionalCheckFailedExceptionError("The conditional request failed")
	if a.onFailure == "ALL_OLD" && old != nil {
		err.Fields = map[string]any{"Item": old}
	}
	return err
}

// write applies the change to the item the check read, records it in the table's stream,
// copies it to the table's replicas, and returns the item as it now is.
func (a *writeAction) write(ctx context.Context, tx *sql.Tx, old attr.Item, now time.Time) (attr.Item, error) {
	item, err := a.change(ctx, tx, old)
	if err != nil || a.kind == actionCheck {
		return item, err
	}
	if err := recordHistory(ctx, tx, a.t, a.key, item, now); err != nil {
		return nil, err
	}
	if err := recordChange(ctx, tx, a.t, old, item, now, false); err != nil {
		return nil, err
	}
	return item, replicate(ctx, tx, a.t, a.key, old, item, now)
}

func (a *writeAction) change(ctx context.Context, x execer, old attr.Item) (attr.Item, error) {
	switch a.kind {
	case actionPut:
		return a.item, save(ctx, x, a.t, a.key, a.item, a.entries)
	case actionDelete:
		return nil, remove(ctx, x, a.t, a.key)
	case actionCheck:
		return old, nil
	}
	item := attr.Item{}
	for name, v := range a.keyAttrs {
		item[name] = v
	}
	if old != nil {
		item = decodeItem(mustEncode(old)) // A copy, so old stays as it was.
	}
	if err := a.update.Apply(item); err != nil {
		return nil, toValidation(err)
	}
	if attr.ItemSize(item) > attr.MaxItemSize {
		return nil, toValidation(attr.ErrTooLarge)
	}
	entries, err := indexEntries(a.t, item)
	if err != nil {
		return nil, err
	}
	return item, save(ctx, x, a.t, a.key, item, entries)
}

// run checks and applies one write in its own transaction.
func (s *Service) run(ctx context.Context, a *writeAction) (old, item attr.Item, err error) {
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var ok bool
		if old, ok, err = a.check(ctx, tx); err != nil {
			return err
		}
		if !ok {
			return a.conditionFailed(old)
		}
		item, err = a.write(ctx, tx, old, s.clock.Now())
		return err
	})
	return old, item, err
}

// writeUnits returns the capacity a write consumed: the larger of the old and new item.
func writeUnits(old, item attr.Item) float64 {
	return units(max(attr.ItemSize(item), attr.ItemSize(old)), true, true)
}

// PutItem stores an item, replacing any item with the same key, if the condition holds.
func (s *Service) PutItem(ctx context.Context, in *gen.PutItemInput) (*gen.PutItemOutput, error) {
	if err := translateLegacy(legacyIn{expected: in.Expected, conditionalOperator: in.ConditionalOperator},
		exprOut{condition: &in.ConditionExpression, names: &in.ExpressionAttributeNames, values: &in.ExpressionAttributeValues}); err != nil {
		return nil, err
	}
	if err := checkWriteOptions(in.ReturnValues, in.ReturnValuesOnConditionCheckFailure, in.ReturnConsumedCapacity, "NONE", "ALL_OLD"); err != nil {
		return nil, err
	}
	a, err := s.prepare(ctx, writeSpec{kind: actionPut, table: in.TableName, condition: in.ConditionExpression,
		names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, item: in.Item, onFailure: in.ReturnValuesOnConditionCheckFailure})
	if err != nil {
		return nil, err
	}
	old, item, err := s.run(ctx, a)
	if err != nil {
		return nil, err
	}
	out := &gen.PutItemOutput{}
	if in.ReturnValues == "ALL_OLD" {
		out.Attributes = old
	}
	out.ConsumedCapacity, _ = capacity(in.ReturnConsumedCapacity, a.t.name, writeUnits(old, item), true)
	return out, nil
}

// GetItem returns an item, or nothing if there's no item with the key.
func (s *Service) GetItem(ctx context.Context, in *gen.GetItemInput) (*gen.GetItemOutput, error) {
	if err := translateLegacy(legacyIn{attributesToGet: in.AttributesToGet}, exprOut{projection: &in.ProjectionExpression, names: &in.ExpressionAttributeNames}); err != nil {
		return nil, err
	}
	if err := checkCapacityMode(in.ReturnConsumedCapacity); err != nil {
		return nil, err
	}
	g, err := s.prepareGet(ctx, in.TableName, in.Key, in.ProjectionExpression, in.ExpressionAttributeNames)
	if err != nil {
		return nil, err
	}
	item, err := g.read(ctx, s.db)
	if err != nil {
		return nil, err
	}
	consistent := in.ConsistentRead != nil && *in.ConsistentRead
	out := &gen.GetItemOutput{Item: item}
	out.ConsumedCapacity, _ = capacity(in.ReturnConsumedCapacity, g.t.name, units(g.size, false, consistent), false)
	return out, nil
}

// getAction is a validated read of one item.
type getAction struct {
	t          table
	key        itemKey
	projection []attr.Path
	size       int // The size of the item read, for consumed capacity.
}

func (s *Service) prepareGet(ctx context.Context, tableName string, key map[string]gen.AttributeValue, projection string, names map[string]string) (*getAction, error) {
	t, err := lookup(ctx, s.db, tableName)
	if err != nil {
		return nil, err
	}
	exprs, err := newExpressions(names, nil, projection != "")
	if err != nil {
		return nil, err
	}
	g := &getAction{t: t}
	if g.projection, err = exprs.projection(projection); err != nil {
		return nil, err
	}
	if err := exprs.done(); err != nil {
		return nil, err
	}
	_, g.key, err = t.parseKey(key)
	return g, err
}

// read returns the item, projected, or nil if it doesn't exist.
func (g *getAction) read(ctx context.Context, q querier) (attr.Item, error) {
	item, err := load(ctx, q, g.t, g.key)
	if err != nil {
		return nil, err
	}
	g.size = attr.ItemSize(item)
	if item != nil && g.projection != nil {
		item = attr.Project(item, g.projection)
	}
	return item, nil
}

// DeleteItem deletes an item, if the condition holds. Deleting a missing item succeeds.
func (s *Service) DeleteItem(ctx context.Context, in *gen.DeleteItemInput) (*gen.DeleteItemOutput, error) {
	if err := translateLegacy(legacyIn{expected: in.Expected, conditionalOperator: in.ConditionalOperator},
		exprOut{condition: &in.ConditionExpression, names: &in.ExpressionAttributeNames, values: &in.ExpressionAttributeValues}); err != nil {
		return nil, err
	}
	if err := checkWriteOptions(in.ReturnValues, in.ReturnValuesOnConditionCheckFailure, in.ReturnConsumedCapacity, "NONE", "ALL_OLD"); err != nil {
		return nil, err
	}
	a, err := s.prepare(ctx, writeSpec{kind: actionDelete, table: in.TableName, condition: in.ConditionExpression,
		names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, key: in.Key, onFailure: in.ReturnValuesOnConditionCheckFailure})
	if err != nil {
		return nil, err
	}
	old, _, err := s.run(ctx, a)
	if err != nil {
		return nil, err
	}
	out := &gen.DeleteItemOutput{}
	if in.ReturnValues == "ALL_OLD" {
		out.Attributes = old
	}
	out.ConsumedCapacity, _ = capacity(in.ReturnConsumedCapacity, a.t.name, writeUnits(old, nil), true)
	return out, nil
}

// UpdateItem changes an item, creating it if it doesn't exist, if the condition holds.
func (s *Service) UpdateItem(ctx context.Context, in *gen.UpdateItemInput) (*gen.UpdateItemOutput, error) {
	if err := translateLegacy(legacyIn{expected: in.Expected, conditionalOperator: in.ConditionalOperator, attributeUpdates: in.AttributeUpdates},
		exprOut{condition: &in.ConditionExpression, update: &in.UpdateExpression, names: &in.ExpressionAttributeNames, values: &in.ExpressionAttributeValues}); err != nil {
		return nil, err
	}
	if err := checkWriteOptions(in.ReturnValues, in.ReturnValuesOnConditionCheckFailure, in.ReturnConsumedCapacity,
		"NONE", "ALL_OLD", "UPDATED_OLD", "ALL_NEW", "UPDATED_NEW"); err != nil {
		return nil, err
	}
	a, err := s.prepare(ctx, writeSpec{kind: actionUpdate, table: in.TableName, condition: in.ConditionExpression, update: in.UpdateExpression,
		names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, key: in.Key, onFailure: in.ReturnValuesOnConditionCheckFailure})
	if err != nil {
		return nil, err
	}
	old, item, err := s.run(ctx, a)
	if err != nil {
		return nil, err
	}
	out := &gen.UpdateItemOutput{}
	paths := a.update.Paths()
	switch in.ReturnValues {
	case "ALL_OLD":
		out.Attributes = old
	case "ALL_NEW":
		out.Attributes = item
	case "UPDATED_OLD":
		out.Attributes = nonEmpty(attr.Project(old, paths))
	case "UPDATED_NEW":
		out.Attributes = nonEmpty(attr.Project(item, paths))
	}
	out.ConsumedCapacity, _ = capacity(in.ReturnConsumedCapacity, a.t.name, writeUnits(old, item), true)
	return out, nil
}

func mustEncode(item attr.Item) string {
	raw, _ := json.Marshal(item) // Attribute values always encode.
	return string(raw)
}

// nonEmpty returns nil for an empty item, so Attributes is left out of the response.
func nonEmpty(item attr.Item) attr.Item {
	if len(item) == 0 {
		return nil
	}
	return item
}
