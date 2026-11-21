package s3

import (
	"context"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/iam/policy"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// maxPolicyChars is the largest bucket policy S3 accepts: 20 KB.
const maxPolicyChars = 20 << 10

var (
	awsPrincipal       = regexp.MustCompile(`^(\*|[0-9]{12}|arn:aws:(iam|sts)::[0-9]{12}:.+)$`)
	canonicalPrincipal = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func malformedPolicy(message string) error {
	return s3Error("MalformedPolicy", http.StatusBadRequest, message)
}

func noSuchBucketPolicy(bucket string) error {
	e := s3Error("NoSuchBucketPolicy", http.StatusNotFound, "The bucket policy does not exist")
	e.Fields = map[string]any{"BucketName": bucket}
	return e
}

// parseBucketPolicy validates a bucket policy: a resource-based policy whose actions are S3
// actions, whose resources are this bucket or objects in it, and whose principals are valid.
func parseBucketPolicy(doc, bucket string) (*policy.Document, error) {
	d, err := policy.Parse(doc, policy.ResourceBased, maxPolicyChars)
	if err != nil { // Parse reports only reasons a document is invalid.
		return nil, malformedPolicy(err.Error())
	}
	for _, st := range d.Statement {
		for _, a := range slices.Concat(st.Action, st.NotAction) {
			if a != "*" && !strings.HasPrefix(strings.ToLower(a), "s3:") {
				return nil, malformedPolicy("Policy has invalid action")
			}
		}
		for _, r := range slices.Concat(st.Resource, st.NotResource) {
			if !inBucket(r, bucket) {
				return nil, malformedPolicy("Policy has invalid resource")
			}
		}
		for _, p := range []map[string][]string{st.Principal, st.NotPrincipal} {
			for _, arn := range p["AWS"] {
				if !awsPrincipal.MatchString(arn) {
					return nil, malformedPolicy("Invalid principal in policy")
				}
			}
			for _, id := range p["CanonicalUser"] {
				if !canonicalPrincipal.MatchString(id) {
					return nil, malformedPolicy("Invalid principal in policy")
				}
			}
		}
	}
	return d, nil
}

// inBucket reports whether a policy resource can refer to the bucket or objects in it.
func inBucket(resource, bucket string) bool {
	if resource == "*" {
		return true
	}
	rest, ok := strings.CutPrefix(resource, "arn:aws:s3:::")
	name, _, _ := strings.Cut(rest, "/")
	return ok && wildcardMatch(name, bucket)
}

// wildcardMatch matches s against a pattern in which * matches any run of characters and
// ? any one. It takes time proportional to the lengths multiplied, whatever the pattern.
func wildcardMatch(pattern, s string) bool {
	// matched[j] reports whether the pattern read so far matches s[:j].
	matched, next := make([]bool, len(s)+1), make([]bool, len(s)+1)
	matched[0] = true
	for i := range len(pattern) {
		c := pattern[i]
		if c == '*' {
			// A star matches s[:j+1] if what came before matched it, or matched s[:j].
			for j := range len(s) {
				matched[j+1] = matched[j+1] || matched[j]
			}
			continue
		}
		next[0] = false
		for j := range len(s) {
			next[j+1] = matched[j] && (c == '?' || c == s[j])
		}
		matched, next = next, matched
	}
	return matched[len(s)]
}

// restrictingKeys are the condition keys that, set to fixed values, limit a grant to known
// callers, so a policy that allows everyone under them isn't public.
var restrictingKeys = map[string]bool{
	"aws:sourceip": true, "aws:sourcevpc": true, "aws:sourcevpce": true, "aws:sourcearn": true, "aws:sourceaccount": true,
	"aws:sourceowner": true, "aws:sourceorgid": true, "aws:sourceorgpaths": true, "aws:principalaccount": true,
	"aws:principalarn": true, "aws:principalorgid": true, "aws:principalorgpaths": true, "aws:userid": true,
	"aws:principalservicename": true, "s3:dataaccesspointarn": true, "s3:dataaccesspointaccount": true,
}

// restrictingOperators are the condition operators that require a key to have a value. A
// negated operator, or one ending in IfExists, also lets through callers without the key.
var restrictingOperators = map[string]bool{
	"stringequals": true, "stringequalsignorecase": true, "stringlike": true, "arnequals": true, "arnlike": true, "ipaddress": true,
}

// isPublic applies S3's rule: a policy is public if it allows anyone, unless a condition
// limits the grant to fixed values of a key that identifies callers.
func isPublic(d *policy.Document) bool {
	return slices.ContainsFunc(d.Statement, func(st policy.Statement) bool { return st.Effect == "Allow" && publicStatement(st) })
}

// publicStatement reports whether a statement applies to anyone, with no condition that
// limits it to known callers.
func publicStatement(st policy.Statement) bool {
	everyone := st.NotPrincipal != nil
	for typ, values := range st.Principal {
		everyone = everyone || typ == "*" || typ == "AWS" && slices.Contains(values, "*")
	}
	return everyone && !restricted(st.Condition)
}

// matchesAny reports whether a value matches any of the patterns, as policies match actions
// and resources: with wildcards, and for actions without regard to case.
func matchesAny(patterns []string, value string, fold bool) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		if fold {
			p, value = strings.ToLower(p), strings.ToLower(value)
		}
		return wildcardMatch(p, value)
	})
}

// covers reports whether a statement's actions and resources include an action on a resource.
func covers(st policy.Statement, action, resource string) bool {
	actionOK := matchesAny(st.Action, action, true) || st.NotAction != nil && !matchesAny(st.NotAction, action, true)
	resourceOK := matchesAny(st.Resource, resource, false) || st.NotResource != nil && !matchesAny(st.NotResource, resource, false)
	return actionOK && resourceOK
}

// policyAllowsAnyone reports whether a policy lets anyone, without credentials, take an
// action on a resource. A Deny that applies to everyone wins. Conditions that only known
// callers could meet keep an Allow from counting.
func policyAllowsAnyone(d *policy.Document, action, resource string) bool {
	allowed := false
	for _, st := range d.Statement {
		if !covers(st, action, resource) || !publicStatement(st) {
			continue
		}
		if st.Effect == "Deny" {
			return false
		}
		allowed = true
	}
	return allowed
}

func restricted(conditions map[string]map[string][]string) bool {
	for op, keys := range conditions {
		// ForAnyValue: still requires a matching value. ForAllValues: passes a request
		// without the key, so it doesn't restrict, and neither does IfExists.
		if !restrictingOperators[strings.TrimPrefix(strings.ToLower(op), "foranyvalue:")] {
			continue
		}
		for key, values := range keys {
			if restrictingKeys[strings.ToLower(key)] && fixed(strings.ToLower(key), values) {
				return true
			}
		}
	}
	return false
}

// fixed reports whether condition values name specific callers: no wildcards, and for IP
// addresses no range wider than a /8 for IPv4 or a /32 for IPv6.
func fixed(key string, values []string) bool {
	for _, v := range values {
		if strings.ContainsAny(v, "*?") {
			return false
		}
		if key != "aws:sourceip" {
			continue
		}
		prefix, err := netip.ParsePrefix(v)
		if err != nil {
			addr, err := netip.ParseAddr(v)
			if err != nil {
				return false
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if prefix.Addr().Is4() && prefix.Bits() < 8 || prefix.Addr().Is6() && prefix.Bits() < 32 {
			return false
		}
	}
	return true
}

// storedPolicy returns a bucket's policy, failing if it has none.
func (s *Service) storedPolicy(ctx context.Context, bucket string) (string, error) {
	var doc string
	if err := s.db.QueryRowContext(ctx, `SELECT policy FROM buckets WHERE name = ?`, bucket).Scan(&doc); err != nil {
		return "", err
	}
	if doc == "" {
		return "", noSuchBucketPolicy(bucket)
	}
	return doc, nil
}

// PutBucketPolicy sets a bucket's policy, kept exactly as sent. Policies are stored and
// reported, but requests aren't checked against them yet.
func (s *Service) PutBucketPolicy(ctx context.Context, in *gen.PutBucketPolicyRequest) (*gen.Unit, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	d, err := parseBucketPolicy(in.Policy, in.Bucket)
	if err != nil {
		return nil, err
	}
	if b.blocks(blockPublicPolicy) && isPublic(d) {
		return nil, s3Error("AccessDenied", http.StatusForbidden,
			"User is not authorized to perform: s3:PutBucketPolicy on resource: \"arn:aws:s3:::"+in.Bucket+"\" because public policies are blocked by the BlockPublicPolicy block public access setting.")
	}
	_, err = s.db.ExecContext(ctx, `UPDATE buckets SET policy = ? WHERE name = ?`, in.Policy, in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketPolicy returns a bucket's policy as it was set.
func (s *Service) GetBucketPolicy(ctx context.Context, in *gen.GetBucketPolicyRequest) (*gen.GetBucketPolicyOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	doc, err := s.storedPolicy(ctx, in.Bucket)
	if err != nil {
		return nil, err
	}
	return &gen.GetBucketPolicyOutput{Policy: doc}, nil
}

// DeleteBucketPolicy removes a bucket's policy, if it has one.
func (s *Service) DeleteBucketPolicy(ctx context.Context, in *gen.DeleteBucketPolicyRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET policy = '' WHERE name = ?`, in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketPolicyStatus reports whether a bucket's policy makes it public.
func (s *Service) GetBucketPolicyStatus(ctx context.Context, in *gen.GetBucketPolicyStatusRequest) (*gen.GetBucketPolicyStatusOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	doc, err := s.storedPolicy(ctx, in.Bucket)
	if err != nil {
		return nil, err
	}
	d, err := policy.Parse(doc, policy.ResourceBased, maxPolicyChars)
	if err != nil {
		return nil, err
	}
	public := isPublic(d)
	return &gen.GetBucketPolicyStatusOutput{PolicyStatus: &gen.PolicyStatus{IsPublic: &public}}, nil
}
