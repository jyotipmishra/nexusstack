package aws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gensts "github.com/jyotipmishra/nexusstack/providers/aws/services/sts/api"
)

// started returns a provider whose services are running, with a fake clock.
func started(t *testing.T, o Options) (*Provider, *clock.Fake) {
	t.Helper()
	fake := clock.NewFake(signTime)
	o.Clock = fake
	p := New(o)
	m := store.New(t.TempDir(), store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	k := kernel.Kernel{Store: m, Clock: fake, Scheduler: scheduler.New(scheduler.DefaultOptions(fake)), Events: events.NewBus(events.DefaultOptions(fake))}
	for _, s := range p.Services() {
		if err := s.Start(context.Background(), k); err != nil {
			t.Fatal(err)
		}
	}
	return p, fake
}

type issued struct{ key, secret, token string }

// assume issues role credentials in another account, as the root of the default account.
func assume(t *testing.T, p *Provider) issued {
	t.Helper()
	ctx := kernel.WithPrincipal(context.Background(), principal(Credential{AccessKey: "AKIDROOT", Region: "us-east-1"}, DefaultAccount))
	out, err := p.sts.AssumeRole(ctx, &gensts.AssumeRoleRequest{RoleArn: "arn:aws:iam::222222222222:role/Deployer", RoleSessionName: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	c := out.Credentials
	return issued{c.AccessKeyId, c.SecretAccessKey, c.SessionToken}
}

// signedWith signs a request with the official signer, as an SDK using these credentials would.
func signedWith(t *testing.T, key, secret, token string) *http.Request {
	t.Helper()
	r := httptest.NewRequest("POST", "http://localhost:4750/", strings.NewReader("body"))
	r.Header.Set("X-Amz-Target", "AmazonSQS.ListQueues")
	creds := awssdk.Credentials{AccessKeyID: key, SecretAccessKey: secret, SessionToken: token}
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, r, hashHex([]byte("body")), "sqs", "us-east-1", signTime); err != nil {
		t.Fatal(err)
	}
	return r
}

func wantAuthError(t *testing.T, p *Provider, r *http.Request, want string) {
	t.Helper()
	_, err := p.Authenticate(r)
	var e *awserr.Error
	if !errors.As(err, &e) || e.Code() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

func TestIssuedCredentialsActInTheRolesAccount(t *testing.T) {
	p, _ := started(t, Options{})
	c := assume(t, p)
	got, err := p.Authenticate(signedWith(t, c.key, c.secret, c.token))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != c.key || got.Scope.Get("account") != "222222222222" || got.Scope.Get("region") != "us-east-1" {
		t.Fatalf("%+v", got)
	}
}

func TestIssuedCredentialsNeedTheirToken(t *testing.T) {
	p, _ := started(t, Options{})
	c := assume(t, p)
	wantAuthError(t, p, signedWith(t, c.key, c.secret, ""), "InvalidClientTokenId")
	wantAuthError(t, p, signedWith(t, c.key, c.secret, c.token+"x"), "InvalidClientTokenId")
}

func TestIssuedCredentialsExpireExactlyOnTime(t *testing.T) {
	p, fake := started(t, Options{})
	c := assume(t, p)
	fake.Advance(time.Hour - time.Second)
	if _, err := p.Authenticate(signedWith(t, c.key, c.secret, c.token)); err != nil {
		t.Fatalf("still valid: %v", err)
	}
	fake.Advance(time.Second)
	wantAuthError(t, p, signedWith(t, c.key, c.secret, c.token), "ExpiredToken")
}

func TestIssuedCredentialsAreVerifiedWhenSignaturesAreOn(t *testing.T) {
	p, _ := started(t, Options{Credentials: map[string]string{"AKIDROOT": "rootsecret"}})
	c := assume(t, p)
	if _, err := p.Authenticate(signedWith(t, c.key, c.secret, c.token)); err != nil {
		t.Fatalf("a correct signature was rejected: %v", err)
	}
	wantAuthError(t, p, signedWith(t, c.key, "wrong-secret", c.token), "SignatureDoesNotMatch")
}

func TestUnknownSessionKeys(t *testing.T) {
	p, _ := started(t, Options{})
	got, err := p.Authenticate(signedWith(t, "ASIAUNKNOWNKEY123", "s", "t"))
	if err != nil || got.Scope.Get("account") != DefaultAccount {
		t.Fatalf("with signatures off, any credentials are accepted: %+v, %v", got, err)
	}
	strict, _ := started(t, Options{Credentials: map[string]string{"AKIDROOT": "rootsecret"}})
	wantAuthError(t, strict, signedWith(t, "ASIAUNKNOWNKEY123", "s", "t"), "InvalidClientTokenId")
}

func TestSessionLookupFailureIsInternal(t *testing.T) {
	fake := clock.NewFake(signTime)
	p := New(Options{Clock: fake})
	dir := t.TempDir()
	m := store.New(dir, store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	k := kernel.Kernel{Store: m, Clock: fake, Scheduler: scheduler.New(scheduler.DefaultOptions(fake)), Events: events.NewBus(events.DefaultOptions(fake))}
	for _, s := range p.Services() {
		if err := s.Start(context.Background(), k); err != nil {
			t.Fatal(err)
		}
	}
	c := assume(t, p)
	db, err := m.Open("sts")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP TABLE sessions"); err != nil {
		t.Fatal(err)
	}
	_, err = p.Authenticate(signedWith(t, c.key, c.secret, c.token))
	var e *awserr.Error
	if err == nil || errors.As(err, &e) {
		t.Fatalf("a database failure should be an internal error, not %v", err)
	}
}

func TestErrorsUseTheServicesProtocol(t *testing.T) {
	p := New(Options{})
	stsRequest := httptest.NewRequest("POST", "/", nil)
	stsRequest.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=a/20260101/us-east-1/sts/aws4_request, SignedHeaders=host, Signature=x")
	w := httptest.NewRecorder()
	p.WriteError(w, stsRequest, &awserr.Error{Type: "ExpiredToken", Status: 400, Message: "m"})
	if w.Header().Get("Content-Type") != "text/xml" || !strings.Contains(w.Body.String(), "<Code>ExpiredToken</Code>") || !strings.Contains(w.Body.String(), gensts.XMLNamespace) {
		t.Fatalf("%s %s", w.Header().Get("Content-Type"), w.Body)
	}
	sqsRequest := httptest.NewRequest("POST", "/", nil)
	sqsRequest.Header.Set("X-Amz-Target", "AmazonSQS.ListQueues")
	w = httptest.NewRecorder()
	p.WriteError(w, sqsRequest, &awserr.Error{Type: "ExpiredToken", Status: 400, Message: "m"})
	if !strings.Contains(w.Header().Get("Content-Type"), "json") {
		t.Fatalf("content type %s", w.Header().Get("Content-Type"))
	}
}

func TestIAMErrorsAreXMLInIAMsNamespace(t *testing.T) {
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=a/20260101/us-east-1/iam/aws4_request, SignedHeaders=host, Signature=x")
	w := httptest.NewRecorder()
	New(Options{}).WriteError(w, r, &awserr.Error{Type: "NoSuchEntity", Status: 404, Message: "m"})
	if w.Code != 404 || !strings.Contains(w.Body.String(), "https://iam.amazonaws.com/doc/2010-05-08/") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestQueryServicesDoNotClaimUnmarkedRequests(t *testing.T) {
	if _, ok := New(Options{}).Match(httptest.NewRequest("POST", "/", nil)); ok {
		t.Fatal("a request with no signature or target matched a service")
	}
}

func TestDefaultClockIsTheSystemClock(t *testing.T) {
	if _, ok := New(Options{}).opts.Clock.(clock.Real); !ok {
		t.Fatal("the default clock should be the system clock")
	}
}
