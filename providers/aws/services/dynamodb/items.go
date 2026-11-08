package dynamodb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/fnv"
	"slices"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/expr"
)

func conditionFailed() error {
	return gen.NewConditionalCheckFailedExceptionError("The conditional request failed")
}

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

// save writes an item, replacing any item with the same key.
func save(ctx context.Context, x execer, t table, k itemKey, item attr.Item) error {
	raw, _ := json.Marshal(item) // Attribute values always encode.
	h := fnv.New32a()
	_, _ = h.Write(k.hk)
	_, err := x.ExecContext(ctx, `INSERT OR REPLACE INTO items (table_id, hk, rk, segment, size, item) VALUES (?, ?, ?, ?, ?, ?)`,
		t.rowID, k.hk, k.rk, h.Sum32(), attr.ItemSize(item), string(raw))
	return err
}

func remove(ctx context.Context, x execer, t table, k itemKey) error {
	_, err := x.ExecContext(ctx, `DELETE FROM items WHERE table_id = ? AND hk = ? AND rk = ?`, t.rowID, k.hk, k.rk)
	return err
}

func checkReturnValues(value string, allowed ...string) error {
	if value == "" || slices.Contains(allowed, value) {
		return nil
	}
	return validation("Return values set to invalid value")
}

// checkWriteOptions validates the options every write shares.
func checkWriteOptions(returnValues, onFailure, consumed string, allowed ...string) error {
	if err := checkReturnValues(returnValues, allowed...); err != nil {
		return err
	}
	if onFailure == "ALL_OLD" {
		return awserr.Unsupported("ReturnValuesOnConditionCheckFailure")
	}
	return checkCapacityMode(consumed)
}

// writeContext is what a conditional write needs: the table, its condition and placeholders.
type writeContext struct {
	t     table
	cond  expr.Cond
	exprs *expressions
}

func (s *Service) prepareWrite(ctx context.Context, name, condition string, names map[string]string, values map[string]gen.AttributeValue, hasUpdate bool) (writeContext, error) {
	t, err := lookup(ctx, s.db, name)
	if err != nil {
		return writeContext{}, err
	}
	exprs, err := newExpressions(names, values, condition != "" || hasUpdate)
	if err != nil {
		return writeContext{}, err
	}
	cond, err := exprs.condition("ConditionExpression", condition)
	if err != nil {
		return writeContext{}, err
	}
	return writeContext{t, cond, exprs}, nil
}

// PutItem stores an item, replacing any item with the same key, if the condition holds.
func (s *Service) PutItem(ctx context.Context, in *gen.PutItemInput) (*gen.PutItemOutput, error) {
	if err := legacy(in.Expected != nil || in.ConditionalOperator != ""); err != nil {
		return nil, err
	}
	if err := checkWriteOptions(in.ReturnValues, in.ReturnValuesOnConditionCheckFailure, in.ReturnConsumedCapacity, "NONE", "ALL_OLD"); err != nil {
		return nil, err
	}
	w, err := s.prepareWrite(ctx, in.TableName, in.ConditionExpression, in.ExpressionAttributeNames, in.ExpressionAttributeValues, false)
	if err != nil {
		return nil, err
	}
	if err := w.exprs.done(); err != nil {
		return nil, err
	}
	item, err := attr.NormalizeItem(in.Item)
	if err != nil {
		return nil, toValidation(err)
	}
	k, err := w.t.keyOf(item)
	if err != nil {
		return nil, err
	}
	if attr.ItemSize(item) > attr.MaxItemSize {
		return nil, toValidation(attr.ErrTooLarge)
	}
	var old attr.Item
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if old, err = load(ctx, tx, w.t, k); err != nil {
			return err
		}
		if !holds(w.cond, old) {
			return conditionFailed()
		}
		return save(ctx, tx, w.t, k, item)
	})
	if err != nil {
		return nil, err
	}
	out := &gen.PutItemOutput{}
	if in.ReturnValues == "ALL_OLD" {
		out.Attributes = old
	}
	out.ConsumedCapacity, _ = capacity(in.ReturnConsumedCapacity, w.t.name, units(max(attr.ItemSize(item), attr.ItemSize(old)), true, true), true)
	return out, nil
}

// GetItem returns an item, or nothing if there's no item with the key.
func (s *Service) GetItem(ctx context.Context, in *gen.GetItemInput) (*gen.GetItemOutput, error) {
	if err := legacy(in.AttributesToGet != nil); err != nil {
		return nil, err
	}
	if err := checkCapacityMode(in.ReturnConsumedCapacity); err != nil {
		return nil, err
	}
	t, err := lookup(ctx, s.db, in.TableName)
	if err != nil {
		return nil, err
	}
	exprs, err := newExpressions(in.ExpressionAttributeNames, nil, in.ProjectionExpression != "")
	if err != nil {
		return nil, err
	}
	projection, err := exprs.projection(in.ProjectionExpression)
	if err != nil {
		return nil, err
	}
	if err := exprs.done(); err != nil {
		return nil, err
	}
	_, k, err := t.parseKey(in.Key)
	if err != nil {
		return nil, err
	}
	item, err := load(ctx, s.db, t, k)
	if err != nil {
		return nil, err
	}
	consistent := in.ConsistentRead != nil && *in.ConsistentRead
	out := &gen.GetItemOutput{}
	out.ConsumedCapacity, _ = capacity(in.ReturnConsumedCapacity, t.name, units(attr.ItemSize(item), false, consistent), false)
	if item != nil && projection != nil {
		item = attr.Project(item, projection)
	}
	out.Item = item
	return out, nil
}

// DeleteItem deletes an item, if the condition holds. Deleting a missing item succeeds.
func (s *Service) DeleteItem(ctx context.Context, in *gen.DeleteItemInput) (*gen.DeleteItemOutput, error) {
	if err := legacy(in.Expected != nil || in.ConditionalOperator != ""); err != nil {
		return nil, err
	}
	if err := checkWriteOptions(in.ReturnValues, in.ReturnValuesOnConditionCheckFailure, in.ReturnConsumedCapacity, "NONE", "ALL_OLD"); err != nil {
		return nil, err
	}
	w, err := s.prepareWrite(ctx, in.TableName, in.ConditionExpression, in.ExpressionAttributeNames, in.ExpressionAttributeValues, false)
	if err != nil {
		return nil, err
	}
	if err := w.exprs.done(); err != nil {
		return nil, err
	}
	_, k, err := w.t.parseKey(in.Key)
	if err != nil {
		return nil, err
	}
	var old attr.Item
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if old, err = load(ctx, tx, w.t, k); err != nil {
			return err
		}
		if !holds(w.cond, old) {
			return conditionFailed()
		}
		return remove(ctx, tx, w.t, k)
	})
	if err != nil {
		return nil, err
	}
	out := &gen.DeleteItemOutput{}
	if in.ReturnValues == "ALL_OLD" {
		out.Attributes = old
	}
	out.ConsumedCapacity, _ = capacity(in.ReturnConsumedCapacity, w.t.name, units(attr.ItemSize(old), true, true), true)
	return out, nil
}

// UpdateItem changes an item, creating it if it doesn't exist, if the condition holds.
func (s *Service) UpdateItem(ctx context.Context, in *gen.UpdateItemInput) (*gen.UpdateItemOutput, error) {
	if err := legacy(in.Expected != nil || in.ConditionalOperator != "" || in.AttributeUpdates != nil); err != nil {
		return nil, err
	}
	if err := checkWriteOptions(in.ReturnValues, in.ReturnValuesOnConditionCheckFailure, in.ReturnConsumedCapacity,
		"NONE", "ALL_OLD", "UPDATED_OLD", "ALL_NEW", "UPDATED_NEW"); err != nil {
		return nil, err
	}
	w, err := s.prepareWrite(ctx, in.TableName, in.ConditionExpression, in.ExpressionAttributeNames, in.ExpressionAttributeValues, in.UpdateExpression != "")
	if err != nil {
		return nil, err
	}
	update := &expr.Update{}
	if in.UpdateExpression != "" {
		if update, err = expr.ParseUpdate(w.exprs.ctx, in.UpdateExpression); err != nil {
			return nil, toValidation(err)
		}
	}
	if err := w.exprs.done(); err != nil {
		return nil, err
	}
	keyAttrs, k, err := w.t.parseKey(in.Key)
	if err != nil {
		return nil, err
	}
	paths := update.Paths()
	for _, p := range paths {
		for _, kk := range w.t.keys() {
			if p[0].Name == kk.name {
				return nil, validation("One or more parameter values were invalid: Cannot update attribute %s. This attribute is part of the key", kk.name)
			}
		}
	}
	var old, item attr.Item
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if old, err = load(ctx, tx, w.t, k); err != nil {
			return err
		}
		if !holds(w.cond, old) {
			return conditionFailed()
		}
		item = attr.Item{}
		for name, v := range keyAttrs {
			item[name] = v
		}
		if old != nil {
			item = decodeItem(mustEncode(old)) // A copy, so old stays as it was.
		}
		if err := update.Apply(item); err != nil {
			return toValidation(err)
		}
		if attr.ItemSize(item) > attr.MaxItemSize {
			return toValidation(attr.ErrTooLarge)
		}
		return save(ctx, tx, w.t, k, item)
	})
	if err != nil {
		return nil, err
	}
	out := &gen.UpdateItemOutput{}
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
	out.ConsumedCapacity, _ = capacity(in.ReturnConsumedCapacity, w.t.name, units(max(attr.ItemSize(item), attr.ItemSize(old)), true, true), true)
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
