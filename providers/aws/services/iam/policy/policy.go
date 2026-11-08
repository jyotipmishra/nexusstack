// Package policy parses and validates IAM policy documents, applying the rules AWS does.
// It parses into a structure rather than only checking, so permission checks can use it.
package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Kind is the type of document, which decides what it may contain.
type Kind int

// Kinds of policy document.
const (
	// Identity policies attach to users and roles. They name resources, never principals.
	Identity Kind = iota
	// Trust policies say who may assume a role. They name principals.
	Trust
	// ResourceBased policies attach to a resource, such as a DynamoDB table. They name both
	// principals and resources.
	ResourceBased
)

// Size limits AWS applies, counted without whitespace.
const (
	MaxManaged = 6144
	MaxInline  = 10240
	MaxTrust   = 2048
)

var action = regexp.MustCompile(`^(\*|[a-zA-Z0-9-]+:[a-zA-Z0-9*?]+)$`)

// Statement is one statement of a policy. Lists are normalized, so a single string becomes a
// one-item list. A principal of "*" is the key "*" with no values.
type Statement struct {
	Sid          string
	Effect       string
	Action       []string
	NotAction    []string
	Resource     []string
	NotResource  []string
	Principal    map[string][]string
	NotPrincipal map[string][]string
	Condition    map[string]map[string][]string
}

// Document is a parsed policy.
type Document struct {
	Version   string
	Statement []Statement
}

// Error is a reason a document is invalid. The IAM service reports it as MalformedPolicyDocument.
type Error struct{ Reason string }

func (e *Error) Error() string { return e.Reason }

func malformed(format string, args ...any) error {
	return &Error{Reason: fmt.Sprintf(format, args...)}
}

// Parse validates a document of the given kind, and returns it parsed.
func Parse(doc string, kind Kind, maxChars int) (*Document, error) {
	if n := strings.IndexFunc(doc, func(r rune) bool { return !unicode.IsSpace(r) }); n < 0 {
		return nil, malformed("The policy document is empty")
	}
	size := 0
	for _, r := range doc {
		if !unicode.IsSpace(r) {
			size++
		}
	}
	if size > maxChars {
		return nil, malformed("The policy document is %d characters, over the limit of %d, not counting whitespace", size, maxChars)
	}
	var raw map[string]json.RawMessage
	dec := json.NewDecoder(strings.NewReader(doc))
	if err := dec.Decode(&raw); err != nil || dec.More() {
		return nil, malformed("The policy document must be a single JSON object")
	}
	d := &Document{}
	for key, value := range raw {
		var err error
		switch key {
		case "Version":
			err = json.Unmarshal(value, &d.Version)
			if err == nil && d.Version != "2012-10-17" && d.Version != "2008-10-17" {
				err = malformed("Version must be 2012-10-17 or 2008-10-17")
			}
		case "Id":
			var id string
			err = json.Unmarshal(value, &id)
		case "Statement":
			d.Statement, err = statements(value, kind)
		default:
			err = malformed("The policy has an unknown element %q", key)
		}
		if err != nil {
			return nil, asMalformed(err, key)
		}
	}
	if len(d.Statement) == 0 {
		return nil, malformed("The policy must contain at least one statement")
	}
	return d, nil
}

// asMalformed keeps a validation reason, and turns a JSON type error into one naming the element.
func asMalformed(err error, element string) error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return malformed("The policy element %s has the wrong type", element)
}

func statements(raw json.RawMessage, kind Kind) ([]Statement, error) {
	var list []json.RawMessage
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		list = []json.RawMessage{raw}
	} else if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	out := make([]Statement, 0, len(list))
	for i, item := range list {
		s, err := statement(item, kind) // Its errors are always validation reasons.
		if err != nil {
			return nil, malformed("Statement %d: %s", i+1, err.Error())
		}
		out = append(out, s)
	}
	return out, nil
}

// stringList accepts a string or a list of strings.
func stringList(raw json.RawMessage) ([]string, error) {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return nil, err
	}
	if len(many) == 0 {
		return nil, malformed("a list must not be empty")
	}
	return many, nil
}

// conditionValues accepts strings, numbers and booleans, singly or in a list.
func conditionValues(raw json.RawMessage) ([]string, error) {
	var value any
	_ = json.Unmarshal(raw, &value) // raw came from a document that already parsed.
	many, isList := value.([]any)
	if !isList {
		many = []any{value}
	}
	out := make([]string, 0, len(many))
	for _, v := range many {
		switch v := v.(type) {
		case string:
			out = append(out, v)
		case bool:
			out = append(out, strconv.FormatBool(v))
		case float64:
			out = append(out, strconv.FormatFloat(v, 'f', -1, 64))
		default:
			return nil, malformed("a condition value must be a string, number or boolean")
		}
	}
	return out, nil
}

func principals(raw json.RawMessage) (map[string][]string, error) {
	var star string
	if json.Unmarshal(raw, &star) == nil {
		if star != "*" {
			return nil, malformed(`a principal must be "*" or an object such as {"AWS": "arn"}`)
		}
		return map[string][]string{"*": nil}, nil
	}
	var byType map[string]json.RawMessage
	if err := json.Unmarshal(raw, &byType); err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for typ, values := range byType {
		switch typ {
		case "AWS", "Service", "Federated", "CanonicalUser":
		default:
			return nil, malformed("unknown principal type %q", typ)
		}
		list, err := stringList(values)
		if err != nil {
			return nil, err
		}
		out[typ] = list
	}
	return out, nil
}

func statement(raw json.RawMessage, kind Kind) (Statement, error) {
	var s Statement
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return s, malformed("each statement must be an object")
	}
	for key, value := range fields {
		var err error
		switch key {
		case "Sid":
			err = json.Unmarshal(value, &s.Sid)
		case "Effect":
			err = json.Unmarshal(value, &s.Effect)
		case "Action":
			s.Action, err = stringList(value)
		case "NotAction":
			s.NotAction, err = stringList(value)
		case "Resource":
			s.Resource, err = stringList(value)
		case "NotResource":
			s.NotResource, err = stringList(value)
		case "Principal":
			s.Principal, err = principals(value)
		case "NotPrincipal":
			s.NotPrincipal, err = principals(value)
		case "Condition":
			s.Condition, err = conditions(value)
		default:
			err = malformed("unknown element %q", key)
		}
		if err != nil {
			return s, asMalformed(err, key)
		}
	}
	return s, check(s, kind)
}

func conditions(raw json.RawMessage) (map[string]map[string][]string, error) {
	var byOperator map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &byOperator); err != nil {
		return nil, err
	}
	out := map[string]map[string][]string{}
	for op, keys := range byOperator {
		out[op] = map[string][]string{}
		for key, values := range keys {
			list, err := conditionValues(values)
			if err != nil {
				return nil, err
			}
			out[op][key] = list
		}
	}
	return out, nil
}

// check applies the rules about which elements a statement needs.
func check(s Statement, kind Kind) error {
	if s.Effect != "Allow" && s.Effect != "Deny" {
		return malformed(`Effect must be "Allow" or "Deny"`)
	}
	if (s.Action == nil) == (s.NotAction == nil) {
		return malformed("exactly one of Action or NotAction is required")
	}
	for _, a := range append(append([]string{}, s.Action...), s.NotAction...) {
		if !action.MatchString(a) {
			return malformed("%q isn't a valid action, such as s3:GetObject", a)
		}
	}
	hasPrincipal := s.Principal != nil || s.NotPrincipal != nil
	hasResource := s.Resource != nil || s.NotResource != nil
	switch kind {
	case Trust:
		if !hasPrincipal {
			return malformed("a trust policy statement needs a Principal")
		}
	case ResourceBased:
		if !hasPrincipal {
			return malformed("a resource-based policy statement needs a Principal")
		}
		if !hasResource {
			return malformed("a statement needs a Resource or NotResource")
		}
	default:
		if hasPrincipal {
			return malformed("an identity policy can't name a Principal")
		}
		if !hasResource {
			return malformed("a statement needs a Resource or NotResource")
		}
	}
	if s.Resource != nil && s.NotResource != nil {
		return malformed("a statement can't have both Resource and NotResource")
	}
	if s.Principal != nil && s.NotPrincipal != nil {
		return malformed("a statement can't have both Principal and NotPrincipal")
	}
	return nil
}
