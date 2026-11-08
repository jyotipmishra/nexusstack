package dynamodb

import (
	"time"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/expr"
)

const (
	maxHashKeySize  = 2048
	maxRangeKeySize = 1024
	readUnitSize    = 4096
	writeUnitSize   = 1024
)

func timeFromMillis(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// legacy rejects the parameters that predate expressions. They're still accepted by AWS,
// but this build supports only expressions.
func legacy(used bool) error {
	if used {
		return awserr.Unsupported("Legacy parameters such as Expected, AttributesToGet, KeyConditions, QueryFilter, ScanFilter and AttributeUpdates")
	}
	return nil
}

// expressions holds a request's parsed placeholders.
type expressions struct{ ctx *expr.Context }

// newExpressions validates a request's placeholders. hasExpressions says whether the
// request has any expression that could use them.
func newExpressions(names map[string]string, values map[string]gen.AttributeValue, hasExpressions bool) (*expressions, error) {
	if !hasExpressions {
		switch {
		case names != nil:
			return nil, validation("ExpressionAttributeNames can only be specified when using expressions")
		case values != nil:
			return nil, validation("ExpressionAttributeValues can only be specified when using expressions")
		}
	}
	normalized := make(map[string]attr.Value, len(values))
	for k, v := range values {
		n, err := attr.Normalize(v)
		if err != nil {
			return nil, validation("ExpressionAttributeValues contains invalid value: %s for key %s", err, k)
		}
		normalized[k] = n
	}
	return &expressions{ctx: expr.NewContext(names, normalized)}, nil
}

func (e *expressions) condition(what, src string) (expr.Cond, error) {
	if src == "" {
		return nil, nil
	}
	c, err := expr.ParseCondition(e.ctx, what, src)
	return c, toValidation(err)
}

func (e *expressions) projection(src string) ([]attr.Path, error) {
	if src == "" {
		return nil, nil
	}
	p, err := expr.ParseProjection(e.ctx, src)
	return p, toValidation(err)
}

// done checks that every placeholder was used.
func (e *expressions) done() error { return toValidation(e.ctx.CheckUnused()) }

// holds reports whether an item satisfies a condition. No condition always holds.
func holds(c expr.Cond, item attr.Item) bool { return c == nil || c.Eval(item) }

// checkKeyValue checks one key attribute's value against the schema. limit is the largest
// size allowed for it: 2048 bytes for a partition key and 1024 for a sort key.
func checkKeyValue(k key, v attr.Value, limit int) error {
	switch {
	case attr.Kind(v) != k.kind:
		return validation("One or more parameter values were invalid: Type mismatch for key %s expected: %s actual: %s", k.name, k.kind, attr.Kind(v))
	case k.kind == attr.S && *v.S == "", k.kind == attr.B && len(v.B) == 0:
		return validation("One or more parameter values are not valid. The AttributeValue for a key attribute cannot contain an empty %s value. Key: %s", map[string]string{attr.S: "string", attr.B: "binary"}[k.kind], k.name)
	case attr.Size(v) > limit && limit == maxHashKeySize:
		return validation("One or more parameter values were invalid: Size of hashkey has exceeded the maximum size limit of 2048 bytes")
	case attr.Size(v) > limit:
		return validation("One or more parameter values were invalid: Aggregated size of all range keys has exceeded the size limit of 1024 bytes")
	}
	return nil
}

// itemKey is a stored item's encoded key.
type itemKey struct{ hk, rk []byte }

// keyOf validates the key attributes of an item and encodes them.
func (t table) keyOf(item attr.Item) (itemKey, error) {
	var out itemKey
	for _, k := range t.keys() {
		v, ok := item[k.name]
		if !ok {
			return itemKey{}, validation("One or more parameter values were invalid: Missing the key %s in the item", k.name)
		}
		limit := maxHashKeySize
		if k == t.rng {
			limit = maxRangeKeySize
		}
		if err := checkKeyValue(k, v, limit); err != nil {
			return itemKey{}, err
		}
		if k == t.hash {
			out.hk = attr.KeyBytes(v)
		} else {
			out.rk = attr.KeyBytes(v)
		}
	}
	if out.rk == nil {
		out.rk = []byte{}
	}
	return out, nil
}

func (t table) keys() []key {
	if t.rng.name == "" {
		return []key{t.hash}
	}
	return []key{t.hash, t.rng}
}

// parseKey validates a Key parameter: exactly the table's key attributes, of the right types.
func (t table) parseKey(raw map[string]gen.AttributeValue) (attr.Item, itemKey, error) {
	k, err := attr.NormalizeItem(raw)
	if err != nil {
		return nil, itemKey{}, toValidation(err)
	}
	if len(k) != len(t.keys()) {
		return nil, itemKey{}, validation("The provided key element does not match the schema")
	}
	for _, want := range t.keys() {
		if v, ok := k[want.name]; !ok || attr.Kind(v) != want.kind {
			return nil, itemKey{}, validation("The provided key element does not match the schema")
		}
	}
	ik, err := t.keyOf(k)
	return k, ik, err
}

// keyAttributes returns only an item's key attributes, as in LastEvaluatedKey.
func (t table) keyAttributes(item attr.Item) attr.Item {
	out := attr.Item{}
	for _, k := range t.keys() {
		out[k.name] = item[k.name]
	}
	return out
}

// capacity reports consumed capacity when the request asks for it.
func capacity(mode, tableName string, units float64, write bool) (*gen.ConsumedCapacity, error) {
	switch mode {
	case "", "NONE":
		return nil, nil
	case "TOTAL", "INDEXES":
	default:
		return nil, validation("1 validation error detected: Value '%s' at 'returnConsumedCapacity' failed to satisfy constraint: Member must satisfy enum value set: [INDEXES, TOTAL, NONE]", mode)
	}
	out := &gen.ConsumedCapacity{TableName: tableName, CapacityUnits: &units}
	if write {
		out.WriteCapacityUnits = &units
	} else {
		out.ReadCapacityUnits = &units
	}
	if mode == "INDEXES" {
		out.Table = &gen.Capacity{CapacityUnits: &units}
	}
	return out, nil
}

// checkCapacityMode validates ReturnConsumedCapacity before any work is done.
func checkCapacityMode(mode string) error {
	_, err := capacity(mode, "", 0, false)
	return err
}

// units returns the capacity units for reading or writing size bytes: whole 4 KB units for
// reads, halved for eventually consistent reads, and whole 1 KB units for writes.
func units(size int, write, consistent bool) float64 {
	if write {
		return float64(max(1, (size+writeUnitSize-1)/writeUnitSize))
	}
	n := float64(max(1, (size+readUnitSize-1)/readUnitSize))
	if !consistent {
		n /= 2
	}
	return n
}
