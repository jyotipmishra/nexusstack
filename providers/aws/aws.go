// Package aws is the AWS provider pack.
package aws

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel"
	gensqs "github.com/jyotipmishra/nexusstack/providers/aws/generated/sqs"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/sqs"
)

// DefaultAccount is the account every caller belongs to until accounts are modeled.
const DefaultAccount = "000000000000"

// Credential is the parsed credential scope of a SigV4 Authorization header.
type Credential struct {
	AccessKey string
	Date      string
	Region    string
	Service   string
}

// ParseAuthorization reads the credential scope of a SigV4 Authorization header.
//
// It doesn't verify the signature yet, because callers use dummy credentials by default.
// This isn't a security boundary: emulated IAM and the ingress checks provide those.
func ParseAuthorization(header string) (Credential, error) {
	var c Credential
	rest, ok := strings.CutPrefix(header, "AWS4-HMAC-SHA256 ")
	if !ok {
		return c, errors.New("not a SigV4 Authorization header")
	}
	for _, field := range strings.Split(rest, ",") {
		value, ok := strings.CutPrefix(strings.TrimSpace(field), "Credential=")
		if !ok {
			continue
		}
		parts := strings.Split(value, "/")
		if len(parts) != 5 || parts[4] != "aws4_request" || slices.Contains(parts, "") {
			return c, errors.New("malformed SigV4 credential scope")
		}
		return Credential{AccessKey: parts[0], Date: parts[1], Region: parts[2], Service: parts[3]}, nil
	}
	return c, errors.New("the Authorization header has no Credential")
}

type registered struct {
	service kernel.Service
	signing string
	target  string
}

// Provider routes AWS-shaped requests to their service.
type Provider struct {
	services []registered
}

// New returns the AWS provider with every supported service.
func New() *Provider {
	return &Provider{services: []registered{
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

// Authenticate identifies the caller from the credential scope.
func (p *Provider) Authenticate(r *http.Request) (kernel.Principal, error) {
	header := r.Header.Get("Authorization")
	if header == "" {
		return kernel.Principal{}, &awsjson.Error{Type: "MissingAuthenticationToken", Status: http.StatusForbidden, Message: "The request must be signed. Set AWS credentials; dummy values are fine."}
	}
	cred, err := ParseAuthorization(header)
	if err != nil {
		return kernel.Principal{}, &awsjson.Error{Type: "IncompleteSignature", Status: http.StatusBadRequest, Message: err.Error()}
	}
	return kernel.Principal{
		ID: cred.AccessKey,
		Scope: kernel.Scope{Provider: "aws", Path: []kernel.ScopeSegment{
			{Key: "account", Value: DefaultAccount},
			{Key: "region", Value: cred.Region},
		}},
	}, nil
}

// WriteError writes err in the AWS JSON shape.
func (p *Provider) WriteError(w http.ResponseWriter, err error) { awsjson.WriteError(w, err) }
