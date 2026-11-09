package s3

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// appRules allows an app on localhost:3000 to read and upload with any header, and every
// other origin to read.
var appRules = &gen.CORSConfiguration{CORSRules: []gen.CORSRule{
	{AllowedOrigins: []string{"http://localhost:3000"}, AllowedMethods: []string{"GET", "PUT"}, AllowedHeaders: []string{"*"},
		ExposeHeaders: []string{"ETag", "x-amz-version-id"}, MaxAgeSeconds: ptr(int32(600))},
	{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}, AllowedHeaders: []string{"X-Amz-*"}},
}}

func (e *env) putCORS(t *testing.T, cfg *gen.CORSConfiguration) {
	t.Helper()
	if _, err := e.s.PutBucketCors(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketCorsRequest{Bucket: "bkt", CORSConfiguration: cfg}); err != nil {
		t.Fatal(err)
	}
}

// preflightTo sends a browser's preflight request: no credentials, so no principal.
func (e *env) preflightTo(target string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("OPTIONS", target, nil)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	return w
}

func TestBucketCors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.GetBucketCors(e.ctx, &gen.GetBucketCorsRequest{Bucket: "bkt"})
	if e := wantCode(t, err, "NoSuchCORSConfiguration", 404); e.Fields["BucketName"] != "bkt" {
		t.Fatal(e.Fields)
	}
	e.putCORS(t, appRules)
	got, err := e.s.GetBucketCors(e.ctx, &gen.GetBucketCorsRequest{Bucket: "bkt"})
	if err != nil || len(got.CORSRules) != 2 || *got.CORSRules[0].MaxAgeSeconds != 600 || got.CORSRules[1].AllowedHeaders[0] != "X-Amz-*" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := e.s.DeleteBucketCors(e.ctx, &gen.DeleteBucketCorsRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetBucketCors(e.ctx, &gen.GetBucketCorsRequest{Bucket: "bkt"})
	wantCode(t, err, "NoSuchCORSConfiguration", 404)
	if _, err := e.s.DeleteBucketCors(e.ctx, &gen.DeleteBucketCorsRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
}

func TestBucketCorsErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.PutBucketCors(e.ctx, &gen.PutBucketCorsRequest{Bucket: "bkt", CORSConfiguration: appRules})
	wantCode(t, err, "InvalidRequest", 400)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	rule := func(origins, methods, headers []string) gen.CORSRule {
		return gen.CORSRule{AllowedOrigins: origins, AllowedMethods: methods, AllowedHeaders: headers}
	}
	star, get := []string{"*"}, []string{"GET"}
	tooMany := make([]gen.CORSRule, 101)
	for i := range tooMany {
		tooMany[i] = rule(star, get, nil)
	}
	for _, tc := range []struct {
		rules []gen.CORSRule
		code  string
	}{
		{nil, "MalformedXML"},
		{tooMany, "MalformedXML"},
		{[]gen.CORSRule{rule(nil, get, nil)}, "MalformedXML"},
		{[]gen.CORSRule{rule(star, nil, nil)}, "MalformedXML"},
		{[]gen.CORSRule{rule(star, []string{"PATCH"}, nil)}, "InvalidRequest"},
		{[]gen.CORSRule{rule([]string{"http://*.*.example"}, get, nil)}, "InvalidRequest"},
		{[]gen.CORSRule{rule(star, get, []string{"x-*-*"})}, "InvalidRequest"},
	} {
		_, err := e.s.PutBucketCors(ctx, &gen.PutBucketCorsRequest{Bucket: "bkt", CORSConfiguration: &gen.CORSConfiguration{CORSRules: tc.rules}})
		wantCode(t, err, tc.code, 400)
	}
	_, err = e.s.PutBucketCors(ctx, &gen.PutBucketCorsRequest{Bucket: "missing", CORSConfiguration: appRules})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketCors(e.ctx, &gen.GetBucketCorsRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeleteBucketCors(e.ctx, &gen.DeleteBucketCorsRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketCors(as(other, "us-east-1"), &gen.GetBucketCorsRequest{Bucket: "bkt"})
	wantCode(t, err, "AccessDenied", 403)
}

func TestPreflight(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	w := e.preflightTo("/bkt/k", "Origin", "http://localhost:3000", "Access-Control-Request-Method", "GET")
	if w.Code != 403 || !strings.Contains(w.Body.String(), "CORS is not enabled for this bucket") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	e.putCORS(t, appRules)

	// The app's origin gets its own rule: echoed, with credentials and the headers it asked for.
	w = e.preflightTo("/bkt/k", "Origin", "http://localhost:3000", "Access-Control-Request-Method", "PUT",
		"Access-Control-Request-Headers", "Content-Type, X-Amz-Date,,")
	h := w.Header()
	if w.Code != 200 || h.Get("Access-Control-Allow-Origin") != "http://localhost:3000" || h.Get("Access-Control-Allow-Credentials") != "true" ||
		h.Get("Access-Control-Allow-Methods") != "GET, PUT" || h.Get("Access-Control-Allow-Headers") != "content-type, x-amz-date" ||
		h.Get("Access-Control-Expose-Headers") != "ETag, x-amz-version-id" || h.Get("Access-Control-Max-Age") != "600" || h.Get("Vary") != varyCORS {
		t.Fatalf("%d %v %s", w.Code, h, w.Body)
	}
	// Any other origin matches the wildcard rule, whose headers must match its pattern.
	w = e.preflightTo("/bkt", "Origin", "https://other.example", "Access-Control-Request-Method", "GET", "Access-Control-Request-Headers", "x-amz-date")
	h = w.Header()
	if w.Code != 200 || h.Get("Access-Control-Allow-Origin") != "*" || h.Get("Access-Control-Allow-Credentials") != "" || h.Get("Access-Control-Max-Age") != "" {
		t.Fatalf("%d %v", w.Code, h)
	}
	// A virtual-hosted request names its bucket in the host.
	r := httptest.NewRequest("OPTIONS", "/k", nil)
	r.Host = "bkt.s3.nexus.localhost"
	r.Header.Set("Origin", "http://localhost:3000")
	r.Header.Set("Access-Control-Request-Method", "GET")
	if w := serve(e, r); w.Code != 200 {
		t.Fatalf("virtual host: %d %s", w.Code, w.Body)
	}

	for _, tc := range []struct {
		target  string
		headers []string
		status  int
		message string
	}{
		{"/bkt/k", []string{"Origin", "https://other.example", "Access-Control-Request-Method", "PUT"}, 403, "This CORS request is not allowed"},
		{"/bkt/k", []string{"Origin", "https://other.example", "Access-Control-Request-Method", "GET", "Access-Control-Request-Headers", "content-type"}, 403, "This CORS request is not allowed"},
		{"/bkt/k", []string{"Access-Control-Request-Method", "GET"}, 400, "Origin request header needed"},
		{"/bkt/k", []string{"Origin", "http://localhost:3000"}, 400, "Invalid Access-Control-Request-Method"},
		{"/bkt/k", []string{"Origin", "http://localhost:3000", "Access-Control-Request-Method", "PATCH"}, 400, "Invalid Access-Control-Request-Method"},
		{"/", []string{"Origin", "http://localhost:3000", "Access-Control-Request-Method", "GET"}, 403, "Bucket not found"},
		{"/missing/k", []string{"Origin", "http://localhost:3000", "Access-Control-Request-Method", "GET"}, 404, "NoSuchBucket"},
	} {
		w := e.preflightTo(tc.target, tc.headers...)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.message) || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s %v: %d %s", tc.target, tc.headers, w.Code, w.Body)
		}
	}
}

func TestCorsResponseHeaders(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	get := func(origin string) http.Header {
		r := httptest.NewRequest("GET", "/bkt/k", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := serve(e, r)
		if w.Code != 200 || w.Body.String() != "x" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return w.Header()
	}
	// Without rules, nothing is added.
	if h := get("http://localhost:3000"); h.Get("Vary") != "" || h.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal(h)
	}
	e.putCORS(t, &gen.CORSConfiguration{CORSRules: []gen.CORSRule{{AllowedOrigins: []string{"http://*.local:3000"}, AllowedMethods: []string{"GET"}}}})
	if h := get("http://app.local:3000"); h.Get("Access-Control-Allow-Origin") != "http://app.local:3000" || h.Get("Vary") != varyCORS {
		t.Fatal(h)
	}
	// A request the rules don't allow still runs. Only the browser withholds the response.
	if h := get("http://localhost:3000"); h.Get("Access-Control-Allow-Origin") != "" || h.Get("Vary") != varyCORS {
		t.Fatal(h)
	}
	if h := get(""); h.Get("Vary") != "" {
		t.Fatal(h)
	}
	// Requests without a bucket, or for a missing one, get nothing either.
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Origin", "http://app.local:3000")
	if w := serve(e, r); w.Header().Get("Vary") != "" {
		t.Fatal(w.Header())
	}
	r = httptest.NewRequest("GET", "/missing/k", nil)
	r.Header.Set("Origin", "http://app.local:3000")
	if w := serve(e, r); w.Code != 404 || w.Header().Get("Vary") != "" {
		t.Fatal(w.Code, w.Header())
	}
}

func TestStarMatch(t *testing.T) {
	for _, tc := range []struct {
		pattern, s string
		want       bool
	}{
		{"*", "", true}, {"a", "a", true}, {"a", "b", false}, {"http://*.app", "http://x.app", true},
		{"http://*.app", "http://.app", true}, {"http://*.app", "https://x.app", false}, {"ab*ba", "aba", false}, {"x-*", "x-", true},
	} {
		if got := starMatch(tc.pattern, tc.s); got != tc.want {
			t.Errorf("starMatch(%q, %q) = %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}
}

func TestCorsDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.sabotage(t, `CREATE TRIGGER no_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.s.PutBucketCors(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketCorsRequest{Bucket: "bkt", CORSConfiguration: appRules})
	wantInternal(t, err)
	_, err = e.s.DeleteBucketCors(e.ctx, &gen.DeleteBucketCorsRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER no_update; UPDATE buckets SET cors = 'not json'`)
	_, err = e.s.GetBucketCors(e.ctx, &gen.GetBucketCorsRequest{Bucket: "bkt"})
	wantInternal(t, err)
	if w := e.preflightTo("/bkt/k", "Origin", "http://localhost:3000", "Access-Control-Request-Method", "GET"); w.Code != 500 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	e.sabotage(t, `ALTER TABLE buckets DROP COLUMN cors`)
	_, err = e.s.GetBucketCors(e.ctx, &gen.GetBucketCorsRequest{Bucket: "bkt"})
	wantInternal(t, err)
}
