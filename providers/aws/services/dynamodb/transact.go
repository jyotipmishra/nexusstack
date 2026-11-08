package dynamodb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

const (
	maxTransactItems = 100
	tokenLifetime    = 10 * time.Minute
)

// checkTransactSize validates the number of items in a transaction.
func checkTransactSize(n int) error {
	if n < 1 || n > maxTransactItems {
		return validation("1 validation error detected: Value at 'transactItems' failed to satisfy constraint: Member must have length less than or equal to 100 and greater than or equal to 1")
	}
	return nil
}

var errOneItemTwice = validation("Transaction request cannot include multiple operations on one item")

// transactSpec turns one transaction item into a write spec.
func transactSpec(item gen.TransactWriteItem) (writeSpec, error) {
	var specs []writeSpec
	if c := item.ConditionCheck; c != nil {
		specs = append(specs, writeSpec{kind: actionCheck, table: c.TableName, condition: c.ConditionExpression, names: c.ExpressionAttributeNames, values: c.ExpressionAttributeValues, key: c.Key, onFailure: c.ReturnValuesOnConditionCheckFailure})
	}
	if p := item.Put; p != nil {
		specs = append(specs, writeSpec{kind: actionPut, table: p.TableName, condition: p.ConditionExpression, names: p.ExpressionAttributeNames, values: p.ExpressionAttributeValues, item: p.Item, onFailure: p.ReturnValuesOnConditionCheckFailure})
	}
	if d := item.Delete; d != nil {
		specs = append(specs, writeSpec{kind: actionDelete, table: d.TableName, condition: d.ConditionExpression, names: d.ExpressionAttributeNames, values: d.ExpressionAttributeValues, key: d.Key, onFailure: d.ReturnValuesOnConditionCheckFailure})
	}
	if u := item.Update; u != nil {
		specs = append(specs, writeSpec{kind: actionUpdate, table: u.TableName, condition: u.ConditionExpression, update: u.UpdateExpression, names: u.ExpressionAttributeNames, values: u.ExpressionAttributeValues, key: u.Key, onFailure: u.ReturnValuesOnConditionCheckFailure})
	}
	if len(specs) != 1 {
		return writeSpec{}, validation("TransactItems can only contain one of Check, Put, Update or Delete")
	}
	return specs[0], nil
}

// cancelled is the error for a transaction that didn't run, with a reason for each item.
func cancelled(reasons []gen.CancellationReason) error {
	codes := make([]string, len(reasons))
	for i, r := range reasons {
		codes[i] = r.Code
	}
	err := gen.NewTransactionCanceledExceptionError("Transaction cancelled, please refer cancellation reasons for specific reasons [" + strings.Join(codes, ", ") + "]")
	err.Fields = map[string]any{"CancellationReasons": reasons}
	return err
}

// TransactWriteItems applies up to 100 writes and condition checks across tables, all or
// none. If any condition fails, nothing changes and every item gets a cancellation reason.
func (s *Service) TransactWriteItems(ctx context.Context, in *gen.TransactWriteItemsInput) (*gen.TransactWriteItemsOutput, error) {
	if err := checkCapacityMode(in.ReturnConsumedCapacity); err != nil {
		return nil, err
	}
	if err := checkTransactSize(len(in.TransactItems)); err != nil {
		return nil, err
	}
	var actions []*writeAction
	for _, item := range in.TransactItems {
		spec, err := transactSpec(item)
		if err != nil {
			return nil, err
		}
		if err := checkOnFailure(spec.onFailure); err != nil {
			return nil, err
		}
		if spec.kind == actionCheck && spec.condition == "" {
			return nil, validation("The ConditionExpression of a ConditionCheck must be specified")
		}
		a, err := s.prepare(ctx, spec)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(actions, func(b *writeAction) bool { return sameItem(a.t, a.key, b.t, b.key) }) {
			return nil, errOneItemTwice
		}
		actions = append(actions, a)
	}
	used, err := s.commit(ctx, in.ClientRequestToken, in.TransactItems, actions)
	if err != nil {
		return nil, err
	}
	return &gen.TransactWriteItemsOutput{ConsumedCapacity: used.report(in.ReturnConsumedCapacity, true)}, nil
}

// commit runs write actions as one transaction: every condition is checked before anything
// is written. A token makes a retry of the same request a no-op.
func (s *Service) commit(ctx context.Context, token string, request any, actions []*writeAction) (usage, error) {
	used := usage{}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if token != "" {
			repeat, err := s.claimToken(ctx, tx, token, request)
			if err != nil || repeat {
				return err
			}
		}
		olds, err := checkAll(ctx, tx, actions)
		if err != nil {
			return err
		}
		for i, a := range actions {
			item, err := a.write(ctx, tx, olds[i], s.clock.Now())
			var e *awserr.Error
			if errors.As(err, &e) && strings.HasSuffix(e.Type, "ValidationException") {
				reasons := make([]gen.CancellationReason, len(actions))
				for j := range reasons {
					reasons[j].Code = "None"
				}
				reasons[i] = gen.CancellationReason{Code: "ValidationError", Message: e.Message}
				return cancelled(reasons)
			}
			if err != nil {
				return err
			}
			used[a.t.name] += 2 * writeUnits(olds[i], item) // Transactional writes cost twice as much.
		}
		return nil
	})
	return used, err
}

// checkAll evaluates every condition before anything is written.
func checkAll(ctx context.Context, tx *sql.Tx, actions []*writeAction) ([]attr.Item, error) {
	olds := make([]attr.Item, len(actions))
	reasons := make([]gen.CancellationReason, len(actions))
	failed := false
	for i, a := range actions {
		old, ok, err := a.check(ctx, tx)
		if err != nil {
			return nil, err
		}
		olds[i], reasons[i].Code = old, "None"
		if !ok {
			failed = true
			reasons[i] = gen.CancellationReason{Code: "ConditionalCheckFailed", Message: "The conditional request failed"}
			if a.onFailure == "ALL_OLD" {
				reasons[i].Item = old
			}
		}
	}
	if failed {
		return nil, cancelled(reasons)
	}
	return olds, nil
}

// claimToken records a request token. A token seen in the last 10 minutes with the same
// request means a retry, which succeeds without writing again; with a different request it's
// an error.
func (s *Service) claimToken(ctx context.Context, tx *sql.Tx, token string, request any) (bool, error) {
	raw, _ := json.Marshal(request) // Generated types always encode.
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	account, region := scope(ctx)
	now := s.clock.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `DELETE FROM transaction_tokens WHERE created_at <= ?`, now-tokenLifetime.Milliseconds()); err != nil {
		return false, err
	}
	var seen string
	err := tx.QueryRowContext(ctx, `SELECT request FROM transaction_tokens WHERE account = ? AND region = ? AND token = ?`, account, region, token).Scan(&seen)
	switch {
	case err == nil && seen == digest:
		return true, nil
	case err == nil:
		return false, gen.NewIdempotentParameterMismatchExceptionError("The request uses the same client token as a previous, but non-identical request.")
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO transaction_tokens (account, region, token, request, created_at) VALUES (?, ?, ?, ?, ?)`, account, region, token, digest, now)
	return false, err
}

// TransactGetItems reads up to 100 items across tables at one point in time.
func (s *Service) TransactGetItems(ctx context.Context, in *gen.TransactGetItemsInput) (*gen.TransactGetItemsOutput, error) {
	if err := checkCapacityMode(in.ReturnConsumedCapacity); err != nil {
		return nil, err
	}
	if err := checkTransactSize(len(in.TransactItems)); err != nil {
		return nil, err
	}
	var gets []*getAction
	for _, item := range in.TransactItems {
		if item.Get == nil {
			return nil, validation("1 validation error detected: Value null at 'transactItems.member.get' failed to satisfy constraint: Member must not be null")
		}
		g, err := s.prepareGet(ctx, item.Get.TableName, item.Get.Key, item.Get.ProjectionExpression, item.Get.ExpressionAttributeNames)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(gets, func(o *getAction) bool { return sameItem(g.t, g.key, o.t, o.key) }) {
			return nil, errOneItemTwice
		}
		gets = append(gets, g)
	}
	out := &gen.TransactGetItemsOutput{Responses: make([]gen.ItemResponse, len(gets))}
	used := usage{}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		for i, g := range gets {
			item, err := g.read(ctx, tx)
			if err != nil {
				return err
			}
			out.Responses[i].Item = item
			used[g.t.name] += 2 * units(g.size, false, true) // Transactional reads cost twice a consistent read.
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out.ConsumedCapacity = used.report(in.ReturnConsumedCapacity, false)
	return out, nil
}
