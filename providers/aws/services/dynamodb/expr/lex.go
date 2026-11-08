// Package expr parses and evaluates DynamoDB expressions: condition, filter, key condition,
// projection and update expressions, with their #name and :value placeholders.
package expr

import (
	"fmt"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

type kind int

const (
	eof kind = iota
	ident
	namePlaceholder
	valuePlaceholder
	number
	symbol
)

type token struct {
	kind kind
	text string
	pos  int
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' }
func isDigit(c byte) bool  { return c >= '0' && c <= '9' }

// lex splits an expression into tokens. what names the expression, for error messages.
func lex(what, s string) ([]token, error) {
	var out []token
	for i := 0; i < len(s); {
		c := s[i]
		start := i
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
			continue
		case c == '#' || c == ':':
			i++
			for i < len(s) && (isLetter(s[i]) || isDigit(s[i])) {
				i++
			}
			if i == start+1 {
				return nil, syntaxError(what, s, string(c), start)
			}
			k := namePlaceholder
			if c == ':' {
				k = valuePlaceholder
			}
			out = append(out, token{k, s[start:i], start})
			continue
		case isLetter(c):
			for i < len(s) && (isLetter(s[i]) || isDigit(s[i])) {
				i++
			}
			out = append(out, token{ident, s[start:i], start})
			continue
		case isDigit(c):
			for i < len(s) && isDigit(s[i]) {
				i++
			}
			out = append(out, token{number, s[start:i], start})
			continue
		}
		for _, sym := range []string{"<>", "<=", ">=", "(", ")", "[", "]", ",", ".", "=", "<", ">", "+", "-"} {
			if strings.HasPrefix(s[i:], sym) {
				out = append(out, token{symbol, sym, i})
				i += len(sym)
				break
			}
		}
		if i == start {
			return nil, syntaxError(what, s, string(c), start)
		}
	}
	return append(out, token{eof, "<EOF>", len(s)}), nil
}

// syntaxError reports the token where parsing failed and the text just before it.
func syntaxError(what, s, tok string, pos int) error {
	near := s[max(0, pos-10):min(len(s), pos+len(tok))]
	if tok == "<EOF>" {
		near = s[max(0, pos-10):]
	}
	return invalid("Invalid %s: Syntax error; token: %q, near: %q", what, tok, near)
}

func invalid(format string, args ...any) error {
	return &attr.Error{Message: fmt.Sprintf(format, args...)}
}
