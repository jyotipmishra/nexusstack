// Package partiql parses the PartiQL statements DynamoDB accepts: SELECT, INSERT, UPDATE and
// DELETE. Conditions become the same trees condition expressions use, so they evaluate alike.
package partiql

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/expr"
)

// Statement is a parsed statement.
type Statement struct {
	Kind       string      // SELECT, INSERT, UPDATE or DELETE.
	Table      string      // The table.
	Index      string      // For SELECT, an index to read, if any.
	Projection []attr.Path // For SELECT, the paths to return, or nil for every attribute.
	Where      expr.Cond   // The WHERE condition, or nil.
	Item       attr.Item   // For INSERT, the item.
	Set        []Assignment
	Remove     []attr.Path
	Returning  string // For UPDATE and DELETE: "", "ALL OLD", "ALL NEW", "MODIFIED OLD" or "MODIFIED NEW".
}

// Assignment is one SET path = value of an UPDATE.
type Assignment struct {
	Path  attr.Path
	Value Value
}

// Value is the right-hand side of an assignment: a path, a literal, a + or - of two values,
// or a function call such as list_append or set_add.
type Value struct {
	Path    attr.Path
	Literal *attr.Value
	Op      string // "+" or "-" when the value is arithmetic.
	Func    string
	Args    []Value
}

// Error is a statement that can't be parsed or used. DynamoDB reports it as a validation error.
type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

func malformed(format string, args ...any) error {
	return &Error{Message: "Statement wasn't well formed, can't be processed: " + fmt.Sprintf(format, args...)}
}

type kind int

const (
	eof       kind = iota
	word           // A bare identifier or keyword.
	quoted         // A "quoted identifier".
	str            // A 'string'.
	number         // A numeric literal.
	symbol         // Punctuation.
	parameter      // ?
)

type token struct {
	kind kind
	text string
	pos  int
}

func isWordStart(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isDigit(c byte) bool     { return c >= '0' && c <= '9' }

// quotedText reads a quoted run that starts at s[i], where a doubled quote stands for one.
func quotedText(s string, i int) (string, int, bool) {
	q := s[i]
	var b strings.Builder
	for i++; i < len(s); i++ {
		if s[i] != q {
			b.WriteByte(s[i])
			continue
		}
		if i+1 < len(s) && s[i+1] == q {
			b.WriteByte(q)
			i++
			continue
		}
		return b.String(), i + 1, true
	}
	return "", i, false
}

func lex(s string) ([]token, error) {
	var out []token
	for i := 0; i < len(s); {
		c := s[i]
		start := i
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
			continue
		case c == '"' || c == '\'':
			text, end, ok := quotedText(s, i)
			if !ok {
				return nil, malformed("unterminated quote at position %d", start)
			}
			k := quoted
			if c == '\'' {
				k = str
			}
			out = append(out, token{k, text, start})
			i = end
			continue
		case isWordStart(c):
			for i < len(s) && (isWordStart(s[i]) || isDigit(s[i])) {
				i++
			}
			out = append(out, token{word, s[start:i], start})
			continue
		case isDigit(c):
			for i < len(s) && (isDigit(s[i]) || s[i] == '.' || s[i] == 'e' || s[i] == 'E' ||
				(s[i] == '-' || s[i] == '+') && (s[i-1] == 'e' || s[i-1] == 'E')) {
				i++
			}
			out = append(out, token{number, s[start:i], start})
			continue
		case c == '?':
			out = append(out, token{parameter, "?", start})
			i++
			continue
		}
		for _, sym := range []string{"<<", ">>", "<>", "!=", "<=", ">=", "(", ")", "[", "]", "{", "}", ",", ".", ":", "=", "<", ">", "+", "-", "*"} {
			if strings.HasPrefix(s[i:], sym) {
				out = append(out, token{symbol, sym, i})
				i += len(sym)
				break
			}
		}
		if i == start {
			return nil, malformed("unexpected character %q at position %d", string(c), start)
		}
	}
	return append(out, token{eof, "", len(s)}), nil
}

type parser struct {
	toks   []token
	i      int
	params []attr.Value
	used   int
}

// Parse parses a statement, substituting params for its ? placeholders in order.
func Parse(src string, params []attr.Value) (*Statement, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, params: params}
	var st *Statement
	switch {
	case p.keyword("SELECT"):
		st, err = p.selectStatement()
	case p.keyword("INSERT"):
		st, err = p.insert()
	case p.keyword("UPDATE"):
		st, err = p.update()
	case p.keyword("DELETE"):
		st, err = p.deleteStatement()
	default:
		return nil, p.unexpected()
	}
	if err != nil {
		return nil, err
	}
	if p.peek().kind != eof {
		return nil, p.unexpected()
	}
	if p.used != len(params) {
		return nil, &Error{Message: "Number of parameters in request and statement don't match."}
	}
	return st, nil
}

func (p *parser) peek() token { return p.toks[p.i] }

func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != eof {
		p.i++
	}
	return t
}

func (p *parser) unexpected() error {
	t := p.peek()
	if t.kind == eof {
		return malformed("unexpected end of statement")
	}
	return malformed("unexpected token %q at position %d", t.text, t.pos)
}

// keyword consumes a keyword, ignoring case.
func (p *parser) keyword(words ...string) bool {
	for k, w := range words {
		t := p.toks[min(p.i+k, len(p.toks)-1)]
		if t.kind != word || !strings.EqualFold(t.text, w) {
			return false
		}
	}
	p.i += len(words)
	return true
}

func (p *parser) expectKeyword(words ...string) error {
	if !p.keyword(words...) {
		return p.unexpected()
	}
	return nil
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
		return p.unexpected()
	}
	return nil
}

// name reads an identifier, bare or quoted.
func (p *parser) name() (string, error) {
	t := p.peek()
	if t.kind != word && t.kind != quoted {
		return "", p.unexpected()
	}
	p.i++
	return t.text, nil
}

// path reads a document path such as "a".b[2].
func (p *parser) path() (attr.Path, error) {
	first, err := p.name()
	if err != nil {
		return nil, err
	}
	path := attr.Path{{Name: first}}
	for {
		switch {
		case p.accept("."):
			n, err := p.name()
			if err != nil {
				return nil, err
			}
			path = append(path, attr.Step{Name: n})
		case p.accept("["):
			t := p.next()
			index, err := strconv.Atoi(t.text)
			if t.kind != number || err != nil || index < 0 {
				p.i--
				return nil, p.unexpected()
			}
			if err := p.expect("]"); err != nil {
				return nil, err
			}
			path = append(path, attr.Step{Index: index, List: true})
		default:
			return path, nil
		}
	}
}

// literal reads a value: a string, number, boolean, NULL, ? parameter, map, list or set.
func (p *parser) literal() (attr.Value, error) {
	t := p.peek()
	switch {
	case t.kind == str:
		p.i++
		s := t.text
		return attr.Value{S: &s}, nil
	case t.kind == number || t.kind == symbol && t.text == "-" && p.toks[p.i+1].kind == number:
		text := p.next().text
		if text == "-" {
			text += p.next().text
		}
		n, err := attr.ParseNumber(text)
		if err != nil {
			return attr.Value{}, &Error{Message: err.Error()}
		}
		s := n.String()
		return attr.Value{N: &s}, nil
	case t.kind == parameter:
		p.i++
		if p.used >= len(p.params) {
			return attr.Value{}, &Error{Message: "Number of parameters in request and statement don't match."}
		}
		p.used++
		return p.params[p.used-1], nil
	case p.keyword("TRUE"):
		b := true
		return attr.Value{BOOL: &b}, nil
	case p.keyword("FALSE"):
		b := false
		return attr.Value{BOOL: &b}, nil
	case p.keyword("NULL"):
		b := true
		return attr.Value{NULL: &b}, nil
	case p.accept("{"):
		return p.mapLiteral()
	case p.accept("["):
		items, err := p.values("]")
		return attr.Value{L: items}, err
	case p.accept("<<"):
		items, err := p.values(">>")
		if err != nil {
			return attr.Value{}, err
		}
		return setOf(items)
	}
	return attr.Value{}, p.unexpected()
}

func (p *parser) mapLiteral() (attr.Value, error) {
	m := attr.Item{}
	if p.accept("}") {
		return attr.Value{M: m}, nil
	}
	for {
		t := p.next()
		if t.kind != str {
			p.i--
			return attr.Value{}, p.unexpected()
		}
		if err := p.expect(":"); err != nil {
			return attr.Value{}, err
		}
		v, err := p.literal()
		if err != nil {
			return attr.Value{}, err
		}
		m[t.text] = v
		if p.accept("}") {
			return attr.Value{M: m}, nil
		}
		if err := p.expect(","); err != nil {
			return attr.Value{}, err
		}
	}
}

// values reads literals separated by commas, up to the closing symbol.
func (p *parser) values(closing string) ([]attr.Value, error) {
	out := []attr.Value{}
	if p.accept(closing) {
		return out, nil
	}
	for {
		v, err := p.literal()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		if p.accept(closing) {
			return out, nil
		}
		if err := p.expect(","); err != nil {
			return nil, err
		}
	}
}

// setOf turns <<...>> into a string, number or binary set; its members must share a type.
func setOf(items []attr.Value) (attr.Value, error) {
	var v attr.Value
	for _, item := range items {
		switch {
		case item.S != nil && v.NS == nil && v.BS == nil:
			v.SS = append(v.SS, *item.S)
		case item.N != nil && v.SS == nil && v.BS == nil:
			v.NS = append(v.NS, *item.N)
		case item.B != nil && v.SS == nil && v.NS == nil:
			v.BS = append(v.BS, item.B)
		default:
			return attr.Value{}, &Error{Message: "A set's members must all be strings, all numbers or all binaries"}
		}
	}
	if len(items) == 0 {
		return attr.Value{}, &Error{Message: "A set can't be empty"}
	}
	return v, nil
}

// table reads FROM "table" or "table"."index".
func (p *parser) table(st *Statement, allowIndex bool) error {
	var err error
	if st.Table, err = p.name(); err != nil {
		return err
	}
	if allowIndex && p.accept(".") {
		st.Index, err = p.name()
	}
	return err
}

func (p *parser) selectStatement() (*Statement, error) {
	st := &Statement{Kind: "SELECT"}
	if !p.accept("*") {
		for {
			path, err := p.path()
			if err != nil {
				return nil, err
			}
			st.Projection = append(st.Projection, path)
			if !p.accept(",") {
				break
			}
		}
	}
	if err := p.expectKeyword("FROM"); err != nil {
		return nil, err
	}
	if err := p.table(st, true); err != nil {
		return nil, err
	}
	return st, p.where(st, false)
}

func (p *parser) where(st *Statement, required bool) error {
	if !p.keyword("WHERE") {
		if required {
			return p.unexpected()
		}
		return nil
	}
	var err error
	st.Where, err = p.or()
	return err
}

func (p *parser) insert() (*Statement, error) {
	st := &Statement{Kind: "INSERT"}
	if err := p.expectKeyword("INTO"); err != nil {
		return nil, err
	}
	if err := p.table(st, false); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("VALUE"); err != nil {
		return nil, err
	}
	v, err := p.literal()
	if err != nil {
		return nil, err
	}
	if v.M == nil {
		return nil, &Error{Message: "The value to insert must be a map, such as {'pk': 'a'}"}
	}
	st.Item = v.M
	return st, nil
}

func (p *parser) update() (*Statement, error) {
	st := &Statement{Kind: "UPDATE"}
	if err := p.table(st, false); err != nil {
		return nil, err
	}
	for {
		switch {
		case p.keyword("SET"):
			path, err := p.path()
			if err != nil {
				return nil, err
			}
			if err := p.expect("="); err != nil {
				return nil, err
			}
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			st.Set = append(st.Set, Assignment{path, v})
		case p.keyword("REMOVE"):
			path, err := p.path()
			if err != nil {
				return nil, err
			}
			st.Remove = append(st.Remove, path)
		default:
			if len(st.Set)+len(st.Remove) == 0 {
				return nil, p.unexpected()
			}
			if err := p.where(st, true); err != nil {
				return nil, err
			}
			return st, p.returning(st)
		}
	}
}

func (p *parser) deleteStatement() (*Statement, error) {
	st := &Statement{Kind: "DELETE"}
	if err := p.expectKeyword("FROM"); err != nil {
		return nil, err
	}
	if err := p.table(st, false); err != nil {
		return nil, err
	}
	if err := p.where(st, true); err != nil {
		return nil, err
	}
	return st, p.returning(st)
}

// returning reads RETURNING ALL|MODIFIED OLD|NEW *.
func (p *parser) returning(st *Statement) error {
	if !p.keyword("RETURNING") {
		return nil
	}
	for _, r := range []string{"ALL OLD", "ALL NEW", "MODIFIED OLD", "MODIFIED NEW"} {
		if p.keyword(strings.Fields(r)...) {
			st.Returning = r
			return p.expect("*")
		}
	}
	return p.unexpected()
}

// value reads an assignment's value: operands joined by + or -, left to right.
func (p *parser) value() (Value, error) {
	left, err := p.term()
	if err != nil {
		return Value{}, err
	}
	for {
		var op string
		switch {
		case p.accept("+"):
			op = "+"
		case p.accept("-"):
			op = "-"
		default:
			return left, nil
		}
		right, err := p.term()
		if err != nil {
			return Value{}, err
		}
		left = Value{Op: op, Args: []Value{left, right}}
	}
}

var setFunctions = []string{"list_append", "set_add", "set_delete", "if_not_exists"}

func (p *parser) term() (Value, error) {
	t := p.peek()
	if t.kind == word && p.toks[p.i+1].kind == symbol && p.toks[p.i+1].text == "(" {
		name := strings.ToLower(t.text)
		found := false
		for _, f := range setFunctions {
			found = found || f == name
		}
		if !found {
			return Value{}, malformed("unknown function %s", t.text)
		}
		p.i += 2
		v := Value{Func: name}
		for {
			arg, err := p.value()
			if err != nil {
				return Value{}, err
			}
			v.Args = append(v.Args, arg)
			if p.accept(")") {
				break
			}
			if err := p.expect(","); err != nil {
				return Value{}, err
			}
		}
		if len(v.Args) != 2 {
			return Value{}, malformed("%s takes 2 arguments", name)
		}
		return v, nil
	}
	if t.kind == word && !isKeywordLiteral(t.text) || t.kind == quoted {
		path, err := p.path()
		return Value{Path: path}, err
	}
	lit, err := p.literal()
	return Value{Literal: &lit}, err
}

func isKeywordLiteral(s string) bool {
	switch strings.ToUpper(s) {
	case "TRUE", "FALSE", "NULL":
		return true
	}
	return false
}

func (p *parser) or() (expr.Cond, error) {
	left, err := p.and()
	for err == nil && p.keyword("OR") {
		var right expr.Cond
		if right, err = p.and(); err == nil {
			left = &expr.Or{Left: left, Right: right}
		}
	}
	return left, err
}

func (p *parser) and() (expr.Cond, error) {
	left, err := p.not()
	for err == nil && p.keyword("AND") {
		var right expr.Cond
		if right, err = p.not(); err == nil {
			left = &expr.And{Left: left, Right: right}
		}
	}
	return left, err
}

func (p *parser) not() (expr.Cond, error) {
	if p.keyword("NOT") {
		c, err := p.not()
		if err != nil {
			return nil, err
		}
		return &expr.Not{Cond: c}, nil
	}
	return p.primary()
}

var conditionFunctions = []string{"begins_with", "contains", "attribute_type"}

func (p *parser) primary() (expr.Cond, error) {
	if p.accept("(") {
		c, err := p.or()
		if err != nil {
			return nil, err
		}
		return c, p.expect(")")
	}
	t := p.peek()
	if t.kind == word && p.toks[p.i+1].kind == symbol && p.toks[p.i+1].text == "(" && !strings.EqualFold(t.text, "size") {
		return p.function()
	}
	left, err := p.operand()
	if err != nil {
		return nil, err
	}
	return p.comparison(left)
}

func (p *parser) function() (expr.Cond, error) {
	name := strings.ToLower(p.next().text)
	found := false
	for _, f := range conditionFunctions {
		found = found || f == name
	}
	if !found {
		p.i--
		return nil, malformed("unknown function %s", p.peek().text)
	}
	p.i++ // The opening parenthesis.
	path, err := p.path()
	if err != nil {
		return nil, err
	}
	if err := p.expect(","); err != nil {
		return nil, err
	}
	arg, err := p.literal()
	if err != nil {
		return nil, err
	}
	return &expr.Func{Name: name, Path: path, Arg: &expr.ValueOperand{Value: arg}}, p.expect(")")
}

// operand reads a path, a literal, or size(path).
func (p *parser) operand() (expr.Operand, error) {
	t := p.peek()
	if t.kind == word && strings.EqualFold(t.text, "size") && p.toks[p.i+1].text == "(" {
		p.i += 2
		path, err := p.path()
		if err != nil {
			return nil, err
		}
		return &expr.Size{Path: path}, p.expect(")")
	}
	if t.kind == word && !isKeywordLiteral(t.text) || t.kind == quoted {
		path, err := p.path()
		return &expr.PathOperand{Path: path}, err
	}
	v, err := p.literal()
	return &expr.ValueOperand{Value: v}, err
}

func (p *parser) comparison(left expr.Operand) (expr.Cond, error) {
	t := p.peek()
	switch {
	case t.kind == symbol && (t.text == "=" || t.text == "<>" || t.text == "!=" || t.text == "<" || t.text == "<=" || t.text == ">" || t.text == ">="):
		p.i++
		right, err := p.operand()
		if err != nil {
			return nil, err
		}
		op := t.text
		if op == "!=" {
			op = "<>"
		}
		return &expr.Compare{Op: op, Left: left, Right: right}, nil
	case p.keyword("BETWEEN"):
		low, err := p.operand()
		if err != nil {
			return nil, err
		}
		if err := p.expectKeyword("AND"); err != nil {
			return nil, err
		}
		high, err := p.operand()
		if err != nil {
			return nil, err
		}
		return &expr.Between{Subject: left, Low: low, High: high}, nil
	case p.keyword("IN"):
		closing := "]"
		if p.accept("(") {
			closing = ")"
		} else if err := p.expect("["); err != nil {
			return nil, err
		}
		items, err := p.values(closing)
		if err != nil {
			return nil, err
		}
		in := &expr.In{Subject: left}
		for _, v := range items {
			in.List = append(in.List, &expr.ValueOperand{Value: v})
		}
		return in, nil
	case p.keyword("IS"):
		negate := p.keyword("NOT")
		path, ok := left.(*expr.PathOperand)
		var c expr.Cond
		switch {
		case !ok:
			return nil, malformed("IS needs an attribute on its left")
		case p.keyword("MISSING"):
			c = &expr.Func{Name: "attribute_not_exists", Path: path.Path}
		case p.keyword("NULL"):
			c = &expr.Func{Name: "attribute_type", Path: path.Path, Arg: &expr.ValueOperand{Value: attr.Value{S: ptr(attr.Null)}}}
		default:
			return nil, p.unexpected()
		}
		if negate {
			c = &expr.Not{Cond: c}
		}
		return c, nil
	}
	return nil, p.unexpected()
}

func ptr[T any](v T) *T { return &v }
