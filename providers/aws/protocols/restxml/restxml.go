// Package restxml implements the AWS REST-XML protocol, which S3 uses. The method and path
// choose the operation, and members travel in the path, the query string, headers and an
// XML body.
//
// Generated struct fields carry an http tag that says where each one travels:
//
//	http:"label=Name"       a path segment
//	http:"query=name"       a query parameter, repeated for a list
//	http:"header=Name"      a header, comma-separated for a list
//	http:"headers=prefix-"  every header that starts with the prefix, as a map
//	http:"payload=Root"     the whole body: a stream, bytes, text, or an XML element named Root
//
// A timestamp in a header or query can add format=http-date, date-time or epoch-seconds.
// Fields without an http tag form the XML body.
package restxml

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
)

// Route says where an operation lives and how its response is shaped.
type Route struct {
	Method string
	// Path is a pattern such as /{Bucket}/{Key+}, where a label ending in + takes the rest
	// of the path, slashes included.
	Path string
	// Query holds parameters a request must have. An empty value accepts any value.
	Query map[string]string
	// ID is the x-id parameter clients send to tell apart operations that share a route.
	ID     string
	Status int
	// InputRoot and Root name the XML elements of the request and response bodies.
	InputRoot string
	Root      string
	// Unwrapped means the response body is the single body member's own element.
	Unwrapped bool
}

// Operation is a route and the code that runs it.
type Operation struct {
	Route
	run func(ctx context.Context, r *http.Request, labels map[string]string) (any, error)
}

// Op adapts a typed handler into an Operation, decoding and validating its input.
func Op[T any, PT interface {
	*T
	Validate() error
}, O any](route Route, fn func(context.Context, PT) (O, error)) Operation {
	return Operation{Route: route, run: func(ctx context.Context, r *http.Request, labels map[string]string) (any, error) {
		in := PT(new(T))
		if err := DecodeRequest(r, labels, in); err != nil {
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
	}}
}

type segment struct {
	text   string // The literal text, or the label's name.
	label  bool
	greedy bool
}

type entry struct {
	name string
	op   Operation
	path []segment
}

// Router finds the operation a request is for and runs it.
type Router struct {
	namespace string
	entries   []entry
}

// NewRouter returns a Router for ops, whose responses use the XML namespace given.
func NewRouter(namespace string, ops map[string]Operation) *Router {
	rt := &Router{namespace: namespace}
	for _, name := range slices.Sorted(maps.Keys(ops)) {
		op := ops[name]
		rt.entries = append(rt.entries, entry{name: name, op: op, path: parsePath(op.Path)})
	}
	return rt
}

func parsePath(pattern string) []segment {
	var out []segment
	for _, part := range strings.Split(strings.Trim(pattern, "/"), "/") {
		switch {
		case part == "":
		case strings.HasPrefix(part, "{") && strings.HasSuffix(part, "+}"):
			out = append(out, segment{text: part[1 : len(part)-2], label: true, greedy: true})
		case strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}"):
			out = append(out, segment{text: part[1 : len(part)-1], label: true})
		default:
			out = append(out, segment{text: part})
		}
	}
	return out
}

// matchPath matches an escaped request path against a pattern, returning the labels'
// values. A trailing slash is allowed after the last segment, unless that's greedy.
func matchPath(pattern []segment, escaped string) (map[string]string, bool) {
	parts := strings.Split(strings.TrimPrefix(escaped, "/"), "/")
	labels := map[string]string{}
	i := 0
	for _, seg := range pattern {
		if i >= len(parts) {
			return nil, false
		}
		raw := parts[i]
		if seg.greedy {
			raw = strings.Join(parts[i:], "/")
			i = len(parts) - 1
		}
		i++
		if !seg.label {
			if raw != seg.text {
				return nil, false
			}
			continue
		}
		// A bad escape gives "", which never matches. Requests can't have one anyway: the
		// server rejects them, and EscapedPath always returns valid escapes.
		value, _ := url.PathUnescape(raw)
		if value == "" {
			return nil, false
		}
		labels[seg.text] = value
	}
	rest := parts[i:]
	if len(rest) > 1 || len(rest) == 1 && rest[0] != "" {
		return nil, false
	}
	return labels, true
}

// matchQuery reports whether a request has every parameter a route requires, and how many
// those are, so the most specific route wins.
func matchQuery(required map[string]string, query url.Values) (int, bool) {
	for key, want := range required {
		got, ok := query[key]
		if !ok || want != "" && got[0] != want {
			return 0, false
		}
	}
	return len(required), true
}

// Match finds the operation a request is for, and the values of its path labels. A route
// whose ID matches the request's x-id wins. Otherwise the route that requires the most query
// parameters wins, and routes that tie are taken in name order, so the choice never depends
// on map order.
func (rt *Router) Match(r *http.Request) (string, map[string]string, error) {
	query := r.URL.Query()
	id := query.Get("x-id")
	best, bestScore := -1, -1
	var bestLabels map[string]string
	for i, e := range rt.entries {
		if e.op.Method != r.Method {
			continue
		}
		labels, ok := matchPath(e.path, r.URL.EscapedPath())
		if !ok {
			continue
		}
		score, ok := matchQuery(e.op.Query, query)
		if !ok {
			continue
		}
		if id != "" && e.op.ID == id {
			score = math.MaxInt // A client that names the operation is never second-guessed.
		}
		if score > bestScore {
			best, bestScore, bestLabels = i, score, labels
		}
	}
	if best < 0 {
		return "", nil, &awserr.Error{Type: "MethodNotAllowed", Status: http.StatusMethodNotAllowed, Message: "The specified method is not allowed against this resource."}
	}
	return rt.entries[best].name, bestLabels, nil
}

func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	requestID := newRequestID()
	w.Header().Set("x-amz-request-id", requestID)
	w.Header().Set("x-amz-id-2", base64.StdEncoding.EncodeToString([]byte(requestID)))
	name, labels, err := rt.Match(r)
	if err != nil {
		writeError(w, err, requestID)
		return
	}
	e := rt.entries[slices.IndexFunc(rt.entries, func(e entry) bool { return e.name == name })]
	out, err := e.op.run(r.Context(), r, labels)
	if err != nil {
		writeError(w, err, requestID)
		return
	}
	if err := EncodeResponse(w, e.op.Route, rt.namespace, out); err != nil {
		writeError(w, err, requestID)
	}
}

func newRequestID() string { return rand.Text()[:16] }

// WriteError writes err as an S3-style XML error. Errors that aren't an *awserr.Error are
// internal, so their details aren't exposed to the client.
func WriteError(w http.ResponseWriter, err error) {
	writeError(w, err, newRequestID())
}

func writeError(w http.ResponseWriter, err error, requestID string) {
	var e *awserr.Error
	if !errors.As(err, &e) {
		e = &awserr.Error{Type: "InternalError", Status: http.StatusInternalServerError, Message: "NexusStack hit an internal error. Check its logs."}
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	start := xml.StartElement{Name: xml.Name{Local: "Error"}}
	_ = enc.EncodeToken(start)
	element := func(name, value string) {
		_ = enc.EncodeElement(value, xml.StartElement{Name: xml.Name{Local: name}})
	}
	element("Code", e.Code())
	element("Message", e.Message)
	for _, name := range slices.Sorted(maps.Keys(e.Fields)) {
		element(name, fmt.Sprint(e.Fields[name]))
	}
	element("RequestId", requestID)
	_ = enc.EncodeToken(start.End())
	_ = enc.Flush() // Writing to a buffer can't fail, and these are all plain strings.
	for name, value := range e.Headers {
		w.Header().Set(name, value)
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(e.Status)
	_, _ = w.Write(buf.Bytes()) // A failed write means the client has gone away.
}
