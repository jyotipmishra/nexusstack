package s3

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func site(index, errorKey string, rules ...gen.RoutingRule) *gen.WebsiteConfiguration {
	c := &gen.WebsiteConfiguration{IndexDocument: &gen.IndexDocument{Suffix: index}, RoutingRules: rules}
	if errorKey != "" {
		c.ErrorDocument = &gen.ErrorDocument{Key: errorKey}
	}
	return c
}

func (e *env) putWebsite(t *testing.T, bucket string, c *gen.WebsiteConfiguration) {
	t.Helper()
	if _, err := e.s.PutBucketWebsite(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketWebsiteRequest{Bucket: bucket, WebsiteConfiguration: c}); err != nil {
		t.Fatal(err)
	}
}

// visit requests a path from a bucket's website endpoint, as a browser would: anonymously.
func (e *env) visit(bucket, method, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Host = bucket + ".s3-website.nexus.localhost:4750"
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	return w
}

func TestBucketWebsite(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.GetBucketWebsite(e.ctx, &gen.GetBucketWebsiteRequest{Bucket: "bkt"})
	if e := wantCode(t, err, "NoSuchWebsiteConfiguration", 404); e.Fields["BucketName"] != "bkt" {
		t.Fatal(e.Fields)
	}
	rule := gen.RoutingRule{Condition: &gen.Condition{KeyPrefixEquals: "docs/"}, Redirect: &gen.Redirect{ReplaceKeyPrefixWith: "documents/", HttpRedirectCode: "302"}}
	e.putWebsite(t, "bkt", site("index.html", "error.html", rule))
	got, err := e.s.GetBucketWebsite(e.ctx, &gen.GetBucketWebsiteRequest{Bucket: "bkt"})
	if err != nil || got.IndexDocument.Suffix != "index.html" || got.ErrorDocument.Key != "error.html" || got.RoutingRules[0].Redirect.ReplaceKeyPrefixWith != "documents/" {
		t.Fatalf("%+v %v", got, err)
	}
	e.putWebsite(t, "bkt", &gen.WebsiteConfiguration{RedirectAllRequestsTo: &gen.RedirectAllRequestsTo{HostName: "example.com", Protocol: "https"}})
	if got, _ := e.s.GetBucketWebsite(e.ctx, &gen.GetBucketWebsiteRequest{Bucket: "bkt"}); got.RedirectAllRequestsTo.HostName != "example.com" || got.IndexDocument != nil {
		t.Fatalf("%+v", got)
	}
	if _, err := e.s.DeleteBucketWebsite(e.ctx, &gen.DeleteBucketWebsiteRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetBucketWebsite(e.ctx, &gen.GetBucketWebsiteRequest{Bucket: "bkt"})
	wantCode(t, err, "NoSuchWebsiteConfiguration", 404)
}

func TestBucketWebsiteErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.PutBucketWebsite(e.ctx, &gen.PutBucketWebsiteRequest{Bucket: "bkt", WebsiteConfiguration: site("index.html", "")})
	wantCode(t, err, "InvalidRequest", 400)
	redirect := func(d gen.Redirect) gen.RoutingRule { return gen.RoutingRule{Redirect: &d} }
	when := func(c gen.Condition, d gen.Redirect) gen.RoutingRule {
		return gen.RoutingRule{Condition: &c, Redirect: &d}
	}
	tooMany := site("index.html", "")
	for range 51 {
		tooMany.RoutingRules = append(tooMany.RoutingRules, redirect(gen.Redirect{HostName: "x"}))
	}
	all := &gen.RedirectAllRequestsTo{HostName: "example.com"}
	for _, tc := range []struct {
		name string
		c    *gen.WebsiteConfiguration
	}{
		{"redirect all and more", &gen.WebsiteConfiguration{RedirectAllRequestsTo: all, IndexDocument: &gen.IndexDocument{Suffix: "i"}}},
		{"redirect all without a host", &gen.WebsiteConfiguration{RedirectAllRequestsTo: &gen.RedirectAllRequestsTo{}}},
		{"redirect all protocol", &gen.WebsiteConfiguration{RedirectAllRequestsTo: &gen.RedirectAllRequestsTo{HostName: "x", Protocol: "ftp"}}},
		{"no index", &gen.WebsiteConfiguration{}},
		{"empty index", site("", "")},
		{"index with a slash", site("a/index.html", "")},
		{"empty error key", &gen.WebsiteConfiguration{IndexDocument: &gen.IndexDocument{Suffix: "i"}, ErrorDocument: &gen.ErrorDocument{}}},
		{"too many rules", tooMany},
		{"empty condition", site("i", "", when(gen.Condition{}, gen.Redirect{HostName: "x"}))},
		{"error code", site("i", "", when(gen.Condition{HttpErrorCodeReturnedEquals: "200"}, gen.Redirect{HostName: "x"}))},
		{"empty redirect", site("i", "", redirect(gen.Redirect{}))},
		{"both replacements", site("i", "", redirect(gen.Redirect{ReplaceKeyWith: "a", ReplaceKeyPrefixWith: "b"}))},
		{"redirect code", site("i", "", redirect(gen.Redirect{HttpRedirectCode: "300"}))},
		{"redirect protocol", site("i", "", redirect(gen.Redirect{Protocol: "gopher"}))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.s.PutBucketWebsite(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketWebsiteRequest{Bucket: "bkt", WebsiteConfiguration: tc.c})
			wantCode(t, err, "InvalidArgument", 400)
		})
	}
	_, err = e.s.PutBucketWebsite(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketWebsiteRequest{Bucket: "missing", WebsiteConfiguration: site("i", "")})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketWebsite(e.ctx, &gen.GetBucketWebsiteRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeleteBucketWebsite(e.ctx, &gen.DeleteBucketWebsiteRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

// publicSite makes a bucket whose policy lets anyone read everything but secret/.
func publicSite(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.allowPublic(t, "bkt")
	e.putPolicy(t, `{"Version": "2012-10-17", "Statement": [
		{"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::bkt/*"},
		{"Effect": "Deny", "Principal": "*", "NotAction": "s3:List*", "Resource": "arn:aws:s3:::bkt/secret/*"}]}`)
	for key, body := range map[string]string{"index.html": "home", "about/index.html": "about", "error.html": "oops", "secret/plan.txt": "plan"} {
		e.put(t, e.ctx, "bkt", key, body, func(in *gen.PutObjectRequest) { in.ContentType = "text/html"; in.CacheControl = "max-age=60" })
	}
	return e
}

func TestWebsiteServing(t *testing.T) {
	e := publicSite(t)
	if w := e.visit("bkt", "GET", "/"); w.Code != 404 || !strings.Contains(w.Body.String(), "NoSuchWebsiteConfiguration") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	e.putWebsite(t, "bkt", site("index.html", "error.html"))
	for _, tc := range []struct {
		method, path string
		status       int
		body         string
	}{
		{"GET", "/", 200, "home"},
		{"GET", "/about/", 200, "about"},
		{"GET", "/missing.html", 404, "oops"},
		{"GET", "/secret/plan.txt", 403, "oops"},
		{"HEAD", "/", 200, ""},
	} {
		w := e.visit("bkt", tc.method, tc.path)
		if w.Code != tc.status || w.Body.String() != tc.body {
			t.Errorf("%s %s: %d %q, want %d %q", tc.method, tc.path, w.Code, w.Body, tc.status, tc.body)
		}
	}
	w := e.visit("bkt", "GET", "/")
	if h := w.Header(); h.Get("Content-Type") != "text/html" || h.Get("Content-Length") != "4" || h.Get("Cache-Control") != "max-age=60" ||
		h.Get("ETag") != `"`+md5Hex("home")+`"` || h.Get("Last-Modified") == "" {
		t.Fatal(h)
	}
	// A folder named without its slash goes to the folder.
	if w := e.visit("bkt", "GET", "/about"); w.Code != 302 || w.Header().Get("Location") != "/about/" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	// An object can redirect visitors elsewhere.
	e.put(t, e.ctx, "bkt", "old.html", "", func(in *gen.PutObjectRequest) { in.WebsiteRedirectLocation = "/index.html" })
	if w := e.visit("bkt", "GET", "/old.html"); w.Code != 301 || w.Header().Get("Location") != "/index.html" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	if w := e.visit("bkt", "DELETE", "/index.html"); w.Code != 405 || !strings.Contains(w.Body.String(), "MethodNotAllowed") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := e.visit("missing", "GET", "/"); w.Code != 404 || !strings.Contains(w.Body.String(), "<li>BucketName: missing</li>") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestWebsiteErrorPages(t *testing.T) {
	e := publicSite(t)
	e.putWebsite(t, "bkt", site("index.html", "gone.html"))
	// Without an error document to show, S3's own page reports the error. Keys are escaped.
	w := e.visit("bkt", "GET", "/<script>alert(1)</script>")
	body := w.Body.String()
	if w.Code != 404 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" || strings.Contains(body, "<script>") ||
		!strings.Contains(body, "<li>Key: &lt;script&gt;alert(1)&lt;/script&gt;</li>") || !strings.Contains(body, "<title>404 Not Found</title>") {
		t.Fatalf("%d %s", w.Code, body)
	}
	if w := e.visit("bkt", "HEAD", "/missing"); w.Code != 404 || w.Body.Len() != 0 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// An archived object can't be served.
	e.put(t, e.ctx, "bkt", "cold.html", "x", func(in *gen.PutObjectRequest) { in.StorageClass = "GLACIER" })
	if w := e.visit("bkt", "GET", "/cold.html"); w.Code != 403 || !strings.Contains(w.Body.String(), "InvalidObjectState") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestWebsiteRedirects(t *testing.T) {
	e := publicSite(t)
	e.putWebsite(t, "bkt", site("index.html", "",
		gen.RoutingRule{Condition: &gen.Condition{KeyPrefixEquals: "docs/"}, Redirect: &gen.Redirect{ReplaceKeyPrefixWith: "documents/"}},
		gen.RoutingRule{Condition: &gen.Condition{KeyPrefixEquals: "maybe/", HttpErrorCodeReturnedEquals: "404"},
			Redirect: &gen.Redirect{HostName: "fallback.example", Protocol: "https", HttpRedirectCode: "302"}},
		gen.RoutingRule{Condition: &gen.Condition{HttpErrorCodeReturnedEquals: "403"}, Redirect: &gen.Redirect{ReplaceKeyWith: "denied.html"}},
	))
	for _, tc := range []struct {
		path, location string
		status         int
	}{
		{"/docs/a.html", "http://bkt.s3-website.nexus.localhost:4750/documents/a.html", 301},
		{"/maybe/x", "https://fallback.example/maybe/x", 302},
		{"/secret/plan.txt", "http://bkt.s3-website.nexus.localhost:4750/denied.html", 301},
	} {
		if w := e.visit("bkt", "GET", tc.path); w.Code != tc.status || w.Header().Get("Location") != tc.location {
			t.Errorf("%s: %d %q, want %d %q", tc.path, w.Code, w.Header().Get("Location"), tc.status, tc.location)
		}
	}
	// An error the rules don't cover is reported as it is.
	if w := e.visit("bkt", "GET", "/missing"); w.Code != 404 {
		t.Fatalf("%d", w.Code)
	}
	// A rule without a condition redirects everything.
	e.putWebsite(t, "bkt", site("index.html", "", gen.RoutingRule{Redirect: &gen.Redirect{ReplaceKeyPrefixWith: "v2/"}}))
	if w := e.visit("bkt", "GET", "/a"); w.Code != 301 || w.Header().Get("Location") != "http://bkt.s3-website.nexus.localhost:4750/v2/a" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	e.putWebsite(t, "bkt", &gen.WebsiteConfiguration{RedirectAllRequestsTo: &gen.RedirectAllRequestsTo{HostName: "example.com"}})
	if w := e.visit("bkt", "GET", "/a/b"); w.Code != 301 || w.Header().Get("Location") != "http://example.com/a/b" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	e.putWebsite(t, "bkt", &gen.WebsiteConfiguration{RedirectAllRequestsTo: &gen.RedirectAllRequestsTo{HostName: "example.com", Protocol: "https"}})
	if w := e.visit("bkt", "GET", "/"); w.Code != 301 || w.Header().Get("Location") != "https://example.com/" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
}

func TestWebsiteAccess(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "index.html", "home")
	e.putWebsite(t, "bkt", site("index.html", ""))
	// Nothing is public by default.
	if w := e.visit("bkt", "GET", "/"); w.Code != 403 || !strings.Contains(w.Body.String(), "AccessDenied") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// A public-read ACL makes an object public, unless public ACLs are ignored.
	e.withACLs(t)
	e.put(t, e.ctx, "bkt", "index.html", "home", func(in *gen.PutObjectRequest) { in.ACL = "public-read" })
	if w := e.visit("bkt", "GET", "/"); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	block := func(c gen.PublicAccessBlockConfiguration) {
		if _, err := e.s.PutPublicAccessBlock(ctx, &gen.PutPublicAccessBlockRequest{Bucket: "bkt", PublicAccessBlockConfiguration: &c}); err != nil {
			t.Fatal(err)
		}
	}
	block(gen.PublicAccessBlockConfiguration{IgnorePublicAcls: ptr(true)})
	if w := e.visit("bkt", "GET", "/"); w.Code != 403 {
		t.Fatalf("%d", w.Code)
	}
	// A public policy works the same way, unless public buckets are restricted.
	e.putPolicy(t, statement(`"Effect": "Allow", "Principal": {"AWS": "*"}, "Action": "s3:Get*", "Resource": "*"`))
	if w := e.visit("bkt", "GET", "/"); w.Code != 200 {
		t.Fatalf("%d", w.Code)
	}
	block(gen.PublicAccessBlockConfiguration{IgnorePublicAcls: ptr(true), RestrictPublicBuckets: ptr(true)})
	if w := e.visit("bkt", "GET", "/"); w.Code != 403 {
		t.Fatalf("%d", w.Code)
	}
	// A grant limited to known callers isn't public, and neither is one for another action.
	e.allowPublic(t, "bkt")
	e.put(t, e.ctx, "bkt", "index.html", "home")
	for _, fields := range []string{
		`"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "*", "Condition": {"StringEquals": {"aws:SourceVpc": "vpc-1"}}`,
		`"Effect": "Allow", "Principal": "*", "NotAction": "s3:GetObject", "Resource": "*"`,
		`"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "NotResource": "arn:aws:s3:::bkt/index.html"`,
	} {
		e.putPolicy(t, statement(fields))
		if w := e.visit("bkt", "GET", "/"); w.Code != 403 {
			t.Errorf("%s: %d", fields, w.Code)
		}
	}
	e.putPolicy(t, statement(`"Effect": "Allow", "Principal": "*", "NotAction": "s3:PutObject", "NotResource": "arn:aws:s3:::bkt/private/*"`))
	if w := e.visit("bkt", "GET", "/"); w.Code != 200 {
		t.Fatalf("%d", w.Code)
	}
}

func TestWebsiteFailures(t *testing.T) {
	e := publicSite(t)
	e.putWebsite(t, "bkt", site("index.html", "error.html"))
	e.setVersioning(t, "bkt", "Enabled")
	// A multipart object is served from its parts.
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "big.html"})
	p := e.uploadPart(t, "big.html", id, 1, "part one")
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big.html", UploadId: id, MultipartUpload: completed(p)}); err != nil {
		t.Fatal(err)
	}
	if w := e.visit("bkt", "GET", "/big.html"); w.Code != 200 || w.Body.String() != "part one" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// Contents that can't be opened, parts that can't be read, a policy that can't be parsed,
	// and settings that can't be read are internal errors. The error document is skipped.
	var blobHash string
	if err := e.s.db.QueryRow(`SELECT blob FROM objects WHERE key = 'about/index.html'`).Scan(&blobHash); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(e.dir, "blobs", blobHash[:2])); err != nil {
		t.Fatal(err)
	}
	if w := e.visit("bkt", "GET", "/about/"); w.Code != 500 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	e.sabotage(t, `UPDATE object_parts SET size = 'x'`)
	if w := e.visit("bkt", "GET", "/big.html"); w.Code != 500 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	e.sabotage(t, `UPDATE objects SET metadata = 'not json' WHERE key = 'index.html'`)
	if w := e.visit("bkt", "GET", "/"); w.Code != 500 || !strings.Contains(w.Body.String(), "InternalError") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	e.sabotage(t, `UPDATE buckets SET policy = 'not json'`)
	if w := e.visit("bkt", "GET", "/error.html"); w.Code != 500 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	e.sabotage(t, `ALTER TABLE buckets DROP COLUMN policy`)
	if w := e.visit("bkt", "GET", "/error.html"); w.Code != 500 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	e.sabotage(t, `UPDATE buckets SET website = 'not json'`)
	if w := e.visit("bkt", "GET", "/"); w.Code != 500 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	e.sabotage(t, `UPDATE buckets SET public_access = 'x'`)
	if w := e.visit("bkt", "GET", "/"); w.Code != 500 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	_, err := e.s.GetBucketWebsite(e.ctx, &gen.GetBucketWebsiteRequest{Bucket: "bkt"})
	wantInternal(t, err)
}

func TestWebsiteDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.sabotage(t, `CREATE TRIGGER no_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.s.PutBucketWebsite(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketWebsiteRequest{Bucket: "bkt", WebsiteConfiguration: site("i", "")})
	wantInternal(t, err)
	_, err = e.s.DeleteBucketWebsite(e.ctx, &gen.DeleteBucketWebsiteRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER no_update; ALTER TABLE buckets DROP COLUMN website`)
	_, err = e.s.GetBucketWebsite(e.ctx, &gen.GetBucketWebsiteRequest{Bucket: "bkt"})
	wantInternal(t, err)
}

func TestWebsiteBucket(t *testing.T) {
	for host, want := range map[string]string{"site.s3-website.nexus.localhost:4750": "site", "Site.S3-Website.Nexus.Localhost": "site",
		".s3-website.nexus.localhost": "", "site.s3.nexus.localhost": "", "localhost:4750": ""} {
		if got, ok := WebsiteBucket(host); got != want || ok != (want != "") {
			t.Errorf("%s: %q %v", host, got, ok)
		}
	}
}
