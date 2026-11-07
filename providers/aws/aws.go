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
	gensqs "github.com/jyotipmishra/nexusstack/providers/aws/generated/sqs"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/sqs"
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
	service kernel.Service
	signing string
	target  string
}

// Provider routes AWS-shaped requests to their service.
type Provider struct {
	opts     Options
	services []registered
}

// Options configures the provider.
type Options struct {
	// Credentials maps access keys to secret keys. If any are set, every request must carry
	// a valid signature from one of them. If none are set, signatures aren't checked, so
	// dummy credentials work. That's the default, because it's a local development tool.
	Credentials map[string]string
	// Clock is used to reject old requests. It's required if Credentials are set.
	Clock clock.Clock
}

// New returns the AWS provider with every supported service.
func New(o Options) *Provider {
	return &Provider{opts: o, services: []registered{
		{service: sqs.New(), signing: gensqs.SigningName, target: gensqs.TargetPrefix},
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

// Match finds a service from the SigV4 credential scope, which is the most reliable
// signal, then from the X-Amz-Target header.
func (p *Provider) Match(r *http.Request) (kernel.Service, bool) {
	cred, err := ParseAuthorization(r.Header.Get("Authorization"))
	prefix, _, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
	for _, s := range p.services {
		if (err == nil && cred.Service == s.signing) || prefix == s.target {
			return s.service, true
		}
	}
	return nil, false
}

// Authenticate identifies the caller, and verifies the signature if credentials are configured.
func (p *Provider) Authenticate(r *http.Request) (kernel.Principal, error) {
	header := r.Header.Get("Authorization")
	if header == "" {
		return kernel.Principal{}, &awsjson.Error{Type: "MissingAuthenticationToken", Status: http.StatusForbidden, Message: "The request must be signed. Set AWS credentials; dummy values are fine."}
	}
	cred, err := ParseAuthorization(header)
	if err != nil {
		return kernel.Principal{}, incomplete(err.Error())
	}
	if err := p.verify(r, cred); err != nil {
		return kernel.Principal{}, err
	}
	return kernel.Principal{
		ID: cred.AccessKey,
		Scope: kernel.Scope{Provider: "aws", Path: []kernel.ScopeSegment{
			{Key: "account", Value: DefaultAccount},
			{Key: "region", Value: cred.Region},
		}},
	}, nil
}

// verify checks the signature, if credentials are configured. It reads the whole body, because
// the signature covers it, then puts it back for the service.
func (p *Provider) verify(r *http.Request, cred Credential) error {
	if len(p.opts.Credentials) == 0 {
		return nil
	}
	secret, ok := p.opts.Credentials[cred.AccessKey]
	if !ok {
		return &awsjson.Error{Type: "InvalidClientTokenId", Status: http.StatusForbidden, Message: "The access key isn't one this NexusStack instance recognizes"}
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return &awsjson.Error{Type: "RequestEntityTooLarge", Status: http.StatusRequestEntityTooLarge, Message: "The request body couldn't be read"}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return verifySignature(r, cred, secret, body, p.opts.Clock.Now())
}

// WriteError writes err in the AWS JSON shape.
func (p *Provider) WriteError(w http.ResponseWriter, err error) { awsjson.WriteError(w, err) }
