package expr

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

const maxInList = 100

// Context holds a request's placeholders. Every placeholder must be used by one of the
// request's expressions, so the context records which ones were.
type Context struct {
	Names      map[string]string
	Values     map[string]attr.Value // Already normalized.
	usedNames  map[string]bool
	usedValues map[string]bool
}

// NewContext returns a context for a request's ExpressionAttributeNames and Values.
func NewContext(names map[string]string, values map[string]attr.Value) *Context {
	return &Context{Names: names, Values: values, usedNames: map[string]bool{}, usedValues: map[string]bool{}}
}

// CheckUnused reports placeholders that no expression used, as DynamoDB does.
func (c *Context) CheckUnused() error {
	if unused := unusedKeys(c.Names, c.usedNames); unused != "" {
		return invalid("Value provided in ExpressionAttributeNames unused in expressions: keys: {%s}", unused)
	}
	if unused := unusedKeys(c.Values, c.usedValues); unused != "" {
		return invalid("Value provided in ExpressionAttributeValues unused in expressions: keys: {%s}", unused)
	}
	return nil
}

func unusedKeys[V any](all map[string]V, used map[string]bool) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(all)) {
		if !used[k] {
			out = append(out, k)
		}
	}
	return strings.Join(out, ", ")
}

type parser struct {
	ctx  *Context
	what string
	src  string
	toks []token
	i    int
}

func newParser(ctx *Context, what, src string) (*parser, error) {
	if strings.TrimSpace(src) == "" {
		return nil, invalid("Invalid %s: The expression can not be empty;", what)
	}
	toks, err := lex(what, src)
	if err != nil {
		return nil, err
	}
	return &parser{ctx: ctx, what: what, src: src, toks: toks}, nil
}

func (p *parser) peek() token { return p.toks[p.i] }

func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != eof {
		p.i++
	}
	return t
}

func (p *parser) fail() error {
	t := p.peek()
	return syntaxError(p.what, p.src, t.text, t.pos)
}

// keyword reports whether the next token is the given keyword, ignoring case.
func (p *parser) keyword(word string) bool {
	t := p.peek()
	return t.kind == ident && strings.EqualFold(t.text, word)
}

func (p *parser) accept(sym string) bool {
	if t := p.peek(); t.kind == symbol && t.text == sym {
		p.i++
		return true
	}
	return false
}

func (p *parser) expect(sym string) error {
	if !p.accept(sym) {
		return p.fail()
	}
	return nil
}

func (p *parser) end() error {
	if p.peek().kind != eof {
		return p.fail()
	}
	return nil
}

// isCall reports whether the next tokens are a function name and an opening parenthesis.
func (p *parser) isCall(name string) bool {
	t, after := p.peek(), p.toks[min(p.i+1, len(p.toks)-1)]
	return t.kind == ident && t.text == name && after.kind == symbol && after.text == "("
}

func (p *parser) name(t token) (string, error) {
	if t.kind == ident {
		return t.text, nil
	}
	name, ok := p.ctx.Names[t.text]
	if !ok {
		return "", invalid("Invalid %s: An expression attribute name used in the document path is not defined; attribute name: %s", p.what, t.text)
	}
	p.ctx.usedNames[t.text] = true
	return name, nil
}

// nameToken consumes an attribute name or #name, or fails without consuming anything.
func (p *parser) nameToken() (token, error) {
	t := p.peek()
	if t.kind != ident && t.kind != namePlaceholder {
		return t, p.fail()
	}
	return p.next(), nil
}

func (p *parser) path() (attr.Path, error) {
	t, err := p.nameToken()
	if err != nil {
		return nil, err
	}
	first, err := p.name(t)
	if err != nil {
		return nil, err
	}
	path := attr.Path{{Name: first}}
	for {
		switch {
		case p.accept("."):
			t, err := p.nameToken()
			if err != nil {
				return nil, err
			}
			n, err := p.name(t)
			if err != nil {
				return nil, err
			}
			path = append(path, attr.Step{Name: n})
		case p.accept("["):
			index, err := strconv.Atoi(p.peek().text)
			if p.peek().kind != number || err != nil {
				return nil, p.fail()
			}
			p.next()
			if err := p.expect("]"); err != nil {
				return nil, err
			}
			path = append(path, attr.Step{Index: index, List: true})
		default:
			return path, nil
		}
	}
}

func (p *parser) value() (*ValueOperand, error) {
	t := p.peek()
	if t.kind != valuePlaceholder {
		return nil, p.fail()
	}
	p.next()
	v, ok := p.ctx.Values[t.text]
	if !ok {
		return nil, invalid("Invalid %s: An expression attribute value used in expression is not defined; attribute value: %s", p.what, t.text)
	}
	p.ctx.usedValues[t.text] = true
	return &ValueOperand{Value: v}, nil
}

// ParseCondition parses a condition or filter expression. what is ConditionExpression,
// FilterExpression or KeyConditionExpression, for error messages.
func ParseCondition(ctx *Context, what, src string) (Cond, error) {
	p, err := newParser(ctx, what, src)
	if err != nil {
		return nil, err
	}
	c, err := p.or()
	if err != nil {
		return nil, err
	}
	return c, p.end()
}

func (p *parser) or() (Cond, error) {
	left, err := p.and()
	for err == nil && p.keyword("OR") {
		p.next()
		var right Cond
		if right, err = p.and(); err == nil {
			left = &Or{left, right}
		}
	}
	return left, err
}

func (p *parser) and() (Cond, error) {
	left, err := p.not()
	for err == nil && p.keyword("AND") {
		p.next()
		var right Cond
		if right, err = p.not(); err == nil {
			left = &And{left, right}
		}
	}
	return left, err
}

func (p *parser) not() (Cond, error) {
	if p.keyword("NOT") {
		p.next()
		c, err := p.not()
		if err != nil {
			return nil, err
		}
		return &Not{c}, nil
	}
	return p.primary()
}

func (p *parser) primary() (Cond, error) {
	if p.accept("(") {
		c, err := p.or()
		if err != nil {
			return nil, err
		}
		return c, p.expect(")")
	}
	for _, fn := range []string{"attribute_exists", "attribute_not_exists", "attribute_type", "begins_with", "contains"} {
		if p.isCall(fn) {
			return p.function(fn)
		}
	}
	return p.comparison()
}

func (p *parser) function(name string) (Cond, error) {
	p.next()
	p.next() // The name and the opening parenthesis.
	path, err := p.path()
	if err != nil {
		return nil, err
	}
	f := &Func{Name: name, Path: path}
	if name != "attribute_exists" && name != "attribute_not_exists" {
		if err := p.expect(","); err != nil {
			return nil, err
		}
		if f.Arg, err = p.operand(); err != nil {
			return nil, err
		}
		if err := p.checkArg(f); err != nil {
			return nil, err
		}
	}
	return f, p.expect(")")
}

var typeNames = []string{attr.S, attr.N, attr.B, attr.SS, attr.NS, attr.BS, attr.M, attr.L, attr.Null, attr.Bool}

// checkArg rejects argument values a function can never accept.
func (p *parser) checkArg(f *Func) error {
	v, ok := f.Arg.(*ValueOperand)
	if !ok {
		return nil
	}
	kind := attr.Kind(v.Value)
	switch {
	case f.Name == "attribute_type" && (kind != attr.S || !slices.Contains(typeNames, *v.Value.S)):
		return invalid("Invalid %s: Invalid attribute type name found in type list", p.what)
	case f.Name == "begins_with" && kind != attr.S && kind != attr.B:
		return invalid("Invalid %s: Incorrect operand type for operator or function; operator or function: begins_with, operand type: %s", p.what, kind)
	}
	return nil
}

var comparators = []string{"=", "<>", "<", "<=", ">", ">="}

func (p *parser) comparison() (Cond, error) {
	left, err := p.operand()
	if err != nil {
		return nil, err
	}
	switch t := p.peek(); {
	case t.kind == symbol && slices.Contains(comparators, t.text):
		p.next()
		right, err := p.operand()
		if err != nil {
			return nil, err
		}
		return &Compare{Op: t.text, Left: left, Right: right}, nil
	case p.keyword("BETWEEN"):
		p.next()
		low, err := p.operand()
		if err != nil {
			return nil, err
		}
		if !p.keyword("AND") {
			return nil, p.fail()
		}
		p.next()
		high, err := p.operand()
		if err != nil {
			return nil, err
		}
		if err := p.checkBounds(low, high); err != nil {
			return nil, err
		}
		return &Between{Subject: left, Low: low, High: high}, nil
	case p.keyword("IN"):
		p.next()
		return p.in(left)
	}
	return nil, p.fail()
}

func (p *parser) checkBounds(low, high Operand) error {
	l, lok := low.(*ValueOperand)
	h, hok := high.(*ValueOperand)
	if !lok || !hok {
		return nil
	}
	if c, ok := attr.Compare(l.Value, h.Value); ok && c > 0 {
		return invalid("Invalid %s: The BETWEEN operator requires upper bound to be greater than or equal to lower bound", p.what)
	}
	return nil
}

func (p *parser) in(subject Operand) (Cond, error) {
	if err := p.expect("("); err != nil {
		return nil, err
	}
	c := &In{Subject: subject}
	for {
		o, err := p.operand()
		if err != nil {
			return nil, err
		}
		c.List = append(c.List, o)
		if !p.accept(",") {
			break
		}
	}
	if len(c.List) > maxInList {
		return nil, invalid("Invalid %s: The IN operator is provided with too many operands; number of operands: %d", p.what, len(c.List))
	}
	return c, p.expect(")")
}

func (p *parser) operand() (Operand, error) {
	switch t := p.peek(); {
	case t.kind == valuePlaceholder:
		return p.value()
	case p.isCall("size"):
		p.next()
		p.next()
		path, err := p.path()
		if err != nil {
			return nil, err
		}
		return &Size{Path: path}, p.expect(")")
	}
	path, err := p.path()
	if err != nil {
		return nil, err
	}
	return &PathOperand{Path: path}, nil
}

// ParseProjection parses a projection expression: paths separated by commas.
func ParseProjection(ctx *Context, src string) ([]attr.Path, error) {
	p, err := newParser(ctx, "ProjectionExpression", src)
	if err != nil {
		return nil, err
	}
	var out []attr.Path
	for {
		path, err := p.path()
		if err != nil {
			return nil, err
		}
		out = append(out, path)
		if !p.accept(",") {
			return out, p.end()
		}
	}
}
