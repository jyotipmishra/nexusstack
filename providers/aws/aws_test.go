package aws

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
)

const goodHeader = "AWS4-HMAC-SHA256 Credential=AKID/20260101/eu-west-1/sqs/aws4_request, SignedHeaders=host, Signature=abc"

func TestParseAuthorization(t *testing.T) {
	got, err := ParseAuthorization(goodHeader)
	want := Credential{AccessKey: "AKID", Date: "20260101", Region: "eu-west-1", Service: "sqs", SignedHeaders: "host", Signature: "abc"}
	if err != nil || got != want {
		t.Fatalf("%+v, %v", got, err)
	}
	for _, bad := range []string{
		"",
		"Basic abc",
		"AWS4-HMAC-SHA256 SignedHeaders=host",
		"AWS4-HMAC-SHA256 Credential=a/b/c/d",
		"AWS4-HMAC-SHA256 Credential=a/b/c/d/wrong",
		"AWS4-HMAC-SHA256 Credential=a//c/d/aws4_request",
	} {
		if _, err := ParseAuthorization(bad); err == nil {
			t.Errorf("%q parsed without error", bad)
		}
	}
}

func FuzzParseAuthorization(f *testing.F) {
	f.Add(goodHeader)
	f.Add("AWS4-HMAC-SHA256 Credential=////")
	f.Fuzz(func(t *testing.T, header string) {
		c, err := ParseAuthorization(header)
		if err == nil && (c.AccessKey == "" || c.Date == "" || c.Region == "" || c.Service == "") {
			t.Fatalf("accepted empty fields from %q: %+v", header, c)
		}
	})
}

func TestMatch(t *testing.T) {
	p := New(Options{})
	for _, tc := range []struct {
		name, auth, target string
		want               bool
	}{
		{"credential scope", goodHeader, "", true},
		{"target header", "", "AmazonSQS.SendMessage", true},
		{"DynamoDB by scope", "AWS4-HMAC-SHA256 Credential=a/b/c/dynamodb/aws4_request", "", true},
		{"DynamoDB by target", "", "DynamoDB_20120810.GetItem", true},
		// Streams shares DynamoDB's signing name, so its target prefix must win.
		{"Streams by target", "AWS4-HMAC-SHA256 Credential=a/b/c/dynamodb/aws4_request", "DynamoDBStreams_20120810.GetRecords", true},
		{"S3 by scope", "AWS4-HMAC-SHA256 Credential=a/b/c/s3/aws4_request", "", true},
		{"other service", "AWS4-HMAC-SHA256 Credential=a/b/c/lambda/aws4_request", "", false},
		{"not aws", "Bearer x", "", false},
		{"nothing", "", "", false},
		// A browser's CORS preflight has no credentials, and goes to S3.
		{"preflight", "", "", true},
		{"signed preflight", "AWS4-HMAC-SHA256 Credential=a/b/c/lambda/aws4_request", "", false},
		{"preflight with a target", "", "Lambda.Invoke", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := "POST"
			if strings.Contains(tc.name, "preflight") {
				method = "OPTIONS"
			}
			r := httptest.NewRequest(method, "/", nil)
			r.Header.Set("Authorization", tc.auth)
			r.Header.Set("X-Amz-Target", tc.target)
			svc, ok := p.Match(r)
			if want := map[string]string{"Streams by target": "dynamodbstreams", "preflight": "s3"}[tc.name]; want != "" && svc.Descriptor().Name != want {
				t.Fatalf("matched %s, want %s", svc.Descriptor().Name, want)
			}
			if ok != tc.want {
				t.Fatalf("Match = %v, want %v", ok, tc.want)
			}
		})
	}
}

func TestAuthenticate(t *testing.T) {
	p := New(Options{})
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", goodHeader)
	got, err := p.Authenticate(r)
	if err != nil || got.ID != "AKID" || got.Scope.Get("region") != "eu-west-1" || got.Scope.Get("account") != DefaultAccount {
		t.Fatalf("%+v, %v", got, err)
	}
	// A preflight is anonymous: it has no account, so it can't act on anyone's resources.
	got, err = p.Authenticate(httptest.NewRequest("OPTIONS", "/b/k", nil))
	if err != nil || got.ID != "anonymous" || got.Scope.Get("account") != "" {
		t.Fatalf("%+v, %v", got, err)
	}
	// So is a visit to a bucket's website endpoint, which goes to S3 whatever it carries.
	r = httptest.NewRequest("GET", "/", nil)
	r.Host = "site.s3-website.nexus.localhost:4750"
	r.Header.Set("X-Amz-Target", "DynamoDB_20120810.GetItem")
	if got, err := p.Authenticate(r); err != nil || got.ID != "anonymous" {
		t.Fatalf("%+v, %v", got, err)
	}
	r.Header.Del("X-Amz-Target")
	if svc, ok := p.Match(r); !ok || svc.Descriptor().Name != "s3" {
		t.Fatal("a website visit didn't go to S3")
	}
	// Only a request without credentials or a target counts as one.
	r = httptest.NewRequest("OPTIONS", "/", nil)
	r.Header.Set("X-Amz-Target", "DynamoDB_20120810.GetItem")
	if _, err := p.Authenticate(r); err == nil {
		t.Fatal("an unsigned OPTIONS request with a target was accepted")
	}
	for _, tc := range []struct{ header, want string }{
		{"", "MissingAuthenticationToken"},
		{"Basic abc", "IncompleteSignature"},
	} {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("Authorization", tc.header)
		_, err := p.Authenticate(r)
		var e *awsjson.Error
		if !errors.As(err, &e) || e.Type != tc.want {
			t.Errorf("header %q: err = %v", tc.header, err)
		}
	}
}

func TestProviderBasics(t *testing.T) {
	p := New(Options{})
	if p.Name() != "aws" || len(p.Services()) != 6 {
		t.Fatalf("%s %d", p.Name(), len(p.Services()))
	}
	w := httptest.NewRecorder()
	p.WriteError(w, httptest.NewRequest("POST", "/", nil), errors.New("hidden"))
	if w.Code != 500 || !strings.Contains(w.Header().Get("Content-Type"), "json") {
		t.Fatalf("status = %d, %s", w.Code, w.Header().Get("Content-Type"))
	}
	// S3 errors are XML.
	r := httptest.NewRequest("GET", "/b", nil)
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=a/b/c/s3/aws4_request")
	w = httptest.NewRecorder()
	p.WriteError(w, r, errors.New("hidden"))
	if w.Code != 500 || !strings.Contains(w.Body.String(), "<Code>InternalError</Code>") {
		t.Fatalf("S3: %d %s", w.Code, w.Body)
	}
}
