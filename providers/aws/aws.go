// Package aws is the AWS provider pack.
package aws

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsquery"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/restxml"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb"
	gendynamodb "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodbstreams"
	genstreams "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodbstreams/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/iam"
	geniam "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/s3"
	gens3 "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/sqs"
	gensqs "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/sts"
	gensts "github.com/jyotipmishra/nexusstack/providers/aws/services/sts/api"
)

// DefaultAccount is the account every caller belongs to until accounts are modeled.
const DefaultAccount = "000000000000"

// Credential is the parsed content of a SigV4 Authorization header.
type Credential struct {
	AccessKey     string
	Date          string
	Region        string
	Service       string
	SignedHeaders string
	Signature     string
}

// ParseAuthorization reads a SigV4 Authorization header without verifying it.
func ParseAuthorization(header string) (Credential, error) {
	var c Credential
	rest, ok := strings.CutPrefix(header, sigv4Scheme+" ")
	if !ok {
		return c, errors.New("not a SigV4 Authorization header")
	}
	var scope string
	for _, field := range strings.Split(rest, ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(field), "=")
		switch name {
		case "Credential":
			scope = value
		case "SignedHeaders":
			c.SignedHeaders = value
		case "Signature":
			c.Signature = value
		}
	}
	if scope == "" {
		return c, errors.New("the Authorization header has no Credential")
	}
	parts := strings.Split(scope, "/")
	if len(parts) != 5 || parts[4] != "aws4_request" || slices.Contains(parts, "") {
		return c, errors.New("malformed SigV4 credential scope")
	}
	c.AccessKey, c.Date, c.Region, c.Service = parts[0], parts[1], parts[2], parts[3]
	return c, nil
}

type registered struct {
	service    kernel.Service
	signing    string
	target     string // The X-Amz-Target prefix, for JSON services only.
	writeError func(http.ResponseWriter, error)
}

// Provider routes AWS-shaped requests to their service.
type Provider struct {
	opts     Options
	sts      *sts.Service
	services []registered
}

// Options configures the provider.
type Options struct {
	// Credentials maps access keys to secret keys. If any are set, every request must carry
	// a valid signature from one of them. If none are set, signatures aren't checked, so
	// dummy credentials work. That's the default, because it's a local development tool.
	Credentials map[string]string
	// Clock is used to reject old requests and expired credentials. It defaults to the system clock.
	Clock clock.Clock
}

// New returns the AWS provider with every supported service.
func New(o Options) *Provider {
	if o.Clock == nil {
		o.Clock = clock.Real{}
	}
	tokens := sts.New()
	tables := dynamodb.New()
	// S3 sends its notifications to SQS queues, through the event bus.
	queues, buckets := sqs.New(), s3.New()
	queues.AcceptMessages(s3.NotificationEvent)
	buckets.SetQueues(queues)
	return &Provider{opts: o, sts: tokens, services: []registered{
		{service: queues, signing: gensqs.SigningName, target: gensqs.TargetPrefix, writeError: awsjson.WriteError},
		{service: tables, signing: gendynamodb.SigningName, target: gendynamodb.TargetPrefix, writeError: awsjson.WriteError},
		// Streams reads DynamoDB's data, so it starts after DynamoDB.
		{service: dynamodbstreams.New(tables), signing: genstreams.SigningName, target: genstreams.TargetPrefix, writeError: awsjson.WriteError},
		{service: tokens, signing: gensts.SigningName, writeError: func(w http.ResponseWriter, err error) {
			awsquery.WriteError(w, err, gensts.XMLNamespace)
		}},
		{service: iam.New(), signing: geniam.SigningName, writeError: func(w http.ResponseWriter, err error) {
			awsquery.WriteError(w, err, geniam.XMLNamespace)
		}},
		{service: buckets, signing: gens3.SigningName, writeError: restxml.WriteError},
	}}
}

// Name returns "aws".
func (p *Provider) Name() string { return "aws" }

// Services returns every service in the pack.
func (p *Provider) Services() []kernel.Service {
	out := make([]kernel.Service, 0, len(p.services))
	for _, r := range p.services {
		out = append(out, r.service)
	}
	return out
}

// Match finds a service from the X-Amz-Target header, then from the SigV4 credential scope.
// The target prefix comes first because it names one API exactly, while several APIs can
// share a signing name, as DynamoDB and DynamoDB Streams share "dynamodb".
func (p *Provider) Match(r *http.Request) (kernel.Service, bool) {
	entry, ok := p.match(r)
	return entry.service, ok
}

func (p *Provider) match(r *http.Request) (registered, bool) {
	prefix, _, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
	for _, s := range p.services {
		if s.target != "" && prefix == s.target {
			return s, true
		}
	}
	cred, err := ParseAuthorization(r.Header.Get("Authorization"))
	if isAnonymous(r) {
		cred, err = Credential{Service: gens3.SigningName}, nil
	}
	for _, s := range p.services {
		if err == nil && cred.Service == s.signing {
			return s, true
		}
	}
	return registered{}, false
}

// isAnonymous reports whether a request is one S3 answers without credentials: a browser's
// CORS preflight, which never carries any, or a visit to a bucket's website endpoint. S3
// answers a preflight from the bucket's CORS rules and serves a website only the objects
// anyone may read, and does nothing else for either.
func isAnonymous(r *http.Request) bool {
	if _, website := s3.WebsiteBucket(r.Host); website {
		return true
	}
	return r.Method == http.MethodOptions && r.Header.Get("Authorization") == "" && r.Header.Get("X-Amz-Target") == ""
}

// anonymous is the caller of an anonymous request: no account, so it owns nothing.
var anonymous = kernel.Principal{ID: "anonymous", Scope: kernel.Scope{Provider: "aws"}}

// Authenticate identifies the caller, and verifies the signature if credentials are configured.
func (p *Provider) Authenticate(r *http.Request) (kernel.Principal, error) {
	if isAnonymous(r) {
		return anonymous, nil
	}
	header := r.Header.Get("Authorization")
	if header == "" {
		return kernel.Principal{}, &awsjson.Error{Type: "MissingAuthenticationToken", Status: http.StatusForbidden, Message: "The request must be signed. Set AWS credentials; dummy values are fine."}
	}
	cred, err := ParseAuthorization(header)
	if err != nil {
		return kernel.Principal{}, incomplete(err.Error())
	}
	account := DefaultAccount
	if strings.HasPrefix(cred.AccessKey, sts.SessionKeyPrefix) {
		sess, found, err := p.sts.Lookup(r.Context(), cred.AccessKey)
		if err != nil {
			return kernel.Principal{}, err
		}
		if found {
			if err := p.checkSession(r, cred, sess); err != nil {
				return kernel.Principal{}, err
			}
			return principal(cred, sess.Account), nil
		}
	}
	if err := p.verify(r, cred); err != nil {
		return kernel.Principal{}, err
	}
	return principal(cred, account), nil
}

func principal(cred Credential, account string) kernel.Principal {
	return kernel.Principal{
		ID: cred.AccessKey,
		Scope: kernel.Scope{Provider: "aws", Path: []kernel.ScopeSegment{
			{Key: "account", Value: account},
			{Key: "region", Value: cred.Region},
		}},
	}
}

// checkSession applies the rules for temporary credentials this instance issued: the session
// token must match and the credentials must not have expired. These apply whether or not
// signatures are checked, because tests rely on them behaving as on AWS.
func (p *Provider) checkSession(r *http.Request, cred Credential, sess sts.Session) error {
	if r.Header.Get("X-Amz-Security-Token") != sess.Token {
		return &awsjson.Error{Type: "InvalidClientTokenId", Status: http.StatusForbidden, Message: "The security token included in the request is invalid"}
	}
	if !p.opts.Clock.Now().Before(sess.Expires) {
		return &awsjson.Error{Type: "ExpiredToken", Status: http.StatusBadRequest, Message: "The security token included in the request is expired"}
	}
	if len(p.opts.Credentials) == 0 {
		return nil
	}
	return p.checkSignature(r, cred, sess.Secret)
}

// verify checks the signature of long-term credentials, if credentials are configured.
func (p *Provider) verify(r *http.Request, cred Credential) error {
	if len(p.opts.Credentials) == 0 {
		return nil
	}
	secret, ok := p.opts.Credentials[cred.AccessKey]
	if !ok {
		return &awsjson.Error{Type: "InvalidClientTokenId", Status: http.StatusForbidden, Message: "The access key isn't one this NexusStack instance recognizes"}
	}
	return p.checkSignature(r, cred, secret)
}

// checkSignature reads the whole body, because the signature covers it, then puts it back
// for the service. S3 bodies can be gigabytes, so they're checked as the service reads
// them instead: the signature covers the hash the client declared, and the body must
// match that hash by its end.
func (p *Provider) checkSignature(r *http.Request, cred Credential, secret string) error {
	if cred.Service == "s3" {
		payload, err := s3Payload(r)
		if err != nil {
			return err
		}
		return verifySignature(r, cred, secret, payload, p.opts.Clock.Now())
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return &awsjson.Error{Type: "RequestEntityTooLarge", Status: http.StatusRequestEntityTooLarge, Message: "The request body couldn't be read"}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	payload, err := checkPayload(r, body)
	if err != nil {
		return err
	}
	return verifySignature(r, cred, secret, payload, p.opts.Clock.Now())
}

// WriteError writes err in the protocol of the service the request is for.
func (p *Provider) WriteError(w http.ResponseWriter, r *http.Request, err error) {
	if entry, ok := p.match(r); ok {
		entry.writeError(w, err)
		return
	}
	awsjson.WriteError(w, err)
}
