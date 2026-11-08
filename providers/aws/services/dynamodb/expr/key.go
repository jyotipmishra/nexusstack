package expr

import (
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

// KeyCondition is a parsed key condition: an equality on the partition key, and optionally
// one condition on the sort key.
type KeyCondition struct {
	Hash  attr.Value
	Range *RangeCondition
}

// RangeCondition is the sort key part of a key condition. Op is =, <, <=, >, >=, BETWEEN
// or begins_with. High is set only for BETWEEN.
type RangeCondition struct {
	Op        string
	Low, High attr.Value
}

const keyWhat = "KeyConditionExpression"

// ParseKeyCondition parses a key condition for a table whose partition key is hashKey and
// whose sort key, if any, is rangeKey.
func ParseKeyCondition(ctx *Context, src, hashKey, rangeKey string) (*KeyCondition, error) {
	c, err := ParseCondition(ctx, keyWhat, src)
	if err != nil {
		return nil, err
	}
	parts := []Cond{c}
	if and, ok := c.(*And); ok {
		parts = []Cond{and.Left, and.Right}
	}
	out := &KeyCondition{}
	foundHash := false
	for _, part := range parts {
		name, rc, err := keyPart(part)
		if err != nil {
			return nil, err
		}
		switch {
		case name == hashKey && rc.Op == "=" && !foundHash:
			out.Hash, foundHash = rc.Low, true
		case name == rangeKey && rangeKey != "" && out.Range == nil:
			out.Range = rc
		default:
			return nil, invalid("Query key condition not supported")
		}
	}
	if !foundHash {
		return nil, invalid("Query condition missed key schema element: %s", hashKey)
	}
	return out, nil
}

// keyPart reads one side of a key condition: a key attribute compared with values.
func keyPart(c Cond) (string, *RangeCondition, error) {
	switch c := c.(type) {
	case *Compare:
		name, ok := keyName(c.Left)
		v, isValue := c.Right.(*ValueOperand)
		if ok && isValue && c.Op != "<>" {
			return name, &RangeCondition{Op: c.Op, Low: v.Value}, nil
		}
	case *Between:
		name, ok := keyName(c.Subject)
		low, lok := c.Low.(*ValueOperand)
		high, hok := c.High.(*ValueOperand)
		if ok && lok && hok {
			return name, &RangeCondition{Op: "BETWEEN", Low: low.Value, High: high.Value}, nil
		}
	case *Func:
		v, isValue := c.Arg.(*ValueOperand)
		if c.Name == "begins_with" && len(c.Path) == 1 && isValue {
			return c.Path[0].Name, &RangeCondition{Op: "begins_with", Low: v.Value}, nil
		}
	case *Or:
		return "", nil, invalid("Invalid operator used in KeyConditionExpression: OR")
	case *Not:
		return "", nil, invalid("Invalid operator used in KeyConditionExpression: NOT")
	}
	return "", nil, invalid("Query key condition not supported")
}

// keyName returns the attribute an operand names, if it's a top-level attribute.
func keyName(o Operand) (string, bool) {
	p, ok := o.(*PathOperand)
	if !ok || len(p.Path) != 1 {
		return "", false
	}
	return p.Path[0].Name, true
}
