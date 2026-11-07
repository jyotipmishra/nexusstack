// Package awsquery implements the AWS Query protocol: a form-encoded POST naming an Action
// and Version, answered with XML. STS and IAM use it.
//
// Struct fields carry a query tag: `query:"Name"` for a value, `query:"Name,list=member"` for a
// list sent as Name.member.1, Name.member.2, and `query:"Name,flat"` for one sent as Name.1.
package awsquery

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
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
	// Limits that keep a hostile request from costing much to decode.
	maxParams    = 2000
	maxListItems = 1000
)

var (
	timeType = reflect.TypeFor[time.Time]()
	blobType = reflect.TypeFor[Blob]()
)

// Blob is binary data. It's sent as base64 in parameters, XML and JSON alike.
type Blob []byte

// MarshalText encodes a Blob as base64.
func (b Blob) MarshalText() ([]byte, error) {
	return []byte(base64.StdEncoding.EncodeToString(b)), nil
}

// UnmarshalText decodes a base64 Blob.
func (b *Blob) UnmarshalText(text []byte) error {
	decoded, err := base64.StdEncoding.DecodeString(string(text))
	if err != nil {
		return err
	}
	*b = decoded
	return nil
}

// Map is a map with string keys. In XML it's a list of entry elements, each holding a key
// and a value, as AWS sends it. In parameters it's Name.entry.1.key, Name.entry.1.value.
type Map[V any] map[string]V

type mapEntry[V any] struct {
	Key   string `xml:"key"`
	Value V      `xml:"value"`
}

// MarshalXML writes entries in key order, so the output is the same every time.
func (m Map[V]) MarshalXML(e *xml.Encoder, start xml.StartElement) error {
	if err := e.EncodeToken(start); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if err := e.EncodeElement(mapEntry[V]{Key: k, Value: m[k]}, xml.StartElement{Name: xml.Name{Local: "entry"}}); err != nil {
			return err
		}
	}
	return e.EncodeToken(start.End())
}

// UnmarshalXML reads the entry elements MarshalXML writes.
func (m *Map[V]) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var wrapper struct {
		Entries []mapEntry[V] `xml:"entry"`
	}
	if err := d.DecodeElement(&wrapper, &start); err != nil {
		return err
	}
	out := Map[V]{}
	for _, entry := range wrapper.Entries {
		out[entry.Key] = entry.Value
	}
	*m = out
	return nil
}

// Operation decodes a request's parameters, runs it and returns the output.
type Operation func(ctx context.Context, params url.Values) (any, error)

// Op adapts a typed handler into an Operation, decoding and validating its input.
func Op[T any, PT interface {
	*T
	Validate() error
}, O any](fn func(context.Context, PT) (O, error)) Operation {
	return func(ctx context.Context, params url.Values) (any, error) {
		in := PT(new(T))
		if err := Decode(params, in); err != nil {
			return nil, err
		}
		if err := in.Validate(); err != nil {
			return nil, err
		}
		out, err := fn(ctx, in)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
}

type tagOptions struct {
	name string
	item string // The list item name, such as "member". Empty means a flattened list.
}

func parseTag(tag string) tagOptions {
	name, rest, _ := strings.Cut(tag, ",")
	o := tagOptions{name: name}
	if item, ok := strings.CutPrefix(rest, "list="); ok {
		o.item = item
	}
	return o
}

func (o tagOptions) itemKey(key string, i int) string {
	if o.item == "" {
		return key + "." + strconv.Itoa(i)
	}
	return key + "." + o.item + "." + strconv.Itoa(i)
}

func invalid(key, what string) error {
	return &awserr.Error{Type: "InvalidParameterValue", Status: http.StatusBadRequest, Message: fmt.Sprintf("%s must be %s", key, what)}
}

// Decode fills a pointer to a struct from request parameters. Parameters it doesn't know are
// ignored, as AWS does.
func Decode(params url.Values, into any) error {
	return decodeStruct(params, "", reflect.ValueOf(into).Elem())
}

func hasPrefix(params url.Values, prefix string) bool {
	for key := range params {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func present(params url.Values, key string, t reflect.Type) bool {
	if (t.Kind() == reflect.Struct && t != timeType) || (t.Kind() == reflect.Map) {
		return hasPrefix(params, key+".")
	}
	_, ok := params[key]
	return ok
}

func decodeStruct(params url.Values, prefix string, v reflect.Value) error {
	t := v.Type()
	for i := range t.NumField() {
		tag := t.Field(i).Tag.Get("query")
		if tag == "" {
			continue
		}
		o := parseTag(tag)
		if err := decodeField(params, prefix+o.name, o, v.Field(i)); err != nil {
			return err
		}
	}
	return nil
}

func decodeField(params url.Values, key string, o tagOptions, f reflect.Value) error {
	switch {
	case f.Type() == blobType:
		if !present(params, key, f.Type()) {
			return nil
		}
		return decodeValue(params, key, f)
	case f.Kind() == reflect.Map:
		return decodeMap(params, key, f)
	case f.Kind() == reflect.Slice:
		for i := 1; present(params, o.itemKey(key, i), f.Type().Elem()); i++ {
			if i > maxListItems {
				return invalid(key, fmt.Sprintf("a list of at most %d items", maxListItems))
			}
			item := reflect.New(f.Type().Elem()).Elem()
			if err := decodeValue(params, o.itemKey(key, i), item); err != nil {
				return err
			}
			f.Set(reflect.Append(f, item))
		}
		return nil
	case f.Kind() == reflect.Pointer:
		if !present(params, key, f.Type().Elem()) {
			return nil
		}
		target := reflect.New(f.Type().Elem())
		if err := decodeValue(params, key, target.Elem()); err != nil {
			return err
		}
		f.Set(target)
		return nil
	}
	if !present(params, key, f.Type()) {
		return nil
	}
	return decodeValue(params, key, f)
}

func entryKey(key string, i int) string { return key + ".entry." + strconv.Itoa(i) }

func decodeMap(params url.Values, key string, f reflect.Value) error {
	for i := 1; ; i++ {
		k, ok := params[entryKey(key, i)+".key"]
		if !ok {
			return nil
		}
		if i > maxListItems {
			return invalid(key, fmt.Sprintf("a map of at most %d entries", maxListItems))
		}
		value := reflect.New(f.Type().Elem()).Elem()
		if err := decodeValue(params, entryKey(key, i)+".value", value); err != nil {
			return err
		}
		if f.IsNil() {
			f.Set(reflect.MakeMap(f.Type()))
		}
		f.SetMapIndex(reflect.ValueOf(k[0]).Convert(f.Type().Key()), value)
	}
}

// decodeValue reads one present value into v.
func decodeValue(params url.Values, key string, v reflect.Value) error {
	raw := params.Get(key)
	switch {
	case v.Type() == blobType:
		decoded, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return invalid(key, "base64")
		}
		v.SetBytes(decoded)
	case v.Type() == timeType:
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return invalid(key, "a timestamp such as 2026-01-02T15:04:05Z")
		}
		v.Set(reflect.ValueOf(t))
	case v.Kind() == reflect.Struct:
		return decodeStruct(params, key+".", v)
	case v.Kind() == reflect.String:
		v.SetString(raw)
	case v.Kind() == reflect.Bool:
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return invalid(key, "true or false")
		}
		v.SetBool(b)
	case v.Kind() == reflect.Int32 || v.Kind() == reflect.Int64:
		n, err := strconv.ParseInt(raw, 10, v.Type().Bits())
		if err != nil {
			return invalid(key, "a whole number")
		}
		v.SetInt(n)
	default:
		return fmt.Errorf("awsquery can't decode %s into %s", key, v.Type())
	}
	return nil
}

// Encode turns a struct, or a pointer to one, into request parameters. It's the inverse of
// Decode, used to test that both directions agree.
func Encode(v any) (url.Values, error) {
	params := url.Values{}
	rv := reflect.Indirect(reflect.ValueOf(v))
	return params, encodeStruct(params, "", rv)
}

func encodeStruct(params url.Values, prefix string, v reflect.Value) error {
	t := v.Type()
	for i := range t.NumField() {
		tag := t.Field(i).Tag.Get("query")
		if tag == "" {
			continue
		}
		o := parseTag(tag)
		if err := encodeField(params, prefix+o.name, o, v.Field(i)); err != nil {
			return err
		}
	}
	return nil
}

func encodeField(params url.Values, key string, o tagOptions, f reflect.Value) error {
	switch {
	case f.Type() == blobType:
		if f.Len() == 0 {
			return nil
		}
		return encodeValue(params, key, f)
	case f.Kind() == reflect.Map:
		keys := f.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
		for i, k := range keys {
			params.Set(entryKey(key, i+1)+".key", k.String())
			if err := encodeValue(params, entryKey(key, i+1)+".value", f.MapIndex(k)); err != nil {
				return err
			}
		}
		return nil
	case f.Kind() == reflect.Slice:
		for i := range f.Len() {
			if err := encodeValue(params, o.itemKey(key, i+1), f.Index(i)); err != nil {
				return err
			}
		}
		return nil
	case f.Kind() == reflect.Pointer:
		if f.IsNil() {
			return nil
		}
		return encodeValue(params, key, f.Elem())
	case f.Kind() == reflect.String && f.String() == "":
		return nil
	}
	return encodeValue(params, key, f)
}

func encodeValue(params url.Values, key string, v reflect.Value) error {
	switch {
	case v.Type() == blobType:
		params.Set(key, base64.StdEncoding.EncodeToString(v.Bytes()))
	case v.Type() == timeType:
		params.Set(key, v.Interface().(time.Time).UTC().Format(time.RFC3339Nano))
	case v.Kind() == reflect.Struct:
		return encodeStruct(params, key+".", v)
	case v.Kind() == reflect.String:
		params.Set(key, v.String())
	case v.Kind() == reflect.Bool:
		params.Set(key, strconv.FormatBool(v.Bool()))
	case v.Kind() == reflect.Int32 || v.Kind() == reflect.Int64:
		params.Set(key, strconv.FormatInt(v.Int(), 10))
	default:
		return fmt.Errorf("awsquery can't encode %s from %s", key, v.Type())
	}
	return nil
}

// Serve runs the Action a request names, if its Version matches.
func Serve(w http.ResponseWriter, r *http.Request, version, namespace string, ops map[string]Operation) {
	if r.Method != http.MethodPost {
		WriteError(w, &awserr.Error{Type: "InvalidAction", Status: http.StatusBadRequest, Message: "Requests must use POST"}, namespace)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		WriteError(w, &awserr.Error{Type: "RequestEntityTooLarge", Status: http.StatusRequestEntityTooLarge, Message: "The request body couldn't be read"}, namespace)
		return
	}
	params, err := url.ParseQuery(string(body))
	if err != nil || len(params) > maxParams {
		WriteError(w, &awserr.Error{Type: "MalformedQueryString", Status: http.StatusBadRequest, Message: "The request parameters aren't valid"}, namespace)
		return
	}
	action := params.Get("Action")
	op, ok := ops[action]
	if !ok {
		WriteError(w, &awserr.Error{Type: "InvalidAction", Status: http.StatusBadRequest, Message: "Unknown action " + action}, namespace)
		return
	}
	if got := params.Get("Version"); got != version {
		WriteError(w, &awserr.Error{Type: "InvalidParameterValue", Status: http.StatusBadRequest, Message: "Version must be " + version}, namespace)
		return
	}
	out, err := op(r.Context(), params)
	if err != nil {
		WriteError(w, err, namespace)
		return
	}
	writeXML(w, http.StatusOK, func(enc *xml.Encoder) {
		response := xml.StartElement{Name: xml.Name{Local: action + "Response"}, Attr: []xml.Attr{{Name: xml.Name{Local: "xmlns"}, Value: namespace}}}
		_ = enc.EncodeToken(response)
		_ = enc.EncodeElement(out, xml.StartElement{Name: xml.Name{Local: action + "Result"}})
		_ = enc.EncodeElement(metadata{RequestID: rand.Text()}, xml.StartElement{Name: xml.Name{Local: "ResponseMetadata"}})
		_ = enc.EncodeToken(response.End())
	})
}

type metadata struct {
	RequestID string `xml:"RequestId"`
}

type errorResponse struct {
	XMLName   xml.Name    `xml:"ErrorResponse"`
	Namespace string      `xml:"xmlns,attr"`
	Error     errorDetail `xml:"Error"`
	RequestID string      `xml:"RequestId"`
}

type errorDetail struct {
	Type    string `xml:"Type"`
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

// WriteError writes err as an AWS Query error response. Errors that aren't an *awserr.Error are
// internal, so their details aren't exposed to the client.
func WriteError(w http.ResponseWriter, err error, namespace string) {
	var e *awserr.Error
	if !errors.As(err, &e) {
		e = &awserr.Error{Type: "InternalFailure", Status: http.StatusInternalServerError, Message: "NexusStack hit an internal error. Check its logs."}
	}
	fault := "Sender"
	if e.Status >= http.StatusInternalServerError {
		fault = "Receiver"
	}
	writeXML(w, e.Status, func(enc *xml.Encoder) {
		_ = enc.Encode(errorResponse{Namespace: namespace, Error: errorDetail{Type: fault, Code: e.Code(), Message: e.Message}, RequestID: rand.Text()})
	})
}

// writeXML renders a response. Generated types contain only kinds encoding/xml supports, so
// encoding can't fail.
func writeXML(w http.ResponseWriter, status int, build func(*xml.Encoder)) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	build(enc)
	_ = enc.Flush()
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes()) // A failed write means the client has gone away.
}
