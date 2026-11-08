package attr

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

// Value is one attribute value. Exactly one member is set.
type Value = api.AttributeValue

// Item is a set of named attributes.
type Item = map[string]Value

const (
	maxDepth   = 32
	maxNameLen = 65535
	// MaxItemSize is the largest item DynamoDB stores, in bytes.
	MaxItemSize = 400 * 1024
)

// Kinds, as DynamoDB names them.
const (
	S    = "S"
	N    = "N"
	B    = "B"
	SS   = "SS"
	NS   = "NS"
	BS   = "BS"
	M    = "M"
	L    = "L"
	Null = "NULL"
	Bool = "BOOL"
)

// Kind returns the kind of a value, or "" if no member is set.
func Kind(v Value) string {
	switch {
	case v.S != nil:
		return S
	case v.N != nil:
		return N
	case v.B != nil:
		return B
	case v.SS != nil:
		return SS
	case v.NS != nil:
		return NS
	case v.BS != nil:
		return BS
	case v.M != nil:
		return M
	case v.L != nil:
		return L
	case v.NULL != nil:
		return Null
	case v.BOOL != nil:
		return Bool
	}
	return ""
}

// members counts how many members are set.
func members(v Value) int {
	n := 0
	for _, set := range []bool{v.S != nil, v.N != nil, v.B != nil, v.SS != nil, v.NS != nil, v.BS != nil, v.M != nil, v.L != nil, v.NULL != nil, v.BOOL != nil} {
		if set {
			n++
		}
	}
	return n
}

// Error is a problem with a value the client sent. The service reports it as a validation error.
type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...)}
}

func numberError(err error) error { return &Error{Message: err.Error()} }

// Normalize checks a value and returns it with numbers in canonical form, so that equal
// numbers are stored alike.
func Normalize(v Value) (Value, error) { return normalize(v, 0) }

func normalize(v Value, depth int) (Value, error) {
	if depth > maxDepth {
		return Value{}, invalid("Nesting Levels have exceeded supported limits")
	}
	switch members(v) {
	case 0:
		return Value{}, invalid("Supplied AttributeValue is empty, must contain exactly one of the supported datatypes")
	case 1:
	default:
		return Value{}, invalid("Supplied AttributeValue has more than one datatypes set, must contain exactly one of the supported datatypes")
	}
	switch Kind(v) {
	case S:
		if !utf8.ValidString(*v.S) {
			return Value{}, invalid("One or more parameter values were invalid: A string isn't valid UTF-8")
		}
	case N:
		n, err := ParseNumber(*v.N)
		if err != nil {
			return Value{}, numberError(err)
		}
		v.N = ptr(n.String())
	case SS:
		if err := checkSet("string", v.SS, func(a, b string) bool { return a == b }); err != nil {
			return Value{}, err
		}
	case BS:
		if err := checkSet("binary", v.BS, bytes.Equal); err != nil {
			return Value{}, err
		}
	case NS:
		out := make([]string, len(v.NS))
		for i, s := range v.NS {
			n, err := ParseNumber(s)
			if err != nil {
				return Value{}, numberError(err)
			}
			out[i] = n.String()
		}
		if err := checkSet("number", out, func(a, b string) bool { return a == b }); err != nil {
			return Value{}, err
		}
		v.NS = out
	case M:
		out := make(Item, len(v.M))
		for name, inner := range v.M {
			n, err := normalize(inner, depth+1)
			if err != nil {
				return Value{}, err
			}
			out[name] = n
		}
		v.M = out
	case L:
		out := make([]Value, len(v.L))
		for i, inner := range v.L {
			n, err := normalize(inner, depth+1)
			if err != nil {
				return Value{}, err
			}
			out[i] = n
		}
		v.L = out
	case Null:
		if !*v.NULL {
			return Value{}, invalid("One or more parameter values were invalid: Null attribute value types must have the value of true")
		}
	}
	return v, nil
}

func checkSet[T any](kind string, items []T, equal func(a, b T) bool) error {
	if len(items) == 0 {
		return invalid("One or more parameter values were invalid: An %s set  may not be empty", kind)
	}
	for i := range items {
		for j := range i {
			if equal(items[i], items[j]) {
				return invalid("One or more parameter values were invalid: Input collection contains duplicates")
			}
		}
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

// NormalizeItem checks every attribute of an item.
func NormalizeItem(item Item) (Item, error) {
	out := make(Item, len(item))
	for name, v := range item {
		if err := CheckName(name); err != nil {
			return nil, err
		}
		n, err := Normalize(v)
		if err != nil {
			return nil, err
		}
		out[name] = n
	}
	return out, nil
}

// CheckName checks an attribute name.
func CheckName(name string) error {
	switch {
	case name == "":
		return invalid("One or more parameter values were invalid: An AttributeValue may not contain an empty attribute name")
	case len(name) > maxNameLen:
		return invalid("One or more parameter values were invalid: An attribute name is longer than 65535 bytes")
	}
	return nil
}

// Equal reports whether two normalized values are equal. Sets are compared without regard
// to order.
func Equal(a, b Value) bool {
	if Kind(a) != Kind(b) {
		return false
	}
	switch Kind(a) {
	case S:
		return *a.S == *b.S
	case N:
		return *a.N == *b.N
	case B:
		return bytes.Equal(a.B, b.B)
	case SS:
		return sameSet(a.SS, b.SS, func(x, y string) bool { return x == y })
	case NS:
		return sameSet(a.NS, b.NS, func(x, y string) bool { return x == y })
	case BS:
		return sameSet(a.BS, b.BS, bytes.Equal)
	case M:
		if len(a.M) != len(b.M) {
			return false
		}
		for name, av := range a.M {
			bv, ok := b.M[name]
			if !ok || !Equal(av, bv) {
				return false
			}
		}
		return true
	case L:
		return slices.EqualFunc(a.L, b.L, Equal)
	case Null:
		return true
	}
	return *a.BOOL == *b.BOOL
}

func sameSet[T any](a, b []T, equal func(x, y T) bool) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		if !slices.ContainsFunc(b, func(y T) bool { return equal(x, y) }) {
			return false
		}
	}
	return true
}

// Compare orders two strings, numbers or binaries of the same kind. ok is false for any
// other pair, which DynamoDB treats as not comparable.
func Compare(a, b Value) (c int, ok bool) {
	kind := Kind(a)
	if kind != Kind(b) {
		return 0, false
	}
	switch kind {
	case S:
		return strings.Compare(*a.S, *b.S), true
	case B:
		return bytes.Compare(a.B, b.B), true
	case N:
		x, _ := ParseNumber(*a.N) // Normalized values always parse.
		y, _ := ParseNumber(*b.N)
		return x.Cmp(y), true
	}
	return 0, false
}

// KeyBytes encodes a key attribute so that comparing encodings byte by byte orders them as
// DynamoDB orders keys: strings and binaries by their bytes, numbers by value.
func KeyBytes(v Value) []byte {
	switch Kind(v) {
	case S:
		return []byte(*v.S)
	case N:
		n, _ := ParseNumber(*v.N) // Normalized values always parse.
		return n.keyBytes()
	}
	return v.B
}

// Size returns the size DynamoDB counts for a value, in bytes.
func Size(v Value) int {
	switch Kind(v) {
	case S:
		return len(*v.S)
	case N:
		return numberSize(*v.N)
	case B:
		return len(v.B)
	case SS:
		n := 0
		for _, s := range v.SS {
			n += len(s)
		}
		return n
	case NS:
		n := 0
		for _, s := range v.NS {
			n += numberSize(s)
		}
		return n
	case BS:
		n := 0
		for _, b := range v.BS {
			n += len(b)
		}
		return n
	case M:
		n := 3
		for name, inner := range v.M {
			n += len(name) + Size(inner) + 1
		}
		return n
	case L:
		n := 3
		for _, inner := range v.L {
			n += Size(inner) + 1
		}
		return n
	}
	return 1 // NULL and BOOL.
}

// numberSize approximates DynamoDB's rule: about one byte per two significant digits, plus one.
func numberSize(s string) int {
	n, _ := ParseNumber(s) // Normalized values always parse.
	return (len(n.digits)+1)/2 + 1
}

// ItemSize returns the size DynamoDB counts for an item: its attribute names and values.
func ItemSize(item Item) int {
	n := 0
	for name, v := range item {
		n += len(name) + Size(v)
	}
	return n
}

// ErrTooLarge is returned for an item over MaxItemSize.
var ErrTooLarge = &Error{Message: "Item size has exceeded the maximum allowed size"}
