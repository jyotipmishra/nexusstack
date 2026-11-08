package restxml

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
)

const (
	formatHTTPDate = "http-date"
	formatDateTime = "date-time"
	formatEpoch    = "epoch-seconds"
	dateTimeLayout = "2006-01-02T15:04:05.000Z"
)

var (
	timeType   = reflect.TypeFor[time.Time]()
	streamType = reflect.TypeFor[io.ReadCloser]()
	bytesType  = reflect.TypeFor[[]byte]()
)

// binding is a field's parsed http tag.
type binding struct {
	kind   string // label, query, header, headers or payload. Empty for a body member.
	name   string
	format string
}

func bindingOf(f reflect.StructField) binding {
	tag, ok := f.Tag.Lookup("http")
	if !ok {
		return binding{}
	}
	var b binding
	for i, part := range strings.Split(tag, ",") {
		key, value, _ := strings.Cut(part, "=")
		switch {
		case i == 0:
			b.kind, b.name = key, value
		case key == "format":
			b.format = value
		}
	}
	return b
}

// hasBody reports whether a structure has members that travel in an XML body.
func hasBody(t reflect.Type) bool { return bodyField(t) >= 0 }

func invalid(name string) error {
	return &awserr.Error{Type: "InvalidArgument", Status: http.StatusBadRequest, Message: "The value of " + name + " isn't valid"}
}

func malformed() error {
	return &awserr.Error{Type: "MalformedXML", Status: http.StatusBadRequest, Message: "The XML you provided was not well-formed or did not validate against our published schema"}
}

func parseTime(text, format string) (time.Time, error) {
	switch format {
	case formatHTTPDate:
		return http.ParseTime(text)
	case formatEpoch:
		seconds, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
			return time.Time{}, fmt.Errorf("bad epoch seconds %q", text)
		}
		whole, frac := math.Modf(seconds)
		return time.Unix(int64(whole), int64(math.Round(frac*1000))*int64(time.Millisecond)), nil
	}
	return time.Parse(time.RFC3339Nano, text)
}

func formatTime(t time.Time, format string) string {
	t = t.UTC()
	switch format {
	case formatHTTPDate:
		return t.Format(http.TimeFormat)
	case formatEpoch:
		return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', -1, 64)
	}
	return t.Format(dateTimeLayout)
}

// parseScalar sets v, a string, a pointer to a number, bool or time, or the element of a
// list, from its text.
func parseScalar(v reflect.Value, text, format string) error {
	t := v.Type()
	if t.Kind() == reflect.Pointer {
		p := reflect.New(t.Elem())
		if err := parseScalar(p.Elem(), text, format); err != nil {
			return err
		}
		v.Set(p)
		return nil
	}
	switch {
	case t == timeType:
		when, err := parseTime(text, format)
		if err != nil {
			return err
		}
		v.Set(reflect.ValueOf(when.UTC()))
	case t.Kind() == reflect.String:
		v.SetString(text)
	case t.Kind() == reflect.Bool:
		b, err := strconv.ParseBool(text)
		if err != nil {
			return err
		}
		v.SetBool(b)
	default:
		n, err := strconv.ParseInt(text, 10, t.Bits())
		if err != nil {
			return err
		}
		v.SetInt(n)
	}
	return nil
}

func formatScalar(v reflect.Value, format string) string {
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	switch {
	case v.Type() == timeType:
		return formatTime(v.Interface().(time.Time), format)
	case v.Kind() == reflect.String:
		return v.String()
	case v.Kind() == reflect.Bool:
		return strconv.FormatBool(v.Bool())
	}
	return strconv.FormatInt(v.Int(), 10)
}

// setValues sets a field from one or more texts: every one for a list, the first otherwise.
func setValues(f reflect.Value, texts []string, b binding) error {
	if f.Kind() != reflect.Slice {
		if err := parseScalar(f, texts[0], b.format); err != nil {
			return invalid(b.name)
		}
		return nil
	}
	list := reflect.MakeSlice(f.Type(), len(texts), len(texts))
	for i, text := range texts {
		if err := parseScalar(list.Index(i), text, b.format); err != nil {
			return invalid(b.name)
		}
	}
	f.Set(list)
	return nil
}

// headerList splits a list header. Clients join list items with commas.
func headerList(values []string) []string {
	var out []string
	for _, v := range values {
		for item := range strings.SplitSeq(v, ",") {
			out = append(out, strings.TrimSpace(item))
		}
	}
	return out
}

func prefixed(h http.Header, prefix string) map[string]string {
	var out map[string]string
	for name, values := range h {
		key, ok := strings.CutPrefix(strings.ToLower(name), strings.ToLower(prefix))
		if !ok || key == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[key] = strings.Join(values, ",")
	}
	return out
}

// readBody returns the body, or nil if it's empty.
func readBody(body io.Reader) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, &awserr.Error{Type: "IncompleteBody", Status: http.StatusBadRequest, Message: "The request body couldn't be read"}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	return data, nil
}

// decodePayload sets a payload field from the body. A stream is handed over as it is, so
// a large upload is never held in memory. Other payloads are read whole.
func decodePayload(f reflect.Value, body io.ReadCloser) error {
	if f.Type() == streamType {
		if body != nil && body != http.NoBody {
			f.Set(reflect.ValueOf(body))
		}
		return nil
	}
	data, err := readBody(body)
	if err != nil || data == nil {
		return err
	}
	switch {
	case f.Type() == bytesType:
		f.SetBytes(data)
	case f.Kind() == reflect.String:
		f.SetString(string(data))
	default:
		p := reflect.New(f.Type().Elem())
		if xml.Unmarshal(data, p.Interface()) != nil {
			return malformed()
		}
		f.Set(p)
	}
	return nil
}

// source is where decoding finds bound values: a request has all of them, a response only
// headers.
type source struct {
	labels map[string]string
	query  url.Values
	header http.Header
	body   io.ReadCloser
}

func decode(src source, into any, unwrapped bool) error {
	v := reflect.ValueOf(into).Elem()
	for i, f := range fieldsOf(v.Type()) {
		b := bindingOf(f)
		field := v.Field(i)
		var texts []string
		switch b.kind {
		case "label":
			texts = []string{src.labels[b.name]}
		case "query":
			texts = src.query[b.name]
		case "header":
			texts = src.header.Values(b.name)
			if field.Kind() == reflect.Slice && field.Type() != bytesType {
				texts = headerList(texts)
			}
		case "headers":
			if m := prefixed(src.header, b.name); m != nil {
				field.Set(reflect.ValueOf(m))
			}
			continue
		case "payload":
			if err := decodePayload(field, src.body); err != nil {
				return err
			}
			continue
		default:
			continue
		}
		if len(texts) == 0 {
			continue
		}
		if err := setValues(field, texts, b); err != nil {
			return err
		}
	}
	if !hasBody(v.Type()) {
		return nil
	}
	data, err := readBody(src.body)
	if err != nil || data == nil {
		return err
	}
	target := into
	if unwrapped {
		target = v.Field(bodyField(v.Type())).Addr().Interface()
	}
	if xml.Unmarshal(data, target) != nil {
		return malformed()
	}
	return nil
}

// bodyField returns the index of a structure's first body member.
func bodyField(t reflect.Type) int {
	return slices.IndexFunc(fieldsOf(t), func(f reflect.StructField) bool {
		return bindingOf(f).kind == "" && f.Tag.Get("xml") != "-"
	})
}

// DecodeRequest fills into, a pointer to a generated input structure, from a request and
// the values of its path labels.
func DecodeRequest(r *http.Request, labels map[string]string, into any) error {
	return decode(source{labels: labels, query: r.URL.Query(), header: r.Header, body: r.Body}, into, false)
}

// DecodeResponse fills into, a pointer to a generated output structure, from the response
// to an operation on route, as a client would.
func DecodeResponse(resp *http.Response, route Route, into any) error {
	return decode(source{header: resp.Header, body: resp.Body}, into, route.Unwrapped)
}

// sink is where encoding puts bound values. A response has only headers.
type sink struct {
	path   map[string]string
	query  url.Values
	header http.Header
}

// encodeBound writes v's bound members to s, and returns the body: the payload, or the
// XML body members under root.
func encodeBound(v reflect.Value, s sink, namespace, root string, unwrapped bool) (io.Reader, bool, error) {
	var body io.Reader
	isXML := false
	for i, f := range fieldsOf(v.Type()) {
		b := bindingOf(f)
		field := v.Field(i)
		if field.IsZero() {
			continue
		}
		switch b.kind {
		case "label":
			s.path[b.name] = formatScalar(field, b.format)
		case "query":
			if field.Kind() == reflect.Slice {
				for j := range field.Len() {
					s.query.Add(b.name, formatScalar(field.Index(j), b.format))
				}
				continue
			}
			s.query.Set(b.name, formatScalar(field, b.format))
		case "header":
			if field.Kind() == reflect.Slice {
				items := make([]string, field.Len())
				for j := range items {
					items[j] = formatScalar(field.Index(j), b.format)
				}
				s.header.Set(b.name, strings.Join(items, ","))
				continue
			}
			s.header.Set(b.name, formatScalar(field, b.format))
		case "headers":
			for key, value := range field.Interface().(map[string]string) {
				s.header.Set(b.name+key, value)
			}
		case "payload":
			switch {
			case field.Type() == streamType:
				body = field.Interface().(io.Reader)
			case field.Type() == bytesType:
				body = bytes.NewReader(field.Bytes())
			case field.Kind() == reflect.String:
				body = strings.NewReader(field.String())
			default:
				data, err := marshal(field.Interface(), namespace, b.name)
				if err != nil {
					return nil, false, err
				}
				body, isXML = bytes.NewReader(data), true
			}
		}
	}
	if body != nil || !hasBody(v.Type()) {
		return body, isXML, nil
	}
	value := v.Interface()
	if unwrapped {
		value = v.Field(bodyField(v.Type())).Interface()
	}
	data, err := marshal(value, namespace, root)
	if err != nil {
		return nil, false, err
	}
	return bytes.NewReader(data), true, nil
}

func fieldsOf(t reflect.Type) []reflect.StructField {
	out := make([]reflect.StructField, t.NumField())
	for i := range out {
		out[i] = t.Field(i)
	}
	return out
}

func marshal(v any, namespace, root string) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	start := xml.StartElement{Name: xml.Name{Local: root}}
	if namespace != "" {
		start.Attr = []xml.Attr{{Name: xml.Name{Local: "xmlns"}, Value: namespace}}
	}
	if err := xml.NewEncoder(&buf).EncodeElement(v, start); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EncodeResponse writes out, a pointer to a generated output structure, as the response to
// an operation on route. A nil output is an empty response.
func EncodeResponse(w http.ResponseWriter, route Route, namespace string, out any) error {
	v := reflect.ValueOf(out)
	var body io.Reader
	isXML := false
	if v.Kind() == reflect.Pointer && !v.IsNil() {
		var err error
		body, isXML, err = encodeBound(v.Elem(), sink{header: w.Header()}, namespace, route.Root, route.Unwrapped)
		if err != nil {
			return err
		}
	}
	if isXML {
		w.Header().Set("Content-Type", "application/xml")
	}
	status := route.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if body != nil {
		_, _ = io.Copy(w, body) // A failed write means the client has gone away.
		if c, ok := body.(io.Closer); ok {
			_ = c.Close()
		}
	}
	return nil
}

// NewRequest builds the request a client sends for in, a pointer to a generated input
// structure, as an operation on route. Tests use it to check that encoding and decoding agree.
func NewRequest(route Route, namespace string, in any) (*http.Request, error) {
	s := sink{path: map[string]string{}, query: url.Values{}, header: http.Header{}}
	body, _, err := encodeBound(reflect.ValueOf(in).Elem(), s, namespace, route.InputRoot, false)
	if err != nil {
		return nil, err
	}
	var path strings.Builder
	for _, seg := range parsePath(route.Path) {
		path.WriteString("/")
		switch {
		case !seg.label:
			path.WriteString(seg.text)
		case seg.greedy:
			parts := strings.Split(s.path[seg.text], "/")
			for i, p := range parts {
				parts[i] = url.PathEscape(p)
			}
			path.WriteString(strings.Join(parts, "/"))
		default:
			path.WriteString(url.PathEscape(s.path[seg.text]))
		}
	}
	if path.Len() == 0 {
		path.WriteString("/")
	}
	for key, value := range route.Query {
		s.query.Set(key, value)
	}
	if route.ID != "" {
		s.query.Set("x-id", route.ID)
	}
	target := "http://localhost" + path.String()
	if len(s.query) > 0 {
		target += "?" + s.query.Encode()
	}
	r, err := http.NewRequest(route.Method, target, body)
	if err != nil {
		return nil, err
	}
	r.Header = s.header
	return r, nil
}
