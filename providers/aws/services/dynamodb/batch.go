package dynamodb

import (
	"context"
	"database/sql"
	"maps"
	"slices"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

const (
	maxBatchWrite = 25
	maxBatchGet   = 100
)

// usage adds up consumed capacity by table, for operations that touch several.
type usage map[string]float64

func (u usage) report(mode string, write bool) []gen.ConsumedCapacity {
	if mode == "" || mode == "NONE" {
		return nil
	}
	var out []gen.ConsumedCapacity
	for _, name := range slices.Sorted(maps.Keys(u)) {
		c, _ := capacity(mode, name, u[name], write) // Callers validate the mode first.
		out = append(out, *c)
	}
	return out
}

// sameItem reports whether two actions address the same item.
func sameItem(t1 table, k1 itemKey, t2 table, k2 itemKey) bool {
	return t1.rowID == t2.rowID && string(k1.hk) == string(k2.hk) && string(k1.rk) == string(k2.rk)
}

// BatchWriteItem puts and deletes up to 25 items across tables. The whole batch is applied
// at once, so UnprocessedItems is always empty.
func (s *Service) BatchWriteItem(ctx context.Context, in *gen.BatchWriteItemInput) (*gen.BatchWriteItemOutput, error) {
	if err := checkCapacityMode(in.ReturnConsumedCapacity); err != nil {
		return nil, err
	}
	total := 0
	for _, requests := range in.RequestItems {
		total += len(requests)
	}
	switch {
	case total == 0:
		return nil, validation("1 validation error detected: Value at 'requestItems' failed to satisfy constraint: Member must have length greater than or equal to 1")
	case total > maxBatchWrite:
		return nil, validation("Too many items requested for the BatchWriteItem call")
	}
	var actions []*writeAction
	for _, name := range slices.Sorted(maps.Keys(in.RequestItems)) {
		for _, r := range in.RequestItems[name] {
			spec := writeSpec{table: name}
			switch {
			case r.PutRequest != nil && r.DeleteRequest == nil:
				spec.kind, spec.item = actionPut, r.PutRequest.Item
			case r.DeleteRequest != nil && r.PutRequest == nil:
				spec.kind, spec.key = actionDelete, r.DeleteRequest.Key
			default:
				return nil, validation("1 validation error detected: Exactly one of PutRequest or DeleteRequest must be specified in a WriteRequest")
			}
			a, err := s.prepare(ctx, spec)
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(actions, func(b *writeAction) bool { return sameItem(a.t, a.key, b.t, b.key) }) {
				return nil, validation("Provided list of item keys contains duplicates")
			}
			actions = append(actions, a)
		}
	}
	used := usage{}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, a := range actions {
			old, _, err := a.check(ctx, tx)
			if err != nil {
				return err
			}
			item, err := a.write(ctx, tx, old, s.clock.Now())
			if err != nil {
				return err
			}
			used[a.t.name] += writeUnits(old, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.BatchWriteItemOutput{ConsumedCapacity: used.report(in.ReturnConsumedCapacity, true)}, nil
}

// BatchGetItem reads up to 100 items across tables. Items that don't exist are left out, and
// UnprocessedKeys is always empty.
func (s *Service) BatchGetItem(ctx context.Context, in *gen.BatchGetItemInput) (*gen.BatchGetItemOutput, error) {
	if err := checkCapacityMode(in.ReturnConsumedCapacity); err != nil {
		return nil, err
	}
	total := 0
	for name, ka := range in.RequestItems {
		if err := translateLegacy(legacyIn{attributesToGet: ka.AttributesToGet}, exprOut{projection: &ka.ProjectionExpression, names: &ka.ExpressionAttributeNames}); err != nil {
			return nil, err
		}
		in.RequestItems[name] = ka
		total += len(ka.Keys)
	}
	switch {
	case total == 0:
		return nil, validation("1 validation error detected: Value at 'requestItems' failed to satisfy constraint: Member must have length greater than or equal to 1")
	case total > maxBatchGet:
		return nil, validation("Too many items requested for the BatchGetItem call")
	}
	type tableGets struct {
		name       string
		gets       []*getAction
		consistent bool
	}
	var all []tableGets
	for _, name := range slices.Sorted(maps.Keys(in.RequestItems)) {
		ka := in.RequestItems[name]
		tg := tableGets{name: name, consistent: ka.ConsistentRead != nil && *ka.ConsistentRead}
		for _, key := range ka.Keys {
			g, err := s.prepareGet(ctx, name, key, ka.ProjectionExpression, ka.ExpressionAttributeNames)
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(tg.gets, func(o *getAction) bool { return sameItem(g.t, g.key, o.t, o.key) }) {
				return nil, validation("Provided list of item keys contains duplicates")
			}
			tg.gets = append(tg.gets, g)
		}
		all = append(all, tg)
	}
	out := &gen.BatchGetItemOutput{Responses: map[string][]map[string]gen.AttributeValue{}}
	used := usage{}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, tg := range all {
			items := []map[string]gen.AttributeValue{}
			for _, g := range tg.gets {
				item, err := g.read(ctx, tx)
				if err != nil {
					return err
				}
				used[tg.name] += units(g.size, false, tg.consistent)
				if item != nil {
					items = append(items, item)
				}
			}
			out.Responses[tg.name] = items
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out.ConsumedCapacity = used.report(in.ReturnConsumedCapacity, false)
	return out, nil
}
