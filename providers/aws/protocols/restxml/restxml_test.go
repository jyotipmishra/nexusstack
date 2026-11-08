package restxml

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
)

const ns = "https://r.test/doc/"

type getIn struct {
	Bucket string            `http:"label=Bucket" xml:"-"`
	Key    string            `http:"label=Key" xml:"-"`
	Max    *int32            `http:"query=max-keys" xml:"-"`
	Big    *int64            `http:"header=x-big" xml:"-"`
	On     *bool             `http:"query=on" xml:"-"`
	Since  *time.Time        `http:"header=If-Modified-Since,format=http-date" xml:"-"`
	Until  *time.Time        `http:"header=x-until,format=date-time" xml:"-"`
	Epoch  *time.Time        `http:"header=x-epoch,format=epoch-seconds" xml:"-"`
	After  *time.Time        `http:"query=after" xml:"-"`
	Names  []string          `http:"header=x-names" xml:"-"`
	IDs    []string          `http:"query=id" xml:"-"`
	Counts []int32           `http:"query=count" xml:"-"`
	Meta   map[string]string `http:"headers=x-amz-meta-" xml:"-"`
}

func (*getIn) Validate() error { return nil }

type getOut struct {
	Body   io.ReadCloser     `http:"payload" xml:"-"`
	Length *int64            `http:"header=Content-Length" xml:"-"`
	Meta   map[string]string `http:"headers=x-amz-meta-" xml:"-"`
}

type tagging struct {
	Tags []string `xml:"Tag,omitempty"`
}

type putIn struct {
	Bucket  string   `http:"label=Bucket" xml:"-"`
	Tagging *tagging `http:"payload=Tagging" xml:"-"`
}

func (v *putIn) Validate() error {
	if v.Tagging == nil {
		return awserr.MissingParameter("Tagging")
	}
	return nil
}

type rawIn struct {
	Data []byte `http:"payload" xml:"-"`
}

func (*rawIn) Validate() error { return nil }

type textIn struct {
	Policy string `http:"payload" xml:"-"`
}

func (*textIn) Validate() error { return nil }

type streamIn struct {
	Body io.ReadCloser `http:"payload" xml:"-"`
}

func (*streamIn) Validate() error { return nil }

type selectIn struct {
	Bucket     string `http:"label=Bucket" xml:"-"`
	Expression string `xml:"Expression,omitempty"`
}

func (*selectIn) Validate() error { return nil }

type listOut struct {
	Region string   `http:"header=x-amz-bucket-region" xml:"-"`
	Name   string   `xml:"Name,omitempty"`
	Keys   []string `xml:"Keys>Key,omitempty"`
}

type headersOut struct {
	Names []string          `http:"header=x-names" xml:"-"`
	Since *time.Time        `http:"header=Last-Modified,format=http-date" xml:"-"`
	Meta  map[string]string `http:"headers=x-amz-meta-" xml:"-"`
	On    *bool             `http:"header=x-on" xml:"-"`
	Count *int32            `http:"header=x-count" xml:"-"`
}

type whereOut struct {
	LocationConstraint string `xml:"LocationConstraint"`
}

type unit struct{}

func (*unit) Validate() error { return nil }

// broken can't be encoded as XML, so it exercises encoding failures.
type broken struct {
	Bad map[string]string `xml:"Bad"`
}

type brokenPayload struct {
	Bad *broken `http:"payload=Bad" xml:"-"`
}

var (
	getRoute    = Route{Method: "GET", Path: "/{Bucket}/{Key+}", ID: "Get", Status: 200}
	putRoute    = Route{Method: "PUT", Path: "/{Bucket}", Query: map[string]string{"tagging": ""}, Status: 204}
	listRoute   = Route{Method: "GET", Path: "/{Bucket}", Status: 200, Root: "ListResult"}
	whereRoute  = Route{Method: "GET", Path: "/{Bucket}", Query: map[string]string{"location": ""}, Status: 200, Root: "LocationConstraint", Unwrapped: true}
	selectRoute = Route{Method: "POST", Path: "/{Bucket}", Query: map[string]string{"select": "", "select-type": "2"}, Status: 200, InputRoot: "SelectRequest"}
)

func ptr[T any](v T) *T { return &v }

func testOps(t *testing.T) map[string]Operation {
	t.Helper()
	return map[string]Operation{
		"Get": Op(getRoute, func(_ context.Context, in *getIn) (*getOut, error) {
			return &getOut{Body: io.NopCloser(strings.NewReader("hello " + in.Key)), Length: ptr(int64(6 + len(in.Key))), Meta: map[string]string{"color": "red"}}, nil
		}),
		"Copy":    Op(Route{Method: "GET", Path: "/{Bucket}/{Key+}", ID: "Copy"}, func(context.Context, *getIn) (*unit, error) { return nil, nil }),
		"PutTags": Op(putRoute, func(context.Context, *putIn) (*unit, error) { return nil, nil }),
		"List": Op(listRoute, func(_ context.Context, in *selectIn) (*listOut, error) {
			if in.Bucket == "fail" {
				return nil, errors.New("disk on fire")
			}
			if in.Bucket == "missing" {
				return nil, &awserr.Error{Type: "a#NoSuchBucket", Status: http.StatusNotFound, Message: "gone", Fields: map[string]any{"BucketName": "missing"}}
			}
			return &listOut{Region: "us-west-2", Name: in.Bucket, Keys: []string{"a", "b"}}, nil
		}),
		"ListV2": Op(Route{Method: "GET", Path: "/{Bucket}", Query: map[string]string{"list-type": "2"}, Root: "ListResult"}, func(_ context.Context, in *selectIn) (*listOut, error) {
			return &listOut{Name: "v2"}, nil
		}),
		"Where": Op(whereRoute, func(context.Context, *selectIn) (*whereOut, error) {
			return &whereOut{LocationConstraint: "eu-west-1"}, nil
		}),
		"Root": Op(Route{Method: "GET", Path: "/", ID: "Root"}, func(context.Context, *unit) (*unit, error) { return &unit{}, nil }),
		"Broken": Op(Route{Method: "GET", Path: "/{Bucket}", Query: map[string]string{"broken": ""}, Root: "B"}, func(context.Context, *selectIn) (*broken, error) {
			return &broken{Bad: map[string]string{"a": "b"}}, nil
		}),
	}
}

func TestMatch(t *testing.T) {
	rt := NewRouter(ns, testOps(t))
	for _, tc := range []struct {
		method, target, want string
		labels               map[string]string
	}{
		{"GET", "/b/k/with/slash?x-id=Get", "Get", map[string]string{"Bucket": "b", "Key": "k/with/slash"}},
		{"GET", "/b/a%20b?x-id=Get", "Get", map[string]string{"Bucket": "b", "Key": "a b"}},
		{"GET", "/b//lead", "Copy", map[string]string{"Bucket": "b", "Key": "/lead"}},
		{"GET", "/b/dir/", "Copy", map[string]string{"Bucket": "b", "Key": "dir/"}},
		// Routes that tie are taken in name order unless x-id names one.
		{"GET", "/b/k", "Copy", map[string]string{"Bucket": "b", "Key": "k"}},
		{"GET", "/b/k?x-id=Nope", "Copy", map[string]string{"Bucket": "b", "Key": "k"}},
		{"GET", "/b?location", "Where", map[string]string{"Bucket": "b"}},
		{"GET", "/b/?location=", "Where", map[string]string{"Bucket": "b"}},
		{"GET", "/b", "List", map[string]string{"Bucket": "b"}},
		{"GET", "/b?list-type=2", "ListV2", map[string]string{"Bucket": "b"}},
		{"GET", "/b?list-type=1", "List", map[string]string{"Bucket": "b"}},
		{"GET", "/", "Root", map[string]string{}},
		{"GET", "/?x-id=Root", "Root", map[string]string{}},
		{"PUT", "/b?tagging", "PutTags", map[string]string{"Bucket": "b"}},
	} {
		r := httptest.NewRequest(tc.method, tc.target, nil)
		name, labels, err := rt.Match(r)
		if err != nil || name != tc.want || !reflect.DeepEqual(labels, tc.labels) {
			t.Errorf("%s %s: got %q %v %v, want %q %v", tc.method, tc.target, name, labels, err, tc.want, tc.labels)
		}
	}
	// A route that names the operation wins even over one that requires more parameters.
	named := NewRouter(ns, map[string]Operation{
		"Acl":  {Route: Route{Method: "GET", Path: "/{Bucket}", Query: map[string]string{"acl": ""}}},
		"Name": {Route: Route{Method: "GET", Path: "/{Bucket}", ID: "Name"}},
	})
	if name, _, _ := named.Match(httptest.NewRequest("GET", "/b?acl&x-id=Name", nil)); name != "Name" {
		t.Errorf("x-id lost to a more specific route: %q", name)
	}
	if name, _, _ := named.Match(httptest.NewRequest("GET", "/b?acl", nil)); name != "Acl" {
		t.Errorf("the more specific route lost: %q", name)
	}
	for _, tc := range []struct{ method, target string }{
		{"DELETE", "/b"},
		{"PUT", "/b"},
		{"GET", "//k"},
		{"PUT", "/b/k?tagging"},
		{"PUT", "/b/x/?tagging"},
	} {
		var e *awserr.Error
		if _, _, err := rt.Match(httptest.NewRequest(tc.method, tc.target, nil)); !errors.As(err, &e) || e.Status != http.StatusMethodNotAllowed || e.Type != "MethodNotAllowed" {
			t.Errorf("%s %s: err = %v", tc.method, tc.target, err)
		}
	}
}

func TestMatchPath(t *testing.T) {
	literal := parsePath("/WriteGetObjectResponse")
	if _, ok := matchPath(literal, "/WriteGetObjectResponse"); !ok {
		t.Error("a literal path didn't match itself")
	}
	if _, ok := matchPath(literal, "/Other"); ok {
		t.Error("a literal path matched another")
	}
	two := parsePath("/{Bucket}/{Key+}")
	for _, path := range []string{"/b", "/b/", "/"} {
		if _, ok := matchPath(two, path); ok {
			t.Errorf("%s matched a pattern that needs a key", path)
		}
	}
	if _, ok := matchPath(parsePath("/{Bucket}"), "/b//"); ok {
		t.Error("two trailing slashes matched")
	}
	if _, ok := matchPath(two, "/b/%zz"); ok {
		t.Error("a bad escape matched")
	}
	if got := parsePath("/"); len(got) != 0 {
		t.Errorf("parsePath(/) = %v", got)
	}
}

func serve(t *testing.T, rt *Router, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	rt.ServeHTTP(w, r)
	return w
}

func TestServe(t *testing.T) {
	rt := NewRouter(ns, testOps(t))

	w := serve(t, rt, httptest.NewRequest("GET", "/b/k?x-id=Get", nil))
	if w.Code != 200 || w.Body.String() != "hello k" || w.Header().Get("Content-Length") != "7" || w.Header().Get("X-Amz-Meta-Color") != "red" {
		t.Errorf("get: %d %q %v", w.Code, w.Body, w.Header())
	}
	id := w.Header().Get("x-amz-request-id")
	if len(id) != 16 || w.Header().Get("x-amz-id-2") == "" || w.Header().Get("Content-Type") != "" {
		t.Errorf("get headers: %v", w.Header())
	}

	w = serve(t, rt, httptest.NewRequest("GET", "/photos", nil))
	want := xml.Header + `<ListResult xmlns="` + ns + `"><Name>photos</Name><Keys><Key>a</Key><Key>b</Key></Keys></ListResult>`
	if w.Code != 200 || w.Body.String() != want || w.Header().Get("x-amz-bucket-region") != "us-west-2" || w.Header().Get("Content-Type") != "application/xml" {
		t.Errorf("list: %d %q %v", w.Code, w.Body, w.Header())
	}

	w = serve(t, rt, httptest.NewRequest("GET", "/b?location", nil))
	if want := xml.Header + `<LocationConstraint xmlns="` + ns + `">eu-west-1</LocationConstraint>`; w.Body.String() != want {
		t.Errorf("unwrapped: %q", w.Body)
	}

	w = serve(t, rt, httptest.NewRequest("PUT", "/b?tagging", strings.NewReader("<Tagging><Tag>a</Tag></Tagging>")))
	if w.Code != 204 || w.Body.Len() != 0 {
		t.Errorf("put: %d %q", w.Code, w.Body)
	}

	w = serve(t, rt, httptest.NewRequest("GET", "/b/k?x-id=Copy", nil))
	if w.Code != 200 || w.Body.Len() != 0 {
		t.Errorf("a nil output with no status: %d %q", w.Code, w.Body)
	}

	w = serve(t, rt, httptest.NewRequest("GET", "/?x-id=Root", nil))
	if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Type") != "" {
		t.Errorf("an empty output: %d %q", w.Code, w.Body)
	}

	for _, tc := range []struct {
		name         string
		r            *http.Request
		status       int
		code, detail string
	}{
		{"no route", httptest.NewRequest("DELETE", "/b", nil), 405, "MethodNotAllowed", ""},
		{"bad input", httptest.NewRequest("GET", "/b/k?x-id=Get&max-keys=x", nil), 400, "InvalidArgument", "max-keys"},
		{"invalid", httptest.NewRequest("PUT", "/b?tagging", nil), 400, "MissingParameter", "Tagging"},
		{"handler error", httptest.NewRequest("GET", "/missing", nil), 404, "NoSuchBucket", "<BucketName>missing</BucketName>"},
		{"internal error", httptest.NewRequest("GET", "/fail", nil), 500, "InternalError", ""},
		{"encoding error", httptest.NewRequest("GET", "/b?broken", nil), 500, "InternalError", ""},
	} {
		w := serve(t, rt, tc.r)
		body := w.Body.String()
		if w.Code != tc.status || !strings.Contains(body, "<Code>"+tc.code+"</Code>") || !strings.Contains(body, tc.detail) {
			t.Errorf("%s: %d %s", tc.name, w.Code, body)
		}
		if !strings.Contains(body, "<RequestId>"+w.Header().Get("x-amz-request-id")+"</RequestId>") {
			t.Errorf("%s: the error's request ID doesn't match its header: %s", tc.name, body)
		}
	}
	if w := serve(t, rt, httptest.NewRequest("GET", "/fail", nil)); strings.Contains(w.Body.String(), "fire") {
		t.Errorf("an internal error leaked: %s", w.Body)
	}
}

func TestWriteError(t *testing.T) {
	w := httptest.NewRecorder()
	WriteError(w, &awserr.Error{Type: "PermanentRedirect", Status: http.StatusMovedPermanently, Message: "Use the other region",
		Fields: map[string]any{"Endpoint": "s3.eu-west-1", "Bucket": "b"}, Headers: map[string]string{"x-amz-bucket-region": "eu-west-1"}})
	want := xml.Header + "<Error><Code>PermanentRedirect</Code><Message>Use the other region</Message><Bucket>b</Bucket><Endpoint>s3.eu-west-1</Endpoint><RequestId>"
	if w.Code != 301 || !strings.HasPrefix(w.Body.String(), want) || w.Header().Get("x-amz-bucket-region") != "eu-west-1" || w.Header().Get("Content-Type") != "application/xml" {
		t.Errorf("%d %q %v", w.Code, w.Body, w.Header())
	}
}

func TestDecodeRequest(t *testing.T) {
	r := httptest.NewRequest("GET", "/b/k?max-keys=5&on=true&after=2026-01-02T03:04:05.5Z&id=1&id=2&count=3&count=4", nil)
	r.Header.Set("x-big", "9000000000")
	r.Header.Set("If-Modified-Since", "Fri, 02 Jan 2026 03:04:05 GMT")
	r.Header.Set("x-until", "2026-01-02T03:04:05Z")
	r.Header.Set("x-epoch", "1767323045.25")
	r.Header.Add("x-names", "a, b")
	r.Header.Add("x-names", "c")
	r.Header.Set("X-Amz-Meta-Color", "red")
	r.Header.Set("X-Amz-Meta-", "ignored")
	var in getIn
	if err := DecodeRequest(r, map[string]string{"Bucket": "b", "Key": "k"}, &in); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	want := getIn{
		Bucket: "b", Key: "k", Max: ptr(int32(5)), Big: ptr(int64(9000000000)), On: ptr(true),
		Since: &at, Until: &at, Epoch: ptr(at.Add(250 * time.Millisecond)), After: ptr(at.Add(500 * time.Millisecond)),
		Names: []string{"a", "b", "c"}, IDs: []string{"1", "2"}, Counts: []int32{3, 4}, Meta: map[string]string{"color": "red"},
	}
	if !reflect.DeepEqual(in, want) {
		t.Errorf("got %+v\nwant %+v", in, want)
	}

	for name, tc := range map[string]struct {
		query, header, value string
	}{
		"int":         {query: "max-keys=x"},
		"int range":   {query: "max-keys=9000000000"},
		"bool":        {query: "on=maybe"},
		"date-time":   {query: "after=yesterday"},
		"list item":   {query: "count=1&count=x"},
		"long header": {header: "x-big", value: "x"},
		"http date":   {header: "If-Modified-Since", value: "2026-01-02"},
		"epoch":       {header: "x-epoch", value: "soon"},
		"epoch nan":   {header: "x-epoch", value: "NaN"},
		"epoch inf":   {header: "x-epoch", value: "+Inf"},
	} {
		r := httptest.NewRequest("GET", "/b/k?"+tc.query, nil)
		if tc.header != "" {
			r.Header.Set(tc.header, tc.value)
		}
		var e *awserr.Error
		if err := DecodeRequest(r, nil, &getIn{}); !errors.As(err, &e) || e.Type != "InvalidArgument" || e.Status != 400 {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
func (failingBody) Close() error             { return nil }

func TestDecodePayloads(t *testing.T) {
	var put putIn
	r := httptest.NewRequest("PUT", "/b?tagging", strings.NewReader(`<Tagging xmlns="`+ns+`"><Tag>a</Tag><Tag>b</Tag></Tagging>`))
	if err := DecodeRequest(r, nil, &put); err != nil || !reflect.DeepEqual(put.Tagging, &tagging{Tags: []string{"a", "b"}}) {
		t.Errorf("structure: %+v %v", put.Tagging, err)
	}
	put = putIn{}
	if err := DecodeRequest(httptest.NewRequest("PUT", "/b", strings.NewReader("  \n")), nil, &put); err != nil || put.Tagging != nil {
		t.Errorf("an empty body: %+v %v", put.Tagging, err)
	}

	var raw rawIn
	if err := DecodeRequest(httptest.NewRequest("PUT", "/", strings.NewReader("\x00\x01")), nil, &raw); err != nil || string(raw.Data) != "\x00\x01" {
		t.Errorf("bytes: %q %v", raw.Data, err)
	}
	raw = rawIn{}
	r = httptest.NewRequest("PUT", "/", nil)
	r.Body = nil
	if err := DecodeRequest(r, nil, &raw); err != nil || raw.Data != nil {
		t.Errorf("no body: %q %v", raw.Data, err)
	}
	var text textIn
	if err := DecodeRequest(httptest.NewRequest("PUT", "/", strings.NewReader(`{"Version":"2012-10-17"}`)), nil, &text); err != nil || text.Policy != `{"Version":"2012-10-17"}` {
		t.Errorf("text: %q %v", text.Policy, err)
	}

	var stream streamIn
	r = httptest.NewRequest("PUT", "/", strings.NewReader("data"))
	if err := DecodeRequest(r, nil, &stream); err != nil || stream.Body != r.Body {
		t.Errorf("a stream wasn't handed over: %v", err)
	}
	stream = streamIn{}
	r.Body = http.NoBody
	if err := DecodeRequest(r, nil, &stream); err != nil || stream.Body != nil {
		t.Errorf("an absent stream was set: %v", err)
	}
	r.Body = nil
	if err := DecodeRequest(r, nil, &stream); err != nil || stream.Body != nil {
		t.Errorf("a nil body was set: %v", err)
	}

	var sel selectIn
	if err := DecodeRequest(httptest.NewRequest("POST", "/b", strings.NewReader("<SelectRequest><Expression>SELECT 1</Expression></SelectRequest>")), map[string]string{"Bucket": "b"}, &sel); err != nil || sel != (selectIn{Bucket: "b", Expression: "SELECT 1"}) {
		t.Errorf("body members: %+v %v", sel, err)
	}
	sel = selectIn{}
	if err := DecodeRequest(httptest.NewRequest("POST", "/b", nil), nil, &sel); err != nil || sel != (selectIn{}) {
		t.Errorf("no body: %+v %v", sel, err)
	}

	for name, tc := range map[string]struct {
		into any
		body io.ReadCloser
		want string
	}{
		"payload xml":  {&putIn{}, io.NopCloser(strings.NewReader("<Tagging><Tag>")), "MalformedXML"},
		"body xml":     {&selectIn{}, io.NopCloser(strings.NewReader("<Select>")), "MalformedXML"},
		"payload read": {&rawIn{}, failingBody{}, "IncompleteBody"},
		"body read":    {&selectIn{}, failingBody{}, "IncompleteBody"},
	} {
		r := httptest.NewRequest("PUT", "/", nil)
		r.Body = tc.body
		var e *awserr.Error
		if err := DecodeRequest(r, nil, tc.into); !errors.As(err, &e) || e.Type != tc.want || e.Status != 400 {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

type closeCounter struct {
	io.Reader
	closed int
}

func (c *closeCounter) Close() error { c.closed++; return nil }

func TestEncodeResponse(t *testing.T) {
	body := &closeCounter{Reader: strings.NewReader("data")}
	w := httptest.NewRecorder()
	if err := EncodeResponse(w, getRoute, ns, &getOut{Body: body, Length: ptr(int64(4))}); err != nil {
		t.Fatal(err)
	}
	if w.Body.String() != "data" || body.closed != 1 || w.Header().Get("Content-Length") != "4" {
		t.Errorf("stream: %q closed %d %v", w.Body, body.closed, w.Header())
	}

	w = httptest.NewRecorder()
	if err := EncodeResponse(w, Route{Status: 201}, ns, (*getOut)(nil)); err != nil || w.Code != 201 || w.Body.Len() != 0 {
		t.Errorf("a typed nil: %d %q %v", w.Code, w.Body, err)
	}
	w = httptest.NewRecorder()
	if err := EncodeResponse(w, Route{}, ns, nil); err != nil || w.Code != 200 {
		t.Errorf("nil: %d %v", w.Code, err)
	}

	w = httptest.NewRecorder()
	if err := EncodeResponse(w, Route{}, "", &rawIn{Data: []byte("raw")}); err != nil || w.Body.String() != "raw" {
		t.Errorf("bytes: %q %v", w.Body, err)
	}
	w = httptest.NewRecorder()
	if err := EncodeResponse(w, Route{}, "", &textIn{Policy: "{}"}); err != nil || w.Body.String() != "{}" || w.Header().Get("Content-Type") != "" {
		t.Errorf("text: %q %v", w.Body, err)
	}
	w = httptest.NewRecorder()
	if err := EncodeResponse(w, Route{}, ns, &putIn{Tagging: &tagging{Tags: []string{"a"}}}); err != nil || w.Body.String() != xml.Header+`<Tagging xmlns="`+ns+`"><Tag>a</Tag></Tagging>` {
		t.Errorf("structure: %q %v", w.Body, err)
	}
	w = httptest.NewRecorder()
	if err := EncodeResponse(w, Route{}, "", &putIn{Tagging: &tagging{}}); err != nil || w.Body.String() != xml.Header+`<Tagging></Tagging>` {
		t.Errorf("no namespace: %q %v", w.Body, err)
	}
	if err := EncodeResponse(httptest.NewRecorder(), Route{}, ns, &brokenPayload{Bad: &broken{Bad: map[string]string{}}}); err == nil {
		t.Error("an unencodable payload didn't fail")
	}

	out := headersOut{Names: []string{"a", "b"}, Since: ptr(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)), Meta: map[string]string{"k": "v"}, On: ptr(false), Count: ptr(int32(3))}
	w = httptest.NewRecorder()
	if err := EncodeResponse(w, Route{}, ns, &out); err != nil {
		t.Fatal(err)
	}
	if h := w.Header(); h.Get("x-names") != "a,b" || h.Get("Last-Modified") != "Fri, 02 Jan 2026 03:04:05 GMT" || h.Get("x-amz-meta-k") != "v" || h.Get("x-on") != "false" || h.Get("x-count") != "3" {
		t.Errorf("headers: %v", h)
	}
	var back headersOut
	if err := DecodeResponse(w.Result(), Route{}, &back); err != nil || !reflect.DeepEqual(back, out) {
		t.Errorf("headers round trip: %+v %v", back, err)
	}
}

func TestFormats(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 250_000_000, time.FixedZone("x", 3600))
	for format, want := range map[string]string{
		formatHTTPDate: "Fri, 02 Jan 2026 02:04:05 GMT",
		formatDateTime: "2026-01-02T02:04:05.250Z",
		formatEpoch:    "1767319445.25",
		"":             "2026-01-02T02:04:05.250Z",
	} {
		if got := formatTime(at, format); got != want {
			t.Errorf("%q: %s, want %s", format, got, want)
		}
	}
	if got, err := parseTime("-1.5", formatEpoch); err != nil || !got.Equal(time.Unix(-1, -500_000_000)) {
		t.Errorf("negative epoch: %v %v", got, err)
	}
}

func TestNewRequestRoundTrip(t *testing.T) {
	rt := NewRouter(ns, testOps(t))
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	in := &getIn{Bucket: "b", Key: "dir/a b+c", Max: ptr(int32(2)), On: ptr(true), After: &at, Since: &at, IDs: []string{"1", "2"}, Counts: []int32{7}, Meta: map[string]string{"k": "v"}}
	r, err := NewRequest(getRoute, ns, in)
	if err != nil {
		t.Fatal(err)
	}
	if r.URL.EscapedPath() != "/b/dir/a%20b+c" || r.URL.Query().Get("x-id") != "Get" {
		t.Errorf("url: %s", r.URL)
	}
	name, labels, err := rt.Match(r)
	if err != nil || name != "Get" {
		t.Fatalf("routed to %q: %v", name, err)
	}
	var got getIn
	if err := DecodeRequest(r, labels, &got); err != nil || !reflect.DeepEqual(&got, in) {
		t.Errorf("got %+v, %v", got, err)
	}

	r, err = NewRequest(putRoute, ns, &putIn{Bucket: "b", Tagging: &tagging{Tags: []string{"t"}}})
	if err != nil {
		t.Fatal(err)
	}
	if name, _, err := rt.Match(r); err != nil || name != "PutTags" || r.URL.RawQuery != "tagging=" {
		t.Errorf("put: %q %s %v", name, r.URL, err)
	}
	if data, _ := io.ReadAll(r.Body); string(data) != xml.Header+`<Tagging xmlns="`+ns+`"><Tag>t</Tag></Tagging>` {
		t.Errorf("put body: %s", data)
	}

	r, err = NewRequest(selectRoute, ns, &selectIn{Bucket: "b", Expression: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(r.Body); string(data) != xml.Header+`<SelectRequest xmlns="`+ns+`"><Expression>x</Expression></SelectRequest>` {
		t.Errorf("select body: %s", data)
	}
	r, err = NewRequest(Route{Method: "POST", Path: "/WriteGetObjectResponse"}, ns, &unit{})
	if err != nil || r.URL.String() != "http://localhost/WriteGetObjectResponse" {
		t.Errorf("literal: %v %v", r.URL, err)
	}
	r, err = NewRequest(Route{Method: "GET", Path: "/"}, ns, &unit{})
	if err != nil || r.URL.String() != "http://localhost/" {
		t.Errorf("root: %v %v", r.URL, err)
	}
	if _, err := NewRequest(Route{Method: "GET", Path: "/"}, ns, &brokenPayload{Bad: &broken{Bad: map[string]string{}}}); err == nil {
		t.Error("an unencodable payload didn't fail")
	}
	if _, err := NewRequest(Route{Method: "BAD METHOD", Path: "/"}, ns, &unit{}); err == nil {
		t.Error("an invalid method didn't fail")
	}
}

func TestDecodeResponse(t *testing.T) {
	w := httptest.NewRecorder()
	if err := EncodeResponse(w, listRoute, ns, &listOut{Region: "r", Name: "n", Keys: []string{"k"}}); err != nil {
		t.Fatal(err)
	}
	var list listOut
	if err := DecodeResponse(w.Result(), listRoute, &list); err != nil || !reflect.DeepEqual(list, listOut{Region: "r", Name: "n", Keys: []string{"k"}}) {
		t.Errorf("list: %+v %v", list, err)
	}
	w = httptest.NewRecorder()
	if err := EncodeResponse(w, whereRoute, ns, &whereOut{LocationConstraint: "eu-west-1"}); err != nil {
		t.Fatal(err)
	}
	var where whereOut
	if err := DecodeResponse(w.Result(), whereRoute, &where); err != nil || where.LocationConstraint != "eu-west-1" {
		t.Errorf("unwrapped: %+v %v", where, err)
	}
}

func FuzzServe(f *testing.F) {
	f.Add("GET", "/b/k?x-id=Get&max-keys=1", "x-epoch", "1.5", "")
	f.Add("PUT", "/b?tagging", "x-big", "1", "<Tagging><Tag>a</Tag></Tagging>")
	f.Add("POST", "/b?select&select-type=2", "If-Modified-Since", "bad", "<SelectRequest>")
	f.Fuzz(func(t *testing.T, method, target, header, value, body string) {
		if !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
		r, err := http.NewRequest(method, "http://localhost"+target, strings.NewReader(body))
		if err != nil {
			return
		}
		r.Header.Set(header, value)
		rt := NewRouter(ns, map[string]Operation{
			"Get":    Op(getRoute, func(context.Context, *getIn) (*getOut, error) { return &getOut{}, nil }),
			"Put":    Op(putRoute, func(context.Context, *putIn) (*unit, error) { return nil, nil }),
			"Select": Op(selectRoute, func(context.Context, *selectIn) (*unit, error) { return &unit{}, nil }),
			"List":   Op(listRoute, func(_ context.Context, in *selectIn) (*listOut, error) { return &listOut{Name: in.Bucket}, nil }),
		})
		w := httptest.NewRecorder()
		rt.ServeHTTP(w, r)
		if w.Code >= 500 {
			t.Fatalf("%s %s: %d %s", method, target, w.Code, w.Body)
		}
	})
}
