package expr

import (
	"bytes"
	"slices"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

// Update is a parsed update expression.
type Update struct {
	Set    []SetAction
	Remove []attr.Path
	Add    []ValueAction
	Delete []ValueAction
}

// SetAction is one SET path = value.
type SetAction struct {
	Path  attr.Path
	Value SetValue
}

// ValueAction is one ADD or DELETE path :value.
type ValueAction struct {
	Path  attr.Path
	Value attr.Value
}

// SetValue computes the value a SET action stores.
type SetValue interface {
	compute(item attr.Item) (attr.Value, error)
}

type operandValue struct{ Operand }

type arithmetic struct {
	op          string
	left, right SetValue
}

type ifNotExists struct {
	path     attr.Path
	fallback SetValue
}

type listAppend struct{ left, right SetValue }

var (
	errMissing   = invalid("The provided expression refers to an attribute that does not exist in the item")
	errWrongType = invalid("An operand in the update expression has an incorrect data type")
)

func (v operandValue) compute(item attr.Item) (attr.Value, error) {
	out, ok := v.Resolve(item)
	if !ok {
		return attr.Value{}, errMissing
	}
	return out, nil
}

func (v arithmetic) compute(item attr.Item) (attr.Value, error) {
	l, err := v.left.compute(item)
	if err != nil {
		return attr.Value{}, err
	}
	r, err := v.right.compute(item)
	if err != nil {
		return attr.Value{}, err
	}
	if l.N == nil || r.N == nil {
		return attr.Value{}, errWrongType
	}
	a, _ := attr.ParseNumber(*l.N) // Normalized values always parse.
	b, _ := attr.ParseNumber(*r.N)
	result, err := a.Add(b)
	if v.op == "-" {
		result, err = a.Sub(b)
	}
	if err != nil {
		return attr.Value{}, &attr.Error{Message: err.Error()}
	}
	s := result.String()
	return attr.Value{N: &s}, nil
}

func (v ifNotExists) compute(item attr.Item) (attr.Value, error) {
	if current, ok := attr.Get(item, v.path); ok {
		return current, nil
	}
	return v.fallback.compute(item)
}

func (v listAppend) compute(item attr.Item) (attr.Value, error) {
	l, err := v.left.compute(item)
	if err != nil {
		return attr.Value{}, err
	}
	r, err := v.right.compute(item)
	if err != nil {
		return attr.Value{}, err
	}
	if l.L == nil || r.L == nil {
		return attr.Value{}, errWrongType
	}
	return attr.Value{L: append(slices.Clone(l.L), r.L...)}, nil
}

// ParseUpdate parses an update expression.
func ParseUpdate(ctx *Context, src string) (*Update, error) {
	p, err := newParser(ctx, "UpdateExpression", src)
	if err != nil {
		return nil, err
	}
	u := &Update{}
	seen := map[string]bool{}
	for p.peek().kind != eof {
		clause := strings.ToUpper(p.peek().text)
		if p.peek().kind != ident || !slices.Contains([]string{"SET", "REMOVE", "ADD", "DELETE"}, clause) {
			return nil, p.fail()
		}
		if seen[clause] {
			return nil, invalid("Invalid UpdateExpression: The %q section can only be used once in an update expression;", clause)
		}
		seen[clause] = true
		p.next()
		if err := p.clause(u, clause); err != nil {
			return nil, err
		}
	}
	return u, u.checkOverlaps()
}

func (p *parser) clause(u *Update, clause string) error {
	for {
		path, err := p.path()
		if err != nil {
			return err
		}
		switch clause {
		case "SET":
			if err := p.expect("="); err != nil {
				return err
			}
			v, err := p.setValue()
			if err != nil {
				return err
			}
			u.Set = append(u.Set, SetAction{path, v})
		case "REMOVE":
			u.Remove = append(u.Remove, path)
		default:
			v, err := p.value()
			if err != nil {
				return err
			}
			if err := checkValueAction(clause, v.Value); err != nil {
				return err
			}
			action := ValueAction{path, v.Value}
			if clause == "ADD" {
				u.Add = append(u.Add, action)
			} else {
				u.Delete = append(u.Delete, action)
			}
		}
		if !p.accept(",") {
			return nil
		}
	}
}

// checkValueAction rejects operands ADD and DELETE never accept: ADD takes a number or a
// set, and DELETE a set.
func checkValueAction(clause string, v attr.Value) error {
	kind := attr.Kind(v)
	sets := []string{attr.SS, attr.NS, attr.BS}
	if slices.Contains(sets, kind) || clause == "ADD" && kind == attr.N {
		return nil
	}
	return invalid("Invalid UpdateExpression: Incorrect operand type for operator or function; operator: %s, operand type: %s", clause, kind)
}

func (p *parser) setValue() (SetValue, error) {
	left, err := p.setOperand()
	if err != nil {
		return nil, err
	}
	for _, op := range []string{"+", "-"} {
		if p.accept(op) {
			right, err := p.setOperand()
			if err != nil {
				return nil, err
			}
			return arithmetic{op, left, right}, nil
		}
	}
	return left, nil
}

func (p *parser) setOperand() (SetValue, error) {
	switch {
	case p.isCall("if_not_exists"):
		p.next()
		p.next()
		path, err := p.path()
		if err != nil {
			return nil, err
		}
		if err := p.expect(","); err != nil {
			return nil, err
		}
		fallback, err := p.setOperand()
		if err != nil {
			return nil, err
		}
		return ifNotExists{path, fallback}, p.expect(")")
	case p.isCall("list_append"):
		p.next()
		p.next()
		left, err := p.setOperand()
		if err != nil {
			return nil, err
		}
		if err := p.expect(","); err != nil {
			return nil, err
		}
		right, err := p.setOperand()
		if err != nil {
			return nil, err
		}
		return listAppend{left, right}, p.expect(")")
	case p.peek().kind == valuePlaceholder:
		v, err := p.value()
		return operandValue{v}, err
	}
	path, err := p.path()
	return operandValue{&PathOperand{path}}, err
}

// Paths returns every path the update changes, in the order of the expression.
func (u *Update) Paths() []attr.Path {
	var out []attr.Path
	for _, a := range u.Set {
		out = append(out, a.Path)
	}
	out = append(out, u.Remove...)
	for _, a := range slices.Concat(u.Add, u.Delete) {
		out = append(out, a.Path)
	}
	return out
}

func (u *Update) checkOverlaps() error {
	paths := u.Paths()
	for i := range paths {
		for j := range i {
			if paths[i].Overlaps(paths[j]) {
				return invalid("Invalid UpdateExpression: Two document paths overlap with each other; must remove or rewrite one of these paths; path one: [%s], path two: [%s]", paths[j], paths[i])
			}
		}
	}
	return nil
}

// Apply changes an item in place. Every SET value is computed from the item as it was
// before the update, as on AWS.
func (u *Update) Apply(item attr.Item) error {
	before := clone(item)
	values := make([]attr.Value, len(u.Set))
	for i, a := range u.Set {
		v, err := a.Value.compute(before)
		if err != nil {
			return err
		}
		values[i] = v
	}
	for i, a := range u.Set {
		if err := attr.Set(item, a.Path, values[i]); err != nil {
			return err
		}
	}
	for _, path := range u.Remove {
		if err := attr.Remove(item, path); err != nil {
			return err
		}
	}
	for _, a := range u.Add {
		if err := add(item, a); err != nil {
			return err
		}
	}
	for _, a := range u.Delete {
		if err := deleteFrom(item, a); err != nil {
			return err
		}
	}
	return nil
}

// clone copies an item deeply enough that changing the copy can't change the original.
func clone(item attr.Item) attr.Item {
	out := make(attr.Item, len(item))
	for k, v := range item {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneValue(v attr.Value) attr.Value {
	switch {
	case v.M != nil:
		v.M = clone(v.M)
	case v.L != nil:
		l := make([]attr.Value, len(v.L))
		for i, e := range v.L {
			l[i] = cloneValue(e)
		}
		v.L = l
	}
	return v
}

// add is ADD: it adds to a number or to a set, or creates the attribute.
func add(item attr.Item, a ValueAction) error {
	current, ok := attr.Get(item, a.Path)
	if !ok {
		return attr.Set(item, a.Path, a.Value)
	}
	if attr.Kind(current) != attr.Kind(a.Value) {
		return errWrongType
	}
	var result attr.Value
	switch attr.Kind(current) {
	case attr.N:
		x, _ := attr.ParseNumber(*current.N) // Normalized values always parse.
		y, _ := attr.ParseNumber(*a.Value.N)
		sum, err := x.Add(y)
		if err != nil {
			return &attr.Error{Message: err.Error()}
		}
		s := sum.String()
		result = attr.Value{N: &s}
	case attr.SS:
		result = attr.Value{SS: union(current.SS, a.Value.SS, func(x, y string) bool { return x == y })}
	case attr.NS:
		result = attr.Value{NS: union(current.NS, a.Value.NS, func(x, y string) bool { return x == y })}
	default:
		result = attr.Value{BS: union(current.BS, a.Value.BS, bytes.Equal)}
	}
	return attr.Set(item, a.Path, result)
}

func union[T any](a, b []T, equal func(x, y T) bool) []T {
	out := slices.Clone(a)
	for _, x := range b {
		if !slices.ContainsFunc(out, func(y T) bool { return equal(x, y) }) {
			out = append(out, x)
		}
	}
	return out
}

func without[T any](a, b []T, equal func(x, y T) bool) []T {
	return slices.DeleteFunc(slices.Clone(a), func(x T) bool {
		return slices.ContainsFunc(b, func(y T) bool { return equal(x, y) })
	})
}

// deleteFrom is DELETE: it removes elements from a set, and removes the attribute if the
// set becomes empty.
func deleteFrom(item attr.Item, a ValueAction) error {
	current, ok := attr.Get(item, a.Path)
	if !ok {
		return nil
	}
	if attr.Kind(current) != attr.Kind(a.Value) {
		return errWrongType
	}
	var result attr.Value
	n := 0
	switch attr.Kind(current) {
	case attr.SS:
		result.SS = without(current.SS, a.Value.SS, func(x, y string) bool { return x == y })
		n = len(result.SS)
	case attr.NS:
		result.NS = without(current.NS, a.Value.NS, func(x, y string) bool { return x == y })
		n = len(result.NS)
	default:
		result.BS = without(current.BS, a.Value.BS, bytes.Equal)
		n = len(result.BS)
	}
	if n == 0 {
		return attr.Remove(item, a.Path)
	}
	return attr.Set(item, a.Path, result)
}
