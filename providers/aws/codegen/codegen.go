// Package codegen turns a Smithy JSON model into Go types, an operation table and
// tests. People write service behavior only, so hundreds of operations stay maintainable.
package codegen

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/format"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	unitShape      = "smithy.api#Unit"
	traitRequired  = "smithy.api#required"
	traitStreaming = "smithy.api#streaming"
	traitPayload   = "smithy.api#httpPayload"
)

type member struct {
	Target string                     `json:"target"`
	Traits map[string]json.RawMessage `json:"traits"`
}

type ref struct {
	Target string `json:"target"`
}

type shape struct {
	Type       string                     `json:"type"`
	Members    map[string]member          `json:"members"`
	Member     member                     `json:"member"`
	Key        member                     `json:"key"`
	Value      member                     `json:"value"`
	Operations []ref                      `json:"operations"`
	Version    string                     `json:"version"`
	Input      ref                        `json:"input"`
	Output     ref                        `json:"output"`
	Errors     []ref                      `json:"errors"`
	Traits     map[string]json.RawMessage `json:"traits"`
}

type model struct {
	Shapes map[string]shape `json:"shapes"`
}

// Files holds generated source, keyed by file name.
type Files map[string][]byte

type gen struct {
	m            model
	pkg          string
	protocol     string // "awsjson", "awsquery" or "restxml"
	usesTime     bool   // The types use time.Time.
	usesJSONTime bool   // The types use awsjson.Time.
	usesQueryPkg bool
	usesIO       bool // The types use io.ReadCloser for streams.
	usesXML      bool // The types write prefixed XML attributes themselves.
	service      shape
	id           string
	ops          []string
	inputs       []string
	boundary     []string // Operation inputs and outputs, which REST protocols bind to HTTP.
	structs      []string
	errs         []string
}

// Generate produces the Go package for the service in a Smithy JSON model.
func Generate(modelJSON []byte, pkg string) (Files, error) {
	g := &gen{pkg: pkg}
	if err := json.Unmarshal(modelJSON, &g.m); err != nil {
		return nil, fmt.Errorf("parse model: %w", err)
	}
	if err := g.index(); err != nil {
		return nil, err
	}
	files := Files{}
	// Types come first: they validate every shape the later steps rely on, and a fixed
	// order means the same model always gives the same result.
	for _, step := range []struct {
		name  string
		build func() (string, error)
	}{
		{"types_gen.go", g.types},
		{"ops_gen.go", g.operations},
		{"gen_gen_test.go", g.tests},
	} {
		src, err := step.build()
		if err != nil {
			return nil, err
		}
		out, err := format.Source([]byte(src))
		if err != nil {
			return nil, fmt.Errorf("format %s: %w", step.name, err)
		}
		files[step.name] = out
	}
	return files, nil
}

func short(id string) string {
	_, name, _ := strings.Cut(id, "#")
	return name
}

func export(name string) string {
	return strings.ToUpper(name[:1]) + name[1:]
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// index finds the single service and records its operations and shapes.
func (g *gen) index() error {
	for _, id := range sortedKeys(g.m.Shapes) {
		s := g.m.Shapes[id]
		switch {
		case s.Type == "service" && g.id != "":
			return errors.New("model defines more than one service")
		case s.Type == "service":
			g.id, g.service = id, s
		case s.Type == "structure" && hasTrait(s, "smithy.api#error"):
			g.errs = append(g.errs, id)
			g.structs = append(g.structs, id)
		case s.Type == "structure", s.Type == "union":
			// A union is generated as a structure whose members are all optional.
			g.structs = append(g.structs, id)
		}
	}
	if g.id == "" {
		return errors.New("model defines no service")
	}
	switch {
	case hasTrait(g.service, "aws.protocols#awsJson1_0"):
		g.protocol = "awsjson"
	case hasTrait(g.service, "aws.protocols#awsQuery"):
		g.protocol = "awsquery"
	case hasTrait(g.service, "aws.protocols#restXml"):
		g.protocol = "restxml"
	default:
		return errors.New("only the awsJson1_0, awsQuery and restXml protocols are supported so far")
	}
	for _, op := range g.service.Operations {
		s, ok := g.m.Shapes[op.Target]
		if !ok || s.Type != "operation" {
			return fmt.Errorf("operation %s isn't defined", op.Target)
		}
		g.ops = append(g.ops, op.Target)
		if !slices.Contains(g.inputs, s.Input.Target) {
			g.inputs = append(g.inputs, s.Input.Target)
		}
		g.boundary = append(g.boundary, s.Input.Target, s.Output.Target)
	}
	sort.Strings(g.ops)
	sort.Strings(g.inputs)
	return nil
}

func hasTrait(s shape, trait string) bool {
	_, ok := s.Traits[trait]
	return ok
}

// goType returns the Go type for a shape. Scalars and nested structures are pointers
// where they're optional, so an absent member stays absent on the wire.
func (g *gen) goType(id string, optional bool) (string, error) {
	s, ok := g.m.Shapes[id]
	if !ok {
		return "", fmt.Errorf("shape %s isn't defined", id)
	}
	ptr := ""
	if optional {
		ptr = "*"
	}
	switch s.Type {
	case "string", "enum":
		return "string", nil
	case "integer":
		return ptr + "int32", nil
	case "long":
		return ptr + "int64", nil
	case "boolean":
		return ptr + "bool", nil
	case "double", "float":
		// The query protocol has no number encoding for these yet.
		if g.protocol == "awsquery" {
			return "", fmt.Errorf("shape %s: %ss are only supported for JSON protocols so far", id, s.Type)
		}
		if s.Type == "float" {
			return ptr + "float32", nil
		}
		return ptr + "float64", nil
	case "blob":
		switch {
		case g.protocol == "awsquery":
			g.usesQueryPkg = true
			return "awsquery.Blob", nil
		case g.protocol == "restxml" && hasTrait(s, traitStreaming):
			g.usesIO = true
			return "io.ReadCloser", nil
		}
		return "[]byte", nil
	case "timestamp":
		// JSON protocols send epoch seconds, so they need their own type.
		if g.protocol == "awsjson" {
			g.usesJSONTime = true
			return ptr + "awsjson.Time", nil
		}
		g.usesTime = true
		return ptr + "time.Time", nil
	case "structure", "union":
		return ptr + short(id), nil
	case "list":
		elem, err := g.goType(s.Member.Target, false)
		if err != nil {
			return "", err
		}
		return "[]" + elem, nil
	case "map":
		val, err := g.goType(s.Value.Target, false)
		if err != nil {
			return "", err
		}
		if g.protocol == "awsquery" {
			g.usesQueryPkg = true
			return "awsquery.Map[" + val + "]", nil
		}
		return "map[string]" + val, nil
	}
	return "", fmt.Errorf("shape %s has unsupported type %q", id, s.Type)
}

func header(pkg string) string {
	return "// Code generated by nexus-codegen. DO NOT EDIT.\n\npackage " + pkg + "\n\n"
}

// wireName is a member's name on the wire. awsQuery and XML honor the xmlName trait.
func wireName(name string, m member) string {
	var renamed string
	if raw, ok := m.Traits["smithy.api#xmlName"]; ok && json.Unmarshal(raw, &renamed) == nil && renamed != "" {
		return renamed
	}
	return name
}

// tags returns the struct tags for a member: JSON always, and query and XML for awsQuery.
// A list is wrapped in member elements unless the member is flattened.
func (g *gen) tags(name string, m member) (string, error) {
	tags := "json:" + strconv.Quote(name+",omitempty")
	if g.protocol == "restxml" {
		return g.restTags(name, m)
	}
	if g.protocol != "awsquery" {
		return g.jsonTag(name, m), nil
	}
	wire := wireName(name, m)
	queryTag, xmlTag := wire, wire
	if g.m.Shapes[m.Target].Type == "list" {
		_, flattened := m.Traits["smithy.api#xmlFlattened"]
		item := wireName("member", g.m.Shapes[m.Target].Member)
		switch {
		case flattened:
			queryTag += ",flat"
		default:
			queryTag += ",list=" + item
			xmlTag += ">" + item
		}
	}
	return tags + " query:" + strconv.Quote(queryTag) + " xml:" + strconv.Quote(xmlTag+",omitempty"), nil
}

// jsonTag returns the JSON struct tag for a member. AWS always sends a required member, even
// an empty string such as a tag's value. Other required members are left out only when nil,
// so an empty list stays [].
func (g *gen) jsonTag(name string, m member) string {
	if _, required := m.Traits[traitRequired]; required {
		if t := g.m.Shapes[m.Target].Type; t == "string" || t == "enum" {
			return "json:" + strconv.Quote(name)
		}
		return "json:" + strconv.Quote(name+",omitzero")
	}
	return "json:" + strconv.Quote(name+",omitempty")
}

// xmlPrefixes maps the XML prefixes models use to their namespaces.
var xmlPrefixes = map[string]string{"xsi": "http://www.w3.org/2001/XMLSchema-instance"}

// bindingTraits maps the traits that put a member somewhere in an HTTP message to the
// names restxml's http tag uses for them.
var bindingTraits = []struct{ trait, kind string }{
	{"smithy.api#httpLabel", "label"},
	{"smithy.api#httpQuery", "query"},
	{"smithy.api#httpHeader", "header"},
	{"smithy.api#httpPrefixHeaders", "headers"},
	{traitPayload, "payload"},
}

// traitString reads a trait whose value is a string, or "" if it's absent or isn't one.
func traitString(traits map[string]json.RawMessage, trait string) string {
	var v string
	_ = json.Unmarshal(traits[trait], &v)
	return v
}

// xmlRoot is the element a structure is sent as: its member's xmlName, else the shape's.
func (g *gen) xmlRoot(m member) string {
	if name := traitString(m.Traits, "smithy.api#xmlName"); name != "" {
		return name
	}
	return g.shapeRoot(m.Target)
}

func (g *gen) shapeRoot(id string) string {
	if name := traitString(g.m.Shapes[id].Traits, "smithy.api#xmlName"); name != "" {
		return name
	}
	return short(id)
}

// restTags returns the struct tags for a REST-XML member: where it travels in the HTTP
// message, or its XML element if it's in the body.
func (g *gen) restTags(name string, m member) (string, error) {
	target := g.m.Shapes[m.Target]
	jsonTag := g.jsonTag(name, m)
	if target.Type == "blob" && hasTrait(target, traitStreaming) {
		jsonTag = `json:"-"`
	}
	for _, b := range bindingTraits {
		if _, ok := m.Traits[b.trait]; !ok {
			continue
		}
		value := traitString(m.Traits, b.trait)
		switch {
		case b.kind == "label":
			value = name
		case b.kind == "payload" && (target.Type == "structure" || target.Type == "union"):
			value = g.xmlRoot(m)
		}
		bound := b.kind
		if value != "" {
			bound += "=" + value
		}
		if format := g.timestampFormat(m); target.Type == "timestamp" && format != "" {
			bound += ",format=" + format
		} else if target.Type == "timestamp" && b.kind == "header" {
			bound += ",format=http-date" // Headers default to HTTP dates, unlike the body and query.
		}
		return jsonTag + " http:" + strconv.Quote(bound) + ` xml:"-"`, nil
	}
	if target.Type == "map" {
		return "", fmt.Errorf("maps are only supported as prefixed headers for restXml, not in member %s", name)
	}
	wire := wireName(name, m)
	if hasTrait(shape{Traits: m.Traits}, "smithy.api#xmlAttribute") {
		if prefix, local, ok := strings.Cut(wire, ":"); ok {
			ns, known := xmlPrefixes[prefix]
			if !known {
				return "", fmt.Errorf("member %s uses the unknown XML prefix %q", name, prefix)
			}
			wire = ns + " " + local
		}
		return jsonTag + " xml:" + strconv.Quote(wire+",attr,omitempty"), nil
	}
	if target.Type == "list" {
		if _, flattened := m.Traits["smithy.api#xmlFlattened"]; !flattened {
			wire += ">" + wireName("member", target.Member)
		}
		return jsonTag + " xml:" + strconv.Quote(wire+",omitempty"), nil
	}
	if _, required := m.Traits[traitRequired]; required && (target.Type == "string" || target.Type == "enum") {
		return jsonTag + " xml:" + strconv.Quote(wire), nil
	}
	return jsonTag + " xml:" + strconv.Quote(wire+",omitempty"), nil
}

func (g *gen) timestampFormat(m member) string {
	if format := traitString(m.Traits, "smithy.api#timestampFormat"); format != "" {
		return format
	}
	return traitString(g.m.Shapes[m.Target].Traits, "smithy.api#timestampFormat")
}

// isStream reports whether a member is a streaming body.
func (g *gen) isStream(m member) bool {
	t := g.m.Shapes[m.Target]
	return g.protocol == "restxml" && t.Type == "blob" && hasTrait(t, traitStreaming)
}

// presenceUnion reports whether a shape is a union whose members are told apart by presence,
// not value: {"S": ""} and {"L": []} are valid and must survive a round trip. So its strings
// are pointers, and absent means nil rather than empty. That holds over JSON and REST-XML.
func (g *gen) presenceUnion(id string) bool {
	return g.protocol != "awsquery" && g.m.Shapes[id].Type == "union"
}

func (g *gen) types() (string, error) {
	var b strings.Builder
	b.WriteString("// Unit is an empty input or output.\ntype Unit struct{}\n\n")
	for _, id := range g.structs {
		fmt.Fprintf(&b, "// %s is the Smithy shape %s.\ntype %s struct {\n", short(id), id, short(id))
		var prefixed []string
		for _, name := range sortedKeys(g.m.Shapes[id].Members) {
			m := g.m.Shapes[id].Members[name]
			typ, err := g.goType(m.Target, true)
			if err != nil {
				return "", err
			}
			tags, err := g.tags(name, m)
			if err != nil {
				return "", fmt.Errorf("%s: %w", id, err)
			}
			if g.presenceUnion(id) {
				if typ == "string" {
					typ = "*string"
				}
				// REST-XML keeps the member's XML name, which can differ from its own.
				if g.protocol != "restxml" {
					tags = "json:" + strconv.Quote(name+",omitzero")
				}
			}
			fmt.Fprintf(&b, "%s %s `%s`\n", export(name), typ, tags)
			if g.protocol == "restxml" && hasTrait(shape{Traits: m.Traits}, "smithy.api#xmlAttribute") && strings.Contains(wireName(name, m), ":") {
				prefixed = append(prefixed, name)
			}
		}
		b.WriteString("}\n\n")
		if err := g.prefixedMarshaler(&b, id, prefixed); err != nil {
			return "", err
		}
	}
	var imports []string
	if g.usesTime {
		imports = append(imports, "\"time\"")
	}
	if g.usesJSONTime {
		imports = append(imports, "\"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson\"")
	}
	if g.usesQueryPkg {
		imports = append(imports, "\"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsquery\"")
	}
	if g.usesIO {
		imports = append([]string{"\"io\""}, imports...)
	}
	if g.usesXML {
		imports = append([]string{"\"encoding/xml\""}, imports...)
	}
	block := ""
	if len(imports) > 0 {
		block = "import (\n" + strings.Join(imports, "\n") + "\n)\n\n"
	}
	return header(g.pkg) + block + b.String(), nil
}

// prefixedMarshaler writes a MarshalXML method for a struct with prefixed XML attributes,
// such as S3's xsi:type. encoding/xml names a namespace's prefix itself, as
// _XMLSchema-instance, and clients look for the prefix the model uses, so the method
// declares that prefix and writes each attribute under it. Reading needs nothing extra,
// because encoding/xml resolves a declared prefix to its namespace.
func (g *gen) prefixedMarshaler(b *strings.Builder, id string, members []string) error {
	if len(members) == 0 {
		return nil
	}
	g.usesXML = true
	name := short(id)
	fmt.Fprintf(b, "// MarshalXML writes %s's prefixed attributes with the prefixes clients expect.\n", name)
	fmt.Fprintf(b, "func (v %s) MarshalXML(e *xml.Encoder, start xml.StartElement) error {\ntype plain %s\np := plain(v)\n", name, name)
	declared := map[string]bool{}
	for _, member := range members {
		m := g.m.Shapes[id].Members[member]
		if t := g.m.Shapes[m.Target].Type; t != "string" && t != "enum" {
			return fmt.Errorf("%s: prefixed XML attribute %s must be a string", id, member)
		}
		wire := wireName(member, m)
		prefix, _, _ := strings.Cut(wire, ":")
		if !declared[prefix] {
			declared[prefix] = true
			fmt.Fprintf(b, "start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: %q}, Value: %q})\n", "xmlns:"+prefix, xmlPrefixes[prefix])
		}
		field := export(member)
		if _, required := m.Traits[traitRequired]; required {
			fmt.Fprintf(b, "start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: %q}, Value: p.%s})\n", wire, field)
		} else {
			fmt.Fprintf(b, "if p.%s != \"\" {\nstart.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: %q}, Value: p.%s})\n}\n", field, wire, field)
		}
		fmt.Fprintf(b, "p.%s = \"\"\n", field)
	}
	b.WriteString("return e.EncodeElement(p, start)\n}\n\n")
	return nil
}

func outputType(s shape) string {
	if s.Output.Target == unitShape {
		return "Unit"
	}
	return short(s.Output.Target)
}

func (g *gen) operations() (string, error) {
	var b strings.Builder
	b.WriteString(header(g.pkg))
	fmt.Fprintf(&b, "import (\n\"context\"\n\n\"github.com/jyotipmishra/nexusstack/providers/aws/awserr\"\n\"github.com/jyotipmishra/nexusstack/providers/aws/protocols/%s\"\n)\n\n", g.protocol)
	var sig struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(g.service.Traits["aws.auth#sigv4"], &sig); err != nil {
		return "", fmt.Errorf("read the sigv4 signing name: %w", err)
	}
	switch g.protocol {
	case "awsjson":
		fmt.Fprintf(&b, "// TargetPrefix is the X-Amz-Target prefix and SigningName the SigV4 service name.\nconst (\nTargetPrefix = %q\nSigningName = %q\n)\n\n", short(g.id), sig.Name)
	case "restxml":
		ns, err := g.namespace()
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "// XMLNamespace is the namespace of XML bodies, and SigningName the SigV4 service name.\nconst (\nXMLNamespace = %q\nSigningName = %q\n)\n\n", ns, sig.Name)
	default:
		ns, err := g.namespace()
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "// Version is the API version requests must name, XMLNamespace the namespace of responses,\n// and SigningName the SigV4 service name.\nconst (\nVersion = %q\nXMLNamespace = %q\nSigningName = %q\nServiceName = %q\n)\n\n", g.service.Version, ns, sig.Name, short(g.id))
	}

	b.WriteString("// Handler is implemented by the hand-written service.\ntype Handler interface {\n")
	for _, id := range g.ops {
		s := g.m.Shapes[id]
		fmt.Fprintf(&b, "%s(context.Context, *%s) (*%s, error)\n", short(id), short(s.Input.Target), outputType(s))
	}
	b.WriteString("}\n\n// Unimplemented answers every operation with a clear error. Embed it in a service,\n// then override the operations that service supports.\ntype Unimplemented struct{}\n\n")
	for _, id := range g.ops {
		s := g.m.Shapes[id]
		fmt.Fprintf(&b, "// %s isn't implemented.\nfunc (Unimplemented) %s(context.Context, *%s) (*%s, error) {\nreturn nil, awserr.NotImplemented(%q, %q)\n}\n\n",
			short(id), short(id), short(s.Input.Target), outputType(s), short(g.id), short(id))
	}
	fmt.Fprintf(&b, "// Operations returns the dispatch table for a Handler.\nfunc Operations(h Handler) map[string]%[1]s.Operation {\nreturn map[string]%[1]s.Operation{\n", g.protocol)
	for _, id := range g.ops {
		if g.protocol != "restxml" {
			fmt.Fprintf(&b, "%q: %s.Op(h.%s),\n", short(id), g.protocol, short(id))
			continue
		}
		route, err := g.route(id)
		if err != nil {
			return "", fmt.Errorf("%s: %w", id, err)
		}
		fmt.Fprintf(&b, "%q: restxml.Op(%s, h.%s),\n", short(id), route, short(id))
	}
	b.WriteString("}\n}\n\n")

	for _, id := range g.inputs {
		b.WriteString(g.validate(id))
	}
	for _, id := range g.errs {
		code, err := errorInfo(g.m.Shapes[id])
		if err != nil {
			return "", fmt.Errorf("%s: %w", id, err)
		}
		fmt.Fprintf(&b, "// New%sError returns the %s error.\nfunc New%sError(message string) *awserr.Error {\nreturn &awserr.Error{Type: %q, QueryCode: %q, Status: %d, Message: message}\n}\n\n",
			short(id), short(id), short(id), id, code.Code, code.Status)
	}
	return b.String(), nil
}

func (g *gen) namespace() (string, error) {
	var ns struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(g.service.Traits["smithy.api#xmlNamespace"], &ns); err != nil {
		return "", fmt.Errorf("read the XML namespace: %w", err)
	}
	return ns.URI, nil
}

// route returns a restxml.Route literal for an operation, from its http trait.
func (g *gen) route(id string) (string, error) {
	op := g.m.Shapes[id]
	var h struct {
		Method string `json:"method"`
		URI    string `json:"uri"`
		Code   int    `json:"code"`
	}
	if err := json.Unmarshal(op.Traits["smithy.api#http"], &h); err != nil || h.Method == "" {
		return "", errors.New("the http trait is missing or invalid")
	}
	path, rawQuery, _ := strings.Cut(h.URI, "?")
	var fields []string
	add := func(format string, args ...any) { fields = append(fields, fmt.Sprintf(format, args...)) }
	add("Method: %q", h.Method)
	add("Path: %q", path)
	query := map[string]string{}
	id2 := ""
	for pair := range strings.SplitSeq(rawQuery, "&") {
		key, value, _ := strings.Cut(pair, "=")
		switch {
		case key == "":
		case key == "x-id":
			id2 = value
		default:
			query[key] = value
		}
	}
	if len(query) > 0 {
		var pairs []string
		for _, k := range sortedKeys(query) {
			pairs = append(pairs, fmt.Sprintf("%q: %q", k, query[k]))
		}
		add("Query: map[string]string{%s}", strings.Join(pairs, ", "))
	}
	if id2 != "" {
		add("ID: %q", id2)
	}
	if h.Code == 0 {
		h.Code = 200
	}
	add("Status: %d", h.Code)
	in := g.m.Shapes[op.Input.Target]
	if g.hasBody(in) {
		add("InputRoot: %q", g.shapeRoot(op.Input.Target))
	}
	if out, ok := g.m.Shapes[op.Output.Target]; ok && g.hasBody(out) {
		add("Root: %q", g.shapeRoot(op.Output.Target))
	}
	if hasTrait(op, "aws.customizations#s3UnwrappedXmlOutput") {
		add("Unwrapped: true")
	}
	return "restxml.Route{" + strings.Join(fields, ", ") + "}", nil
}

// hasBody reports whether a structure has members that travel in an XML body.
func (g *gen) hasBody(s shape) bool {
	for _, m := range s.Members {
		if !slices.ContainsFunc(bindingTraits, func(b struct{ trait, kind string }) bool {
			_, ok := m.Traits[b.trait]
			return ok
		}) {
			return true
		}
	}
	return false
}

// zeroCheck returns the condition that's true when a required member is absent.
func (g *gen) zeroCheck(field, target string) string {
	if t := g.m.Shapes[target].Type; t == "string" || t == "enum" {
		return "v." + field + ` == ""`
	}
	return "v." + field + " == nil"
}

func (g *gen) validate(id string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "// Validate checks that required members are present.\nfunc (v *%s) Validate() error {\n", short(id))
	for _, name := range sortedKeys(g.m.Shapes[id].Members) {
		m := g.m.Shapes[id].Members[name]
		// A stream is always present, though it may be empty.
		if _, required := m.Traits[traitRequired]; required && !g.isStream(m) {
			fmt.Fprintf(&b, "if %s {\nreturn awserr.MissingParameter(%q)\n}\n", g.zeroCheck(export(name), m.Target), name)
		}
	}
	b.WriteString("return nil\n}\n\n")
	return b.String()
}

type queryError struct {
	Code   string `json:"code"`
	Status int    `json:"httpResponseCode"`
}

// errorInfo reads an error's legacy code and HTTP status from its traits.
func errorInfo(s shape) (queryError, error) {
	var q queryError
	if raw, ok := s.Traits["aws.protocols#awsQueryError"]; ok {
		if err := json.Unmarshal(raw, &q); err != nil {
			return q, fmt.Errorf("read awsQueryError: %w", err)
		}
	}
	if raw, ok := s.Traits["smithy.api#httpError"]; ok {
		if err := json.Unmarshal(raw, &q.Status); err != nil {
			return q, fmt.Errorf("read httpError: %w", err)
		}
	}
	if q.Status == 0 {
		q.Status = 400
		if strings.Contains(string(s.Traits["smithy.api#error"]), "server") {
			q.Status = 500
		}
	}
	return q, nil
}

// sample returns a Go expression with a value for the shape. A structure already being
// built is left out, so recursive shapes terminate.
func (g *gen) sample(id string, optional bool, stack []string) string {
	s := g.m.Shapes[id]
	switch s.Type {
	case "string", "enum":
		return `"x"`
	case "integer":
		if optional {
			return "ptr(int32(1))"
		}
		return "int32(1)"
	case "long":
		if optional {
			return "ptr(int64(1))"
		}
		return "int64(1)"
	case "boolean":
		if optional {
			return "ptr(true)"
		}
		return "true"
	case "double", "float":
		typ, _ := g.goType(id, false)
		if optional {
			return "ptr(" + typ + "(1.5))"
		}
		return typ + "(1.5)"
	case "blob":
		if g.protocol == "awsquery" {
			return `awsquery.Blob("x")`
		}
		return `[]byte("x")`
	case "timestamp":
		at := "time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)"
		if g.protocol == "awsjson" {
			at = "awsjson.Time{Time: " + at + "}"
		}
		if optional {
			return "ptr(" + at + ")"
		}
		return at
	case "list":
		typ, _ := g.goType(s.Member.Target, false)
		return "[]" + typ + "{" + g.sample(s.Member.Target, false, stack) + "}"
	case "map":
		typ, _ := g.goType(id, false)
		return typ + `{"k": ` + g.sample(s.Value.Target, false, stack) + "}"
	}
	amp := ""
	if optional {
		amp = "&"
	}
	var b strings.Builder
	b.WriteString(amp + short(id) + "{")
	stack = append(stack, id)
	for _, name := range sortedKeys(s.Members) {
		m := s.Members[name]
		if slices.Contains(stack, g.held(m.Target)) || g.isStream(m) {
			continue
		}
		value := g.sample(m.Target, true, stack)
		if t := g.m.Shapes[m.Target].Type; g.presenceUnion(id) && (t == "string" || t == "enum") {
			value = "ptr(" + value + ")"
		}
		fmt.Fprintf(&b, "%s: %s, ", export(name), value)
	}
	b.WriteString("}")
	return b.String()
}

// held follows lists and maps to the shape they hold, so recursion through them is caught.
func (g *gen) held(id string) string {
	for {
		switch s := g.m.Shapes[id]; s.Type {
		case "list":
			id = s.Member.Target
		case "map":
			id = s.Value.Target
		default:
			return id
		}
	}
}

func (g *gen) tests() (string, error) {
	var b strings.Builder
	b.WriteString(header(g.pkg))
	extra, protocolImport := "", ""
	if g.protocol == "awsquery" {
		extra += "\"encoding/xml\"\n"
		protocolImport = "\"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsquery\"\n"
	}
	if g.usesTime || g.usesJSONTime {
		extra += "\"time\"\n"
	}
	if g.usesJSONTime {
		protocolImport = "\"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson\"\n"
	}
	std := "\"context\"\n"
	if g.protocol == "restxml" {
		std, protocolImport = "", "\"github.com/jyotipmishra/nexusstack/providers/aws/protocols/restxml\"\n"
		extra += "\"encoding/xml\"\n\"net/http/httptest\"\n"
		if g.usesIO {
			extra += "\"io\"\n"
		}
	}
	fmt.Fprintf(&b, "import (\n%s\"encoding/json\"\n%s\"errors\"\n\"net/http\"\n\"reflect\"\n\"testing\"\n\n\"github.com/jyotipmishra/nexusstack/providers/aws/awserr\"\n%s)\n\n", std, extra, protocolImport)
	b.WriteString("func ptr[T any](v T) *T { return &v }\n\n")

	b.WriteString("func TestStructuresRoundTrip(t *testing.T) {\nfor name, tc := range map[string]struct{ in, out any }{\n")
	for _, id := range g.structs {
		fmt.Fprintf(&b, "%q: {%s, &%s{}},\n", short(id), g.sample(id, true, nil), short(id))
	}
	b.WriteString("} {\nraw, err := json.Marshal(tc.in)\nif err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nif err := json.Unmarshal(raw, tc.out); err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nif !reflect.DeepEqual(tc.in, tc.out) {\nt.Errorf(\"%s: got %+v, want %+v\", name, tc.out, tc.in)\n}\n}\n}\n\n")

	switch g.protocol {
	case "restxml":
		b.WriteString(g.restRoundTrips())
	default:
		b.WriteString("func TestEveryOperationIsUnimplementedByDefault(t *testing.T) {\nfor name, body := range map[string]any{\n")
		for _, id := range g.ops {
			fmt.Fprintf(&b, "%q: %s,\n", short(id), g.sample(g.m.Shapes[id].Input.Target, true, nil))
		}
		encode := "raw, err := json.Marshal(body)"
		if g.protocol == "awsquery" {
			encode = "raw, err := awsquery.Encode(body)"
		}
		fmt.Fprintf(&b, "} {\n%s\nif err != nil {\nt.Fatal(err)\n}\n_, err = Operations(Unimplemented{})[name](context.Background(), raw)\nvar e *awserr.Error\nif !errors.As(err, &e) || e.Status != http.StatusNotImplemented {\nt.Errorf(\"%%s: err = %%v, want not implemented\", name, err)\n}\n}\n}\n\n", encode)
	}
	if g.protocol == "awsquery" {
		b.WriteString(g.queryRoundTrips())
	}

	b.WriteString("func TestRequiredMembersAreEnforced(t *testing.T) {\nfor name, tc := range map[string]struct {\nmissing interface{ Validate() error }\nwant string\n}{\n")
	for _, id := range g.inputs {
		for _, name := range sortedKeys(g.m.Shapes[id].Members) {
			if m := g.m.Shapes[id].Members[name]; hasTrait(shape{Traits: m.Traits}, traitRequired) && !g.isStream(m) {
				fmt.Fprintf(&b, "%q: {func() *%s { v := %s; v.%s = %s; return v }(), %q},\n",
					short(id)+"."+name, short(id), g.sample(id, true, nil), export(name), g.zeroValue(g.m.Shapes[id].Members[name].Target), name)
			}
		}
	}
	b.WriteString("} {\nvar e *awserr.Error\nif err := tc.missing.Validate(); !errors.As(err, &e) || e.Message != awserr.MissingParameter(tc.want).Message {\nt.Errorf(\"%s: err = %v\", name, err)\n}\n}\n}\n\n")

	b.WriteString("func TestErrorsCarryTheirShape(t *testing.T) {\nfor name, tc := range map[string]struct {\nerr *awserr.Error\nstatus int\n}{\n")
	for _, id := range g.errs {
		code, _ := errorInfo(g.m.Shapes[id]) // operations() has already validated these traits.
		fmt.Fprintf(&b, "%q: {New%sError(\"m\"), %d},\n", id, short(id), code.Status)
	}
	b.WriteString("} {\nif tc.err.Type != name || tc.err.Status != tc.status || tc.err.Message != \"m\" {\nt.Errorf(\"%s: %+v\", name, tc.err)\n}\n}\n}\n")
	return b.String(), nil
}

// queryRoundTrips checks that every structure survives both awsQuery encodings: the form
// encoding requests use, and the XML responses use.
func (g *gen) queryRoundTrips() string {
	var b strings.Builder
	b.WriteString("func TestStructuresRoundTripThroughQueryAndXML(t *testing.T) {\nfor name, tc := range map[string]struct{ in, viaQuery, viaXML any }{\n")
	for _, id := range g.structs {
		fmt.Fprintf(&b, "%q: {%s, &%s{}, &%s{}},\n", short(id), g.sample(id, true, nil), short(id), short(id))
	}
	b.WriteString("} {\nvalues, err := awsquery.Encode(tc.in)\nif err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nif err := awsquery.Decode(values, tc.viaQuery); err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nif !reflect.DeepEqual(tc.in, tc.viaQuery) {\nt.Errorf(\"%s via query: got %+v, want %+v\", name, tc.viaQuery, tc.in)\n}\nraw, err := xml.Marshal(tc.in)\nif err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nif err := xml.Unmarshal(raw, tc.viaXML); err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nif !reflect.DeepEqual(tc.in, tc.viaXML) {\nt.Errorf(\"%s via XML: got %+v, want %+v\", name, tc.viaXML, tc.in)\n}\n}\n}\n\n")
	return b.String()
}

// restRoundTrips checks REST-XML encoding end to end. Every operation must route to itself,
// survive a request and response round trip, and answer "not implemented" by default.
// Structures inside them must survive XML on their own.
func (g *gen) restRoundTrips() string {
	var b strings.Builder
	if g.usesIO {
		b.WriteString("// dropStreams clears stream members, which can't be compared.\nfunc dropStreams(v any) {\ne := reflect.ValueOf(v).Elem()\nfor i := range e.NumField() {\nif e.Field(i).Type() == reflect.TypeFor[io.ReadCloser]() {\ne.Field(i).SetZero()\n}\n}\n}\n\n")
	} else {
		b.WriteString("func dropStreams(any) {}\n\n")
	}
	b.WriteString("func TestStructuresRoundTripThroughXML(t *testing.T) {\nfor name, tc := range map[string]struct{ in, out any }{\n")
	for _, id := range g.structs {
		if !slices.Contains(g.boundary, id) {
			fmt.Fprintf(&b, "%q: {%s, &%s{}},\n", short(id), g.sample(id, true, nil), short(id))
		}
	}
	b.WriteString("} {\nraw, err := xml.Marshal(tc.in)\nif err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nif err := xml.Unmarshal(raw, tc.out); err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nif !reflect.DeepEqual(tc.in, tc.out) {\nt.Errorf(\"%s: got %+v, want %+v\", name, tc.out, tc.in)\n}\n}\n}\n\n")

	b.WriteString("func TestRequestsRoundTrip(t *testing.T) {\nops := Operations(Unimplemented{})\nrouter := restxml.NewRouter(XMLNamespace, ops)\nfor name, tc := range map[string]struct{ in, out any }{\n")
	for _, id := range g.ops {
		in := g.m.Shapes[id].Input.Target
		fmt.Fprintf(&b, "%q: {%s, &%s{}},\n", short(id), g.sample(in, true, nil), short(in))
	}
	b.WriteString("} {\nreq, err := restxml.NewRequest(ops[name].Route, XMLNamespace, tc.in)\nif err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nmatched, labels, err := router.Match(req)\nif err != nil || matched != name {\nt.Errorf(\"%s routed to %q: %v\", name, matched, err)\ncontinue\n}\nif err := restxml.DecodeRequest(req, labels, tc.out); err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\ndropStreams(tc.in)\ndropStreams(tc.out)\nif !reflect.DeepEqual(tc.in, tc.out) {\nt.Errorf(\"%s: got %+v, want %+v\", name, tc.out, tc.in)\n}\n}\n}\n\n")

	b.WriteString("func TestResponsesRoundTrip(t *testing.T) {\nops := Operations(Unimplemented{})\nfor name, tc := range map[string]struct{ in, out any }{\n")
	for _, id := range g.ops {
		if out := g.m.Shapes[id].Output.Target; out != unitShape {
			fmt.Fprintf(&b, "%q: {%s, &%s{}},\n", short(id), g.sample(out, true, nil), short(out))
		}
	}
	b.WriteString("} {\nrec := httptest.NewRecorder()\nif err := restxml.EncodeResponse(rec, ops[name].Route, XMLNamespace, tc.in); err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nif err := restxml.DecodeResponse(rec.Result(), ops[name].Route, tc.out); err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\ndropStreams(tc.in)\ndropStreams(tc.out)\nif !reflect.DeepEqual(tc.in, tc.out) {\nt.Errorf(\"%s: got %+v, want %+v\", name, tc.out, tc.in)\n}\n}\n}\n\n")

	b.WriteString("func TestEveryOperationIsUnimplementedByDefault(t *testing.T) {\nops := Operations(Unimplemented{})\nrouter := restxml.NewRouter(XMLNamespace, ops)\nfor name, in := range map[string]any{\n")
	for _, id := range g.ops {
		fmt.Fprintf(&b, "%q: %s,\n", short(id), g.sample(g.m.Shapes[id].Input.Target, true, nil))
	}
	b.WriteString("} {\nreq, err := restxml.NewRequest(ops[name].Route, XMLNamespace, in)\nif err != nil {\nt.Fatalf(\"%s: %v\", name, err)\n}\nrec := httptest.NewRecorder()\nrouter.ServeHTTP(rec, req)\nif rec.Code != http.StatusNotImplemented {\nt.Errorf(\"%s: status %d, want not implemented: %s\", name, rec.Code, rec.Body)\n}\n}\n}\n\n")
	return b.String()
}

func (g *gen) zeroValue(target string) string {
	if t := g.m.Shapes[target].Type; t == "string" || t == "enum" {
		return `""`
	}
	return "nil"
}

// Render concatenates files in name order, for comparing generated output.
func Render(f Files) []byte {
	var b bytes.Buffer
	for _, name := range sortedKeys(f) {
		b.WriteString("--- " + name + "\n")
		b.Write(f[name])
	}
	return b.Bytes()
}
