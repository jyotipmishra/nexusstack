package dynamodb

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

// The parameters that predate expressions are translated into expressions with generated
// placeholders, so they share one parser and evaluator. AWS forbids mixing the two styles in
// a request, so the generated placeholders can't collide with the caller's.

// legacyIn holds a request's legacy parameters. Fields an operation doesn't have stay empty.
type legacyIn struct {
	expected            map[string]gen.ExpectedAttributeValue
	filter              map[string]gen.Condition
	filterName          string // QueryFilter or ScanFilter.
	keyConditions       map[string]gen.Condition
	attributesToGet     []string
	attributeUpdates    map[string]gen.AttributeValueUpdate
	conditionalOperator string
}

// exprOut points at a request's expression parameters. Nil pointers are parameters the
// operation doesn't have.
type exprOut struct {
	condition, filter, keyCondition, projection, update *string
	names                                               *map[string]string
	values                                              *map[string]gen.AttributeValue
}

// legacyBuilder collects the generated placeholders.
type legacyBuilder struct {
	names  map[string]string
	values map[string]gen.AttributeValue
}

func (b *legacyBuilder) name(attribute string) string {
	k := "#legacy" + strconv.Itoa(len(b.names))
	b.names[k] = attribute
	return k
}

func (b *legacyBuilder) value(v gen.AttributeValue) string {
	k := ":legacy" + strconv.Itoa(len(b.values))
	b.values[k] = v
	return k
}

// translateLegacy rewrites legacy parameters as expressions.
func translateLegacy(in legacyIn, out exprOut) error {
	var legacy, modern []string
	for _, p := range []struct {
		name string
		set  bool
	}{
		{"Expected", in.expected != nil}, {in.filterName, in.filter != nil}, {"KeyConditions", in.keyConditions != nil},
		{"AttributesToGet", in.attributesToGet != nil}, {"AttributeUpdates", in.attributeUpdates != nil}, {"ConditionalOperator", in.conditionalOperator != ""},
	} {
		if p.set {
			legacy = append(legacy, p.name)
		}
	}
	for _, p := range []struct {
		name string
		set  bool
	}{
		{"ConditionExpression", out.condition != nil && *out.condition != ""}, {"FilterExpression", out.filter != nil && *out.filter != ""},
		{"KeyConditionExpression", out.keyCondition != nil && *out.keyCondition != ""}, {"ProjectionExpression", out.projection != nil && *out.projection != ""},
		{"UpdateExpression", out.update != nil && *out.update != ""}, {"ExpressionAttributeNames", *out.names != nil}, {"ExpressionAttributeValues", out.values != nil && *out.values != nil},
	} {
		if p.set {
			modern = append(modern, p.name)
		}
	}
	if len(legacy) == 0 {
		return nil
	}
	if len(modern) > 0 {
		return validation("Can not use both expression and non-expression parameters in the same request: Non-expression parameters: {%s} Expression parameters: {%s}", strings.Join(legacy, ", "), strings.Join(modern, ", "))
	}
	b := &legacyBuilder{names: map[string]string{}, values: map[string]gen.AttributeValue{}}
	var err error
	switch {
	case in.expected != nil || (in.conditionalOperator != "" && out.condition != nil):
		*out.condition, err = b.expected(in.expected, in.conditionalOperator)
	case in.filter != nil || in.conditionalOperator != "":
		*out.filter, err = b.conditions(in.filter, in.conditionalOperator)
	}
	if err != nil {
		return err
	}
	if in.keyConditions != nil {
		if *out.keyCondition, err = b.conditions(in.keyConditions, ""); err != nil {
			return err
		}
	}
	if in.attributesToGet != nil {
		if *out.projection, err = b.projection(in.attributesToGet); err != nil {
			return err
		}
	}
	if in.attributeUpdates != nil {
		if *out.update, err = b.updates(in.attributeUpdates); err != nil {
			return err
		}
	}
	if len(b.names) > 0 {
		*out.names = b.names
	}
	if len(b.values) > 0 && out.values != nil {
		*out.values = b.values
	}
	return nil
}

// comparison is one legacy ComparisonOperator: its number of arguments (-1 for one or more)
// and how to write it as an expression.
type comparison struct {
	args  int
	write func(path string, values []string) string
}

func infix(op string) comparison {
	return comparison{1, func(p string, v []string) string { return p + " " + op + " " + v[0] }}
}

func function(format string, args int) comparison {
	return comparison{args, func(p string, v []string) string {
		if args == 0 {
			return fmt.Sprintf(format, p)
		}
		return fmt.Sprintf(format, p, v[0])
	}}
}

var comparisons = map[string]comparison{
	"EQ": infix("="), "NE": infix("<>"), "LE": infix("<="), "LT": infix("<"), "GE": infix(">="), "GT": infix(">"),
	"NOT_NULL": function("attribute_exists(%s)", 0), "NULL": function("attribute_not_exists(%s)", 0),
	"CONTAINS": function("contains(%s, %s)", 1), "NOT_CONTAINS": function("NOT contains(%s, %s)", 1),
	"BEGINS_WITH": function("begins_with(%s, %s)", 1),
	"BETWEEN":     {2, func(p string, v []string) string { return p + " BETWEEN " + v[0] + " AND " + v[1] }},
	"IN":          {-1, func(p string, v []string) string { return p + " IN (" + strings.Join(v, ", ") + ")" }},
}

// compare writes one attribute's legacy condition.
func (b *legacyBuilder) compare(attribute, op string, list []gen.AttributeValue) (string, error) {
	c, ok := comparisons[op]
	if !ok {
		return "", validation("1 validation error detected: Value '%s' at 'comparisonOperator' failed to satisfy constraint: Member must satisfy enum value set: [IN, NULL, BETWEEN, LT, NOT_CONTAINS, EQ, GT, NOT_NULL, NE, LE, BEGINS_WITH, GE, CONTAINS]", op)
	}
	if c.args >= 0 && len(list) != c.args || c.args < 0 && len(list) == 0 {
		return "", validation("One or more parameter values were invalid: Invalid number of argument(s) for the %s ComparisonOperator", op)
	}
	values := make([]string, len(list))
	for i, v := range list {
		values[i] = b.value(v)
	}
	return c.write(b.name(attribute), values), nil
}

// join combines conditions with ConditionalOperator, AND unless it says OR.
func join(parts []string, op string) (string, error) {
	switch {
	case op != "" && op != "AND" && op != "OR":
		return "", validation("1 validation error detected: Value '%s' at 'conditionalOperator' failed to satisfy constraint: Member must satisfy enum value set: [OR, AND]", op)
	case op != "" && len(parts) < 2:
		return "", validation("One or more parameter values were invalid: ConditionalOperator can only be used when Filter or Expected has two or more elements")
	case op == "":
		op = "AND"
	}
	return strings.Join(parts, " "+op+" "), nil
}

// expected writes the Expected parameter as a condition expression.
func (b *legacyBuilder) expected(expected map[string]gen.ExpectedAttributeValue, op string) (string, error) {
	var parts []string
	for _, name := range slices.Sorted(maps.Keys(expected)) {
		e := expected[name]
		exists := e.Exists == nil || *e.Exists
		switch {
		case e.ComparisonOperator != "" && (e.Value != nil || e.Exists != nil):
			return "", validation("One or more parameter values were invalid: Value and Exists cannot be used with ComparisonOperator for Attribute: %s", name)
		case e.ComparisonOperator != "":
			part, err := b.compare(name, e.ComparisonOperator, e.AttributeValueList)
			if err != nil {
				return "", err
			}
			parts = append(parts, part)
		case exists && e.Value == nil:
			return "", validation("One or more parameter values were invalid: Exists is set to TRUE for attribute (%s), Value must also be set", name)
		case !exists && e.Value != nil:
			return "", validation("One or more parameter values were invalid: Value cannot be used when Exists is false for attribute (%s)", name)
		case exists:
			parts = append(parts, b.name(name)+" = "+b.value(*e.Value))
		default:
			parts = append(parts, "attribute_not_exists("+b.name(name)+")")
		}
	}
	return join(parts, op)
}

// conditions writes a filter or key conditions as an expression.
func (b *legacyBuilder) conditions(conds map[string]gen.Condition, op string) (string, error) {
	var parts []string
	for _, name := range slices.Sorted(maps.Keys(conds)) {
		part, err := b.compare(name, conds[name].ComparisonOperator, conds[name].AttributeValueList)
		if err != nil {
			return "", err
		}
		parts = append(parts, part)
	}
	return join(parts, op)
}

// projection writes AttributesToGet as a projection expression.
func (b *legacyBuilder) projection(names []string) (string, error) {
	var parts []string
	for i, name := range names {
		if slices.Contains(names[:i], name) {
			return "", validation("One or more parameter values were invalid: Duplicate value in attribute name: %s", name)
		}
		parts = append(parts, b.name(name))
	}
	return strings.Join(parts, ", "), nil
}

// updates writes AttributeUpdates as an update expression.
func (b *legacyBuilder) updates(updates map[string]gen.AttributeValueUpdate) (string, error) {
	var set, remove, add, del []string
	for _, name := range slices.Sorted(maps.Keys(updates)) {
		u := updates[name]
		switch {
		case u.Action == "PUT" || u.Action == "":
			if u.Value == nil {
				return "", validation("One or more parameter values were invalid: Only DELETE action is allowed when no attribute value is specified")
			}
			set = append(set, b.name(name)+" = "+b.value(*u.Value))
		case u.Action == "DELETE" && u.Value == nil:
			remove = append(remove, b.name(name))
		case u.Action == "DELETE":
			del = append(del, b.name(name)+" "+b.value(*u.Value))
		case u.Action != "ADD":
			return "", validation("1 validation error detected: Value '%s' at 'attributeUpdates.%s.member.action' failed to satisfy constraint: Member must satisfy enum value set: [ADD, PUT, DELETE]", u.Action, name)
		case u.Value == nil:
			return "", validation("One or more parameter values were invalid: Only DELETE action is allowed when no attribute value is specified")
		case u.Value.L != nil:
			// ADD appends a list, which expressions write as list_append.
			n := b.name(name)
			set = append(set, n+" = list_append(if_not_exists("+n+", "+b.value(gen.AttributeValue{L: []gen.AttributeValue{}})+"), "+b.value(*u.Value)+")")
		default:
			add = append(add, b.name(name)+" "+b.value(*u.Value))
		}
	}
	var clauses []string
	for _, c := range []struct {
		keyword string
		actions []string
	}{{"SET", set}, {"REMOVE", remove}, {"ADD", add}, {"DELETE", del}} {
		if len(c.actions) > 0 {
			clauses = append(clauses, c.keyword+" "+strings.Join(c.actions, ", "))
		}
	}
	return strings.Join(clauses, " "), nil
}
