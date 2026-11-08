package aws

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"pgregory.net/rapid"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
)

const (
	testKey    = "AKIDEXAMPLE"
	testSecret = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"
)

var signTime = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func enforcing() *Provider {
	return New(Options{Credentials: map[string]string{testKey: testSecret}, Clock: clock.NewFake(signTime)})
}

// signed uses the official AWS signer, so verification is tested against real signatures and
// not against this package's own idea of what a signature is.
func signed(t testing.TB, method, target, body string, setup func(*http.Request), opts ...func(*v4.SignerOptions)) *http.Request {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("X-Amz-Target", "AmazonSQS.ListQueues")
	if setup != nil {
		setup(r)
	}
	creds := awssdk.Credentials{AccessKeyID: testKey, SecretAccessKey: testSecret}
	err := v4.NewSigner().SignHTTP(context.Background(), creds, r, hashHex([]byte(body)), "sqs", "us-east-1", signTime, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func wantError(t *testing.T, r *http.Request, want string) {
	t.Helper()
	_, err := enforcing().Authenticate(r)
	var e *awsjson.Error
	if !errors.As(err, &e) || !strings.HasSuffix(e.Type, want) {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

func TestAcceptsRealSignatures(t *testing.T) {
	for name, r := range map[string]*http.Request{
		"plain":        signed(t, "POST", "http://localhost:4750/", `{"a":1}`, nil),
		"empty body":   signed(t, "GET", "http://localhost:4750/", "", nil),
		"query":        signed(t, "GET", "http://localhost:4750/?b=2&a=1&a=0&space=x%20y&empty=", "", nil),
		"special path": signed(t, "GET", "http://localhost:4750/a%20b/c+d/e%2Ff", "", nil),
		"spaces in a header": signed(t, "POST", "http://localhost:4750/", "x", func(r *http.Request) {
			r.Header.Set("X-Amz-Meta-Note", "  many   spaces  here ")
		}),
		"repeated header": signed(t, "POST", "http://localhost:4750/", "x", func(r *http.Request) {
			r.Header.Add("X-Amz-Meta-Multi", "one")
			r.Header.Add("X-Amz-Meta-Multi", "two")
		}),
		"session token": signed(t, "POST", "http://localhost:4750/", "x", func(r *http.Request) {
			r.Header.Set("X-Amz-Security-Token", "token")
		}),
		"declared body hash": signed(t, "POST", "http://localhost:4750/", "x", func(r *http.Request) {
			r.Header.Set("X-Amz-Content-Sha256", hashHex([]byte("x")))
		}),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := enforcing().Authenticate(r)
			if err != nil {
				t.Fatal(err)
			}
			if got.ID != testKey || got.Scope.Get("region") != "us-east-1" {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestAcceptsSingleEncodedPathForS3(t *testing.T) {
	r := httptest.NewRequest("GET", "http://localhost:4750/my%20bucket/key", nil)
	r.Header.Set("X-Amz-Content-Sha256", hashHex(nil))
	creds := awssdk.Credentials{AccessKeyID: testKey, SecretAccessKey: testSecret}
	err := v4.NewSigner().SignHTTP(context.Background(), creds, r, hashHex(nil), "s3", "us-east-1", signTime, func(o *v4.SignerOptions) {
		o.DisableURIPathEscaping = true
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enforcing().Authenticate(r); err != nil {
		t.Fatal(err)
	}
}

// signedS3 signs an S3 request that declares payload as its body's hash.
func signedS3(t *testing.T, body, payload string) *http.Request {
	t.Helper()
	r := httptest.NewRequest("PUT", "http://localhost:4750/bucket/key", strings.NewReader(body))
	if payload != "" {
		r.Header.Set("X-Amz-Content-Sha256", payload)
	}
	creds := awssdk.Credentials{AccessKeyID: testKey, SecretAccessKey: testSecret}
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, r, payload, "s3", "us-east-1", signTime, func(o *v4.SignerOptions) {
		o.DisableURIPathEscaping = true
	}); err != nil {
		t.Fatal(err)
	}
	return r
}

// TestS3BodiesAreCheckedAsTheyAreRead covers S3, whose bodies are too large to read up front.
func TestS3BodiesAreCheckedAsTheyAreRead(t *testing.T) {
	for _, payload := range []string{hashHex([]byte("contents")), unsignedBody, unsignedStreaming} {
		r := signedS3(t, "contents", payload)
		if _, err := enforcing().Authenticate(r); err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
		if got, err := io.ReadAll(r.Body); err != nil || string(got) != "contents" {
			t.Fatalf("%s: %q %v", payload, got, err)
		}
		if err := r.Body.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// The signature covers the declared hash, so a different body fails only once it's read.
	r := signedS3(t, "tampered", hashHex([]byte("contents")))
	if _, err := enforcing().Authenticate(r); err != nil {
		t.Fatal(err)
	}
	var e *awsjson.Error
	if _, err := io.ReadAll(r.Body); !errors.As(err, &e) || e.Type != "XAmzContentSHA256Mismatch" {
		t.Fatalf("err = %v", err)
	}

	for payload, want := range map[string]string{
		"":                                   "InvalidRequest",
		"STREAMING-AWS4-HMAC-SHA256-PAYLOAD": "NotImplemented",
		"not-a-hash":                         "InvalidArgument",
		strings.ToUpper(hashHex(nil)):        "InvalidArgument",
	} {
		r := signedS3(t, "", payload)
		_, err := enforcing().Authenticate(r)
		if !errors.As(err, &e) || !strings.HasSuffix(e.Type, want) {
			t.Errorf("%q: err = %v, want %s", payload, err, want)
		}
	}
}

func TestAcceptsUnsignedPayload(t *testing.T) {
	r := httptest.NewRequest("PUT", "http://localhost:4750/", strings.NewReader("anything"))
	r.Header.Set("X-Amz-Content-Sha256", unsignedBody)
	creds := awssdk.Credentials{AccessKeyID: testKey, SecretAccessKey: testSecret}
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, r, unsignedBody, "sqs", "us-east-1", signTime); err != nil {
		t.Fatal(err)
	}
	if _, err := enforcing().Authenticate(r); err != nil {
		t.Fatal(err)
	}
}

// TestRejectsTampering changes each part of a correctly signed request.
func TestRejectsTampering(t *testing.T) {
	for name, tamper := range map[string]func(*http.Request){
		"method":        func(r *http.Request) { r.Method = "DELETE" },
		"path":          func(r *http.Request) { r.URL.Path, r.URL.RawPath = "/other", "" },
		"query":         func(r *http.Request) { r.URL.RawQuery = "a=2" },
		"host":          func(r *http.Request) { r.Host = "other.example" },
		"target header": func(r *http.Request) { r.Header.Set("X-Amz-Target", "AmazonSQS.DeleteQueue") },
		"body":          func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("changed")) },
		"signature": func(r *http.Request) {
			h := r.Header.Get("Authorization")
			r.Header.Set("Authorization", h[:len(h)-1]+"0")
		},
		"region": func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "us-east-1", "eu-west-1", 1))
		},
		"service": func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "/sqs/", "/sns/", 1))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := signed(t, "POST", "http://localhost:4750/?a=1", "body", nil)
			tamper(r)
			if r.Header.Get("Authorization") == "" {
				t.Fatal("test setup lost the signature")
			}
			wantError(t, r, "SignatureDoesNotMatch")
		})
	}
}

func TestRejectsWrongSecret(t *testing.T) {
	r := httptest.NewRequest("POST", "http://localhost:4750/", nil)
	creds := awssdk.Credentials{AccessKeyID: testKey, SecretAccessKey: "wrong"}
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, r, hashHex(nil), "sqs", "us-east-1", signTime); err != nil {
		t.Fatal(err)
	}
	wantError(t, r, "SignatureDoesNotMatch")
}

func TestRejectsUnknownAccessKey(t *testing.T) {
	r := httptest.NewRequest("POST", "http://localhost:4750/", nil)
	creds := awssdk.Credentials{AccessKeyID: "UNKNOWN", SecretAccessKey: testSecret}
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, r, hashHex(nil), "sqs", "us-east-1", signTime); err != nil {
		t.Fatal(err)
	}
	wantError(t, r, "InvalidClientTokenId")
}

func TestRejectsAnUnsignedAmzHeader(t *testing.T) {
	r := signed(t, "POST", "http://localhost:4750/", "x", nil)
	r.Header.Set("X-Amz-Added-Later", "value")
	wantError(t, r, "IncompleteSignature")
}

func TestRejectsABodyThatDoesNotMatchItsDeclaredHash(t *testing.T) {
	r := httptest.NewRequest("POST", "http://localhost:4750/", strings.NewReader("real body"))
	r.Header.Set("X-Amz-Content-Sha256", hashHex([]byte("other body")))
	creds := awssdk.Credentials{AccessKeyID: testKey, SecretAccessKey: testSecret}
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, r, hashHex([]byte("other body")), "sqs", "us-east-1", signTime); err != nil {
		t.Fatal(err)
	}
	wantError(t, r, "XAmzContentSHA256Mismatch")
}

func TestRejectsStreamingSignatures(t *testing.T) {
	r := httptest.NewRequest("PUT", "http://localhost:4750/", nil)
	const streaming = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	r.Header.Set("X-Amz-Content-Sha256", streaming)
	creds := awssdk.Credentials{AccessKeyID: testKey, SecretAccessKey: testSecret}
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, r, streaming, "sqs", "us-east-1", signTime); err != nil {
		t.Fatal(err)
	}
	wantError(t, r, "NotImplemented")
}

func TestClockSkewLimitIsExactlyFifteenMinutes(t *testing.T) {
	for _, tc := range []struct {
		offset time.Duration
		ok     bool
	}{
		{0, true},
		{15 * time.Minute, true},
		{-15 * time.Minute, true},
		{15*time.Minute + time.Second, false},
		{-15*time.Minute - time.Second, false},
	} {
		fake := clock.NewFake(signTime.Add(tc.offset))
		p := New(Options{Credentials: map[string]string{testKey: testSecret}, Clock: fake})
		_, err := p.Authenticate(signed(t, "POST", "http://localhost:4750/", "x", nil))
		var e *awsjson.Error
		switch {
		case tc.ok && err != nil:
			t.Errorf("offset %v: %v", tc.offset, err)
		case !tc.ok && (!errors.As(err, &e) || e.Type != "RequestExpired"):
			t.Errorf("offset %v: err = %v", tc.offset, err)
		}
	}
}

func TestRejectsMalformedSignatureParts(t *testing.T) {
	const prefix = "AWS4-HMAC-SHA256 Credential=" + testKey + "/20260101/us-east-1/sqs/aws4_request"
	for name, tc := range map[string]struct {
		header string
		date   string
		query  string
	}{
		"no signed headers":       {prefix + ", Signature=abc", "20260101T120000Z", ""},
		"no signature":            {prefix + ", SignedHeaders=host;x-amz-date", "20260101T120000Z", ""},
		"host not signed":         {prefix + ", SignedHeaders=x-amz-date, Signature=abc", "20260101T120000Z", ""},
		"date not signed":         {prefix + ", SignedHeaders=host, Signature=abc", "20260101T120000Z", ""},
		"bad date":                {prefix + ", SignedHeaders=host;x-amz-date, Signature=abc", "yesterday", ""},
		"no date":                 {prefix + ", SignedHeaders=host;x-amz-date, Signature=abc", "", ""},
		"credential date differs": {prefix + ", SignedHeaders=host;x-amz-date, Signature=abc", "20260102T120000Z", ""},
		"bad query":               {prefix + ", SignedHeaders=host;x-amz-date, Signature=abc", "20260101T120000Z", "a=%zz"},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "http://localhost:4750/", nil)
			r.URL.RawQuery = tc.query
			r.Header.Set("Authorization", tc.header)
			if tc.date != "" {
				r.Header.Set("X-Amz-Date", tc.date)
			}
			wantError(t, r, "IncompleteSignature")
		})
	}
}

func TestBodyStaysReadableAfterVerification(t *testing.T) {
	r := signed(t, "POST", "http://localhost:4750/", "the body", nil)
	if _, err := enforcing().Authenticate(r); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r.Body)
	if err != nil || string(got) != "the body" {
		t.Fatalf("%q, %v", got, err)
	}
}

func TestUnreadableBodyIsReported(t *testing.T) {
	r := signed(t, "POST", "http://localhost:4750/", "x", nil)
	r.Body = io.NopCloser(iotest.ErrReader(errors.New("too big")))
	wantError(t, r, "RequestEntityTooLarge")
}

func TestVerificationIsOffWithoutCredentials(t *testing.T) {
	r := httptest.NewRequest("POST", "http://localhost:4750/", strings.NewReader("x"))
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20260101/us-east-1/sqs/aws4_request, SignedHeaders=host, Signature=wrong")
	if _, err := New(Options{}).Authenticate(r); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r.Body)
	if err != nil || string(got) != "x" {
		t.Fatalf("the body should be untouched: %q, %v", got, err)
	}
}

func TestURIEncode(t *testing.T) {
	for _, tc := range []struct {
		in        string
		keepSlash bool
		want      string
	}{
		{"aZ09-._~", false, "aZ09-._~"},
		{"a b", false, "a%20b"},
		{"a/b", false, "a%2Fb"},
		{"a/b", true, "a/b"},
		{"é", false, "%C3%A9"},
		{"a+b=c&d", false, "a%2Bb%3Dc%26d"},
	} {
		if got := uriEncode(tc.in, tc.keepSlash); got != tc.want {
			t.Errorf("uriEncode(%q, %v) = %q, want %q", tc.in, tc.keepSlash, got, tc.want)
		}
	}
}

// TestQuerySortsByKeyThenValue guards against a bug the property test found: sorting the joined
// text puts "a-=" before "a=", which rejects valid signatures.
func TestQuerySortsByKeyThenValue(t *testing.T) {
	for raw, want := range map[string]string{
		"a-=&a=":  "a=&a-=",
		"b=1&a=2": "a=2&b=1",
		"a=2&a=1": "a=1&a=2",
		"a=x%20y": "a=x%20y",
		"a+b=c":   "a%20b=c",
		"":        "",
	} {
		if got, err := canonicalQuery(raw); err != nil || got != want {
			t.Errorf("canonicalQuery(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	if _, err := enforcing().Authenticate(signed(t, "GET", "http://localhost:4750/?a=&a-=", "", nil)); err != nil {
		t.Errorf("a real signature was rejected: %v", err)
	}
}

func TestCanonicalPathOfAnEmptyPath(t *testing.T) {
	r := httptest.NewRequest("GET", "http://localhost/", nil)
	r.URL.Path = ""
	if got := canonicalPath(r, "sqs"); got != "/" {
		t.Fatalf("path = %q", got)
	}
}

// TestPropertyAcceptsWhatTheRealSignerSigns generates random requests, signs them with the
// official signer, and checks that they verify, and that changing the body breaks them.
func TestPropertyAcceptsWhatTheRealSignerSigns(t *testing.T) {
	name := rapid.StringMatching(`[a-z][a-z0-9-]{0,10}`)
	text := rapid.StringMatching(`[A-Za-z0-9 ._~+=/-]{0,12}`)
	rapid.Check(t, func(rt *rapid.T) {
		body := rapid.SliceOf(rapid.Byte()).Draw(rt, "body")
		segments := rapid.SliceOfN(rapid.StringMatching(`[A-Za-z0-9 ._~-]{1,8}`), 0, 3).Draw(rt, "path")
		u := "http://localhost:4750/"
		for _, s := range segments {
			u += strings.ReplaceAll(s, " ", "%20") + "/"
		}
		query := ""
		for i := range rapid.IntRange(0, 3).Draw(rt, "query") {
			if i > 0 {
				query += "&"
			}
			query += name.Draw(rt, "key") + "=" + uriEncode(text.Draw(rt, "value"), false)
		}
		if query != "" {
			u += "?" + query
		}
		r := httptest.NewRequest(rapid.SampledFrom([]string{"GET", "POST", "PUT", "DELETE"}).Draw(rt, "method"), u, bytes.NewReader(body))
		r.Header.Set("X-Amz-Meta-"+name.Draw(rt, "header"), text.Draw(rt, "headerValue"))
		creds := awssdk.Credentials{AccessKeyID: testKey, SecretAccessKey: testSecret}
		if err := v4.NewSigner().SignHTTP(context.Background(), creds, r, hashHex(body), "sqs", "us-east-1", signTime); err != nil {
			rt.Fatal(err)
		}
		if _, err := enforcing().Authenticate(r); err != nil {
			rt.Fatalf("rejected a real signature for %s: %v\n%s", u, err, r.Header.Get("Authorization"))
		}
		r.Body = io.NopCloser(bytes.NewReader(append(append([]byte{}, body...), 'x')))
		if _, err := enforcing().Authenticate(r); err == nil {
			rt.Fatal("accepted a changed body")
		}
	})
}

func FuzzAuthenticate(f *testing.F) {
	f.Add("AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20260101/us-east-1/sqs/aws4_request, SignedHeaders=host;x-amz-date, Signature=abc", "20260101T120000Z", "a=1", "body")
	f.Add("AWS4-HMAC-SHA256 Credential=////", "", "%zz", "")
	f.Fuzz(func(t *testing.T, header, date, query, body string) {
		r := httptest.NewRequest("POST", "http://localhost:4750/", strings.NewReader(body))
		r.URL.RawQuery = query
		r.Header["Authorization"] = []string{header}
		r.Header["X-Amz-Date"] = []string{date}
		// A forged request must never pass, and no input may panic.
		if _, err := enforcing().Authenticate(r); err == nil {
			t.Fatalf("accepted a forged request: %q", header)
		}
	})
}
