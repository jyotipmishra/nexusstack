package attr

import (
	"slices"
	"strconv"
	"strings"
)

// Step is one step of a document path: a name, for an attribute or map key, or a list index.
type Step struct {
	Name  string
	Index int
	List  bool // The step is a list index.
}

// Path is a document path, such as order.lines[2].sku. It starts with an attribute name.
type Path []Step

func (p Path) String() string {
	var b strings.Builder
	for i, s := range p {
		switch {
		case s.List:
			b.WriteString("[" + strconv.Itoa(s.Index) + "]")
		case i > 0:
			b.WriteString("." + s.Name)
		default:
			b.WriteString(s.Name)
		}
	}
	return b.String()
}

// Overlaps reports whether one path is the other or contains it, which DynamoDB forbids
// within one update expression.
func (p Path) Overlaps(q Path) bool {
	n := min(len(p), len(q))
	return slices.Equal(p[:n], q[:n])
}

var errBadPath = &Error{Message: "The document path provided in the update expression is invalid for update"}

// Get returns the value at a path.
func Get(item Item, p Path) (Value, bool) {
	v := Value{M: item}
	for _, s := range p {
		switch {
		case s.List && v.L != nil && s.Index < len(v.L):
			v = v.L[s.Index]
		case !s.List && v.M != nil:
			inner, ok := v.M[s.Name]
			if !ok {
				return Value{}, false
			}
			v = inner
		default:
			return Value{}, false
		}
	}
	return v, true
}

// Set stores a value at a path. Everything before the last step must already exist. As on
// AWS, setting a list index past the end appends to the list.
func Set(item Item, p Path, v Value) error {
	_, err := set(Value{M: item}, p, v)
	return err
}

func set(at Value, p Path, v Value) (Value, error) {
	if len(p) == 0 {
		return v, nil
	}
	s := p[0]
	switch {
	case s.List && at.L != nil:
		if s.Index >= len(at.L) {
			if len(p) > 1 {
				return Value{}, errBadPath
			}
			at.L = append(at.L, v)
			return at, nil
		}
		inner, err := set(at.L[s.Index], p[1:], v)
		at.L[s.Index] = inner
		return at, err
	case !s.List && at.M != nil:
		current, ok := at.M[s.Name]
		if !ok && len(p) > 1 {
			return Value{}, errBadPath
		}
		inner, err := set(current, p[1:], v)
		if err == nil {
			at.M[s.Name] = inner
		}
		return at, err
	}
	return Value{}, errBadPath
}

// Remove deletes the value at a path, if it exists. Removing a list element moves the later
// elements down.
func Remove(item Item, p Path) error {
	_, err := remove(Value{M: item}, p)
	return err
}

func remove(at Value, p Path) (Value, error) {
	s := p[0]
	last := len(p) == 1
	switch {
	case s.List && at.L != nil:
		switch {
		case s.Index >= len(at.L) && last:
			return at, nil
		case s.Index >= len(at.L):
			return Value{}, errBadPath
		case last:
			at.L = slices.Delete(at.L, s.Index, s.Index+1)
			return at, nil
		}
		inner, err := remove(at.L[s.Index], p[1:])
		at.L[s.Index] = inner
		return at, err
	case !s.List && at.M != nil:
		current, ok := at.M[s.Name]
		switch {
		case last:
			delete(at.M, s.Name)
			return at, nil
		case !ok:
			return Value{}, errBadPath
		}
		inner, err := remove(current, p[1:])
		if err == nil {
			at.M[s.Name] = inner
		}
		return at, err
	}
	return Value{}, errBadPath
}

// node builds the result of a projection. A leaf takes the whole value; otherwise the
// node keeps only the named fields or indexed elements under it.
type node struct {
	leaf   *Value
	fields map[string]*node
	elems  map[int]*node
}

// Project returns only the parts of an item the paths name. Selected list elements keep
// their order, without gaps, as on AWS.
func Project(item Item, paths []Path) Item {
	root := &node{fields: map[string]*node{}}
	for _, p := range paths {
		if v, ok := Get(item, p); ok {
			root.insert(p, v)
		}
	}
	out := Item{}
	for name, n := range root.fields {
		out[name] = n.render()
	}
	return out
}

func (n *node) insert(p Path, v Value) {
	if n.leaf != nil {
		return // An enclosing path already takes the whole value.
	}
	if len(p) == 0 {
		n.leaf, n.fields, n.elems = &v, nil, nil
		return
	}
	s := p[0]
	var child *node
	if s.List {
		if n.elems == nil {
			n.elems = map[int]*node{}
		}
		if child = n.elems[s.Index]; child == nil {
			child = &node{}
			n.elems[s.Index] = child
		}
	} else {
		if n.fields == nil {
			n.fields = map[string]*node{}
		}
		if child = n.fields[s.Name]; child == nil {
			child = &node{}
			n.fields[s.Name] = child
		}
	}
	child.insert(p[1:], v)
}

func (n *node) render() Value {
	switch {
	case n.leaf != nil:
		return *n.leaf
	case n.elems != nil:
		indexes := make([]int, 0, len(n.elems))
		for i := range n.elems {
			indexes = append(indexes, i)
		}
		slices.Sort(indexes)
		out := make([]Value, 0, len(indexes))
		for _, i := range indexes {
			out = append(out, n.elems[i].render())
		}
		return Value{L: out}
	}
	out := Item{}
	for name, child := range n.fields {
		out[name] = child.render()
	}
	return Value{M: out}
}
