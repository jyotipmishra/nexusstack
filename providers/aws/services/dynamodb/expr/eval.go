package expr

import (
	"bytes"
	"slices"
	"strconv"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

// Cond is a parsed condition. Eval reports whether an item satisfies it. A missing item is
// an empty one.
type Cond interface {
	Eval(item attr.Item) bool
}

// Operand is a value in a condition: an attribute path, a :value or size(path).
type Operand interface {
	// Resolve returns the operand's value for an item, and false if it has none.
	Resolve(item attr.Item) (attr.Value, bool)
}

// PathOperand is the value at a document path.
type PathOperand struct{ Path attr.Path }

// Resolve returns the value at the path, if there is one.
func (o *PathOperand) Resolve(item attr.Item) (attr.Value, bool) { return attr.Get(item, o.Path) }

// ValueOperand is a :value placeholder.
type ValueOperand struct{ Value attr.Value }

// Resolve returns the placeholder's value.
func (o *ValueOperand) Resolve(attr.Item) (attr.Value, bool) { return o.Value, true }

// Size is size(path): the length of a string or binary, or the number of elements in a set,
// list or map.
type Size struct{ Path attr.Path }

// Resolve returns the size as a number. Other kinds have no size.
func (o *Size) Resolve(item attr.Item) (attr.Value, bool) {
	v, ok := attr.Get(item, o.Path)
	if !ok {
		return attr.Value{}, false
	}
	var n int
	switch attr.Kind(v) {
	case attr.S:
		n = len(*v.S)
	case attr.B:
		n = len(v.B)
	case attr.SS:
		n = len(v.SS)
	case attr.NS:
		n = len(v.NS)
	case attr.BS:
		n = len(v.BS)
	case attr.L:
		n = len(v.L)
	case attr.M:
		n = len(v.M)
	default:
		return attr.Value{}, false
	}
	s := strconv.Itoa(n)
	return attr.Value{N: &s}, true
}

// Compare is a comparison: =, <>, <, <=, > or >=.
type Compare struct {
	Op          string
	Left, Right Operand
}

// Eval compares the operands. <> holds when either is missing; the others need both, and
// ordering comparisons need two strings, numbers or binaries of the same kind.
func (c *Compare) Eval(item attr.Item) bool {
	l, lok := c.Left.Resolve(item)
	r, rok := c.Right.Resolve(item)
	switch c.Op {
	case "=":
		return lok && rok && attr.Equal(l, r)
	case "<>":
		return !lok || !rok || !attr.Equal(l, r)
	}
	if !lok || !rok {
		return false
	}
	n, ok := attr.Compare(l, r)
	if !ok {
		return false
	}
	switch c.Op {
	case "<":
		return n < 0
	case "<=":
		return n <= 0
	case ">":
		return n > 0
	}
	return n >= 0
}

// Between is subject BETWEEN low AND high, bounds included.
type Between struct{ Subject, Low, High Operand }

// Eval reports whether the subject lies within the bounds.
func (c *Between) Eval(item attr.Item) bool {
	return (&Compare{">=", c.Subject, c.Low}).Eval(item) && (&Compare{"<=", c.Subject, c.High}).Eval(item)
}

// In is subject IN (a, b, ...).
type In struct {
	Subject Operand
	List    []Operand
}

// Eval reports whether the subject equals any listed operand.
func (c *In) Eval(item attr.Item) bool {
	return slices.ContainsFunc(c.List, func(o Operand) bool { return (&Compare{"=", c.Subject, o}).Eval(item) })
}

// Func is one of the condition functions: attribute_exists, attribute_not_exists,
// attribute_type, begins_with or contains. Arg is nil for the first two.
type Func struct {
	Name string
	Path attr.Path
	Arg  Operand
}

// Eval applies the function.
func (c *Func) Eval(item attr.Item) bool {
	v, exists := attr.Get(item, c.Path)
	switch c.Name {
	case "attribute_exists":
		return exists
	case "attribute_not_exists":
		return !exists
	}
	arg, ok := c.Arg.Resolve(item)
	if !exists || !ok {
		return false
	}
	switch c.Name {
	case "attribute_type":
		return arg.S != nil && attr.Kind(v) == *arg.S
	case "begins_with":
		switch {
		case v.S != nil && arg.S != nil:
			return strings.HasPrefix(*v.S, *arg.S)
		case v.B != nil && arg.B != nil:
			return bytes.HasPrefix(v.B, arg.B)
		}
		return false
	}
	return contains(v, arg)
}

// contains checks for a substring of a string or binary, an element of a set, or an
// element of a list.
func contains(v, arg attr.Value) bool {
	switch attr.Kind(v) {
	case attr.S:
		return arg.S != nil && strings.Contains(*v.S, *arg.S)
	case attr.B:
		return arg.B != nil && bytes.Contains(v.B, arg.B)
	case attr.SS:
		return arg.S != nil && slices.Contains(v.SS, *arg.S)
	case attr.NS:
		return arg.N != nil && slices.Contains(v.NS, *arg.N)
	case attr.BS:
		return arg.B != nil && slices.ContainsFunc(v.BS, func(b []byte) bool { return bytes.Equal(b, arg.B) })
	case attr.L:
		return slices.ContainsFunc(v.L, func(e attr.Value) bool { return attr.Equal(e, arg) })
	}
	return false
}

// And holds when both sides do.
type And struct{ Left, Right Cond }

// Eval evaluates both sides.
func (c *And) Eval(item attr.Item) bool { return c.Left.Eval(item) && c.Right.Eval(item) }

// Or holds when either side does.
type Or struct{ Left, Right Cond }

// Eval evaluates either side.
func (c *Or) Eval(item attr.Item) bool { return c.Left.Eval(item) || c.Right.Eval(item) }

// Not inverts a condition.
type Not struct{ Cond Cond }

// Eval inverts the inner condition.
func (c *Not) Eval(item attr.Item) bool { return !c.Cond.Eval(item) }
