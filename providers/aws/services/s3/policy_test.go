package s3

import (
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/providers/aws/services/iam/policy"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// statement returns a policy with one statement, written from its JSON fields.
func statement(fields string) string {
	return `{"Version": "2012-10-17", "Statement": [{` + fields + `}]}`
}

const readOnly = `"Effect": "Allow", "Principal": {"AWS": "arn:aws:iam::111111111111:root"}, "Action": "s3:GetObject", "Resource": "arn:aws:s3:::bkt/*"`

func (e *env) putPolicy(t *testing.T, doc string) {
	t.Helper()
	if _, err := e.s.PutBucketPolicy(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketPolicyRequest{Bucket: "bkt", Policy: doc}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) isPublic(t *testing.T) bool {
	t.Helper()
	out, err := e.s.GetBucketPolicyStatus(e.ctx, &gen.GetBucketPolicyStatusRequest{Bucket: "bkt"})
	if err != nil {
		t.Fatal(err)
	}
	return *out.PolicyStatus.IsPublic
}

func TestBucketPolicy(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.GetBucketPolicy(e.ctx, &gen.GetBucketPolicyRequest{Bucket: "bkt"})
	if e := wantCode(t, err, "NoSuchBucketPolicy", 404); e.Fields["BucketName"] != "bkt" {
		t.Fatal(e.Fields)
	}
	_, err = e.s.GetBucketPolicyStatus(e.ctx, &gen.GetBucketPolicyStatusRequest{Bucket: "bkt"})
	wantCode(t, err, "NoSuchBucketPolicy", 404)

	// The policy is kept exactly as sent, whitespace included.
	doc := statement(readOnly)
	e.putPolicy(t, doc)
	got, err := e.s.GetBucketPolicy(e.ctx, &gen.GetBucketPolicyRequest{Bucket: "bkt"})
	if err != nil || got.Policy != doc {
		t.Fatalf("%+v %v", got, err)
	}
	if e.isPublic(t) {
		t.Fatal("a policy for one account is public")
	}
	// A new bucket blocks public policies, until that's turned off.
	public := statement(`"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::bkt/*"`)
	_, err = e.s.PutBucketPolicy(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketPolicyRequest{Bucket: "bkt", Policy: public})
	if e := wantCode(t, err, "AccessDenied", 403); !strings.Contains(e.Message, "BlockPublicPolicy") {
		t.Fatal(e.Message)
	}
	e.allowPublic(t, "bkt")
	e.putPolicy(t, public)
	if !e.isPublic(t) {
		t.Fatal("a policy for everyone isn't public")
	}

	if _, err := e.s.DeleteBucketPolicy(e.ctx, &gen.DeleteBucketPolicyRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetBucketPolicy(e.ctx, &gen.GetBucketPolicyRequest{Bucket: "bkt"})
	wantCode(t, err, "NoSuchBucketPolicy", 404)
	// Deleting a policy that isn't there is fine.
	if _, err := e.s.DeleteBucketPolicy(e.ctx, &gen.DeleteBucketPolicyRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
}

func TestBucketPolicyErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.PutBucketPolicy(e.ctx, &gen.PutBucketPolicyRequest{Bucket: "bkt", Policy: statement(readOnly)})
	wantCode(t, err, "InvalidRequest", 400)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	for _, bad := range []string{
		"not json",
		statement(`"Effect": "Allow", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::bkt/*"`),
		statement(`"Effect": "Allow", "Principal": "*", "Action": "sqs:SendMessage", "Resource": "arn:aws:s3:::bkt/*"`),
		statement(`"Effect": "Allow", "Principal": "*", "NotAction": "iam:*", "Resource": "arn:aws:s3:::bkt/*"`),
		statement(`"Effect": "Allow", "Principal": "*", "Action": "s3:*", "Resource": "arn:aws:s3:::other/*"`),
		statement(`"Effect": "Allow", "Principal": "*", "Action": "s3:*", "NotResource": "arn:aws:sqs:us-east-1:111111111111:q"`),
		statement(`"Effect": "Allow", "Principal": {"AWS": "someone"}, "Action": "s3:*", "Resource": "arn:aws:s3:::bkt"`),
		statement(`"Effect": "Allow", "NotPrincipal": {"CanonicalUser": "abc"}, "Action": "s3:*", "Resource": "arn:aws:s3:::bkt"`),
		statement(`"Effect": "Allow", "Principal": "*", "Action": "s3:*", "Resource": "arn:aws:s3:::bkt/` + strings.Repeat("k", maxPolicyChars) + `"`),
	} {
		_, err := e.s.PutBucketPolicy(ctx, &gen.PutBucketPolicyRequest{Bucket: "bkt", Policy: bad})
		wantCode(t, err, "MalformedPolicy", 400)
	}
	// Wildcards, the bucket itself and valid principals of each kind are accepted.
	e.putPolicy(t, `{"Version": "2012-10-17", "Statement": [
		{"Effect": "Deny", "Principal": {"AWS": ["111111111111", "arn:aws:sts::111111111111:assumed-role/r/s"]}, "Action": "*", "Resource": ["arn:aws:s3:::bkt", "arn:aws:s3:::b?t*/x"]},
		{"Effect": "Allow", "Principal": {"CanonicalUser": "`+canonicalID(account)+`", "Service": "logging.s3.amazonaws.com"}, "Action": "S3:PutObject", "Resource": "*"}]}`)

	for _, op := range []func() error{
		func() error {
			_, err := e.s.PutBucketPolicy(ctx, &gen.PutBucketPolicyRequest{Bucket: "missing", Policy: statement(readOnly)})
			return err
		},
		func() error {
			_, err := e.s.GetBucketPolicy(e.ctx, &gen.GetBucketPolicyRequest{Bucket: "missing"})
			return err
		},
		func() error {
			_, err := e.s.DeleteBucketPolicy(e.ctx, &gen.DeleteBucketPolicyRequest{Bucket: "missing"})
			return err
		},
		func() error {
			_, err := e.s.GetBucketPolicyStatus(e.ctx, &gen.GetBucketPolicyStatusRequest{Bucket: "missing"})
			return err
		},
	} {
		wantCode(t, op(), "NoSuchBucket", 404)
	}
	_, err = e.s.GetBucketPolicy(as(other, "us-east-1"), &gen.GetBucketPolicyRequest{Bucket: "bkt"})
	wantCode(t, err, "AccessDenied", 403)
}

func TestIsPublic(t *testing.T) {
	const allow = `"Effect": "Allow", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::bkt/*"`
	for _, tc := range []struct {
		name   string
		fields string
		public bool
	}{
		{"everyone", allow + `, "Principal": "*"`, true},
		{"any AWS principal", allow + `, "Principal": {"AWS": ["111111111111", "*"]}`, true},
		{"one account", allow + `, "Principal": {"AWS": "111111111111"}`, false},
		{"a service", allow + `, "Principal": {"Service": "logging.s3.amazonaws.com"}`, false},
		{"everyone but one", allow + `, "NotPrincipal": {"AWS": "111111111111"}`, true},
		{"denied to everyone", `"Effect": "Deny", "Action": "s3:*", "Resource": "arn:aws:s3:::bkt/*", "Principal": "*"`, false},
		{"from one VPC", allow + `, "Principal": "*", "Condition": {"StringEquals": {"aws:SourceVpc": "vpc-1"}}`, false},
		{"from an organization", allow + `, "Principal": "*", "Condition": {"ForAnyValue:StringLike": {"aws:PrincipalOrgID": ["o-1", "o-2"]}}`, false},
		{"from a wildcard account", allow + `, "Principal": "*", "Condition": {"StringLike": {"aws:SourceAccount": "1111*"}}`, true},
		{"from any VPC but one", allow + `, "Principal": "*", "Condition": {"StringNotEquals": {"aws:SourceVpc": "vpc-1"}}`, true},
		{"from a VPC if known", allow + `, "Principal": "*", "Condition": {"StringEqualsIfExists": {"aws:SourceVpc": "vpc-1"}}`, true},
		{"for all values", allow + `, "Principal": "*", "Condition": {"ForAllValues:StringEquals": {"aws:SourceVpc": "vpc-1"}}`, true},
		{"over HTTPS only", allow + `, "Principal": "*", "Condition": {"Bool": {"aws:SecureTransport": true}}`, true},
		{"with an unrelated key", allow + `, "Principal": "*", "Condition": {"StringEquals": {"s3:prefix": "home/"}}`, true},
		{"from a network", allow + `, "Principal": "*", "Condition": {"IpAddress": {"aws:SourceIp": ["10.0.0.0/8", "203.0.113.7", "2001:db8::/32"]}}`, false},
		{"from a wide IPv4 range", allow + `, "Principal": "*", "Condition": {"IpAddress": {"aws:SourceIp": "0.0.0.0/0"}}`, true},
		{"from a wide IPv6 range", allow + `, "Principal": "*", "Condition": {"IpAddress": {"aws:SourceIp": "2001::/16"}}`, true},
		{"from an invalid address", allow + `, "Principal": "*", "Condition": {"IpAddress": {"aws:SourceIp": "nowhere"}}`, true},
	} {
		d, err := policy.Parse(statement(tc.fields), policy.ResourceBased, maxPolicyChars)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := isPublic(d); got != tc.public {
			t.Errorf("%s: public = %v, want %v", tc.name, got, tc.public)
		}
	}
}

func TestWildcardMatch(t *testing.T) {
	for _, tc := range []struct {
		pattern, s string
		want       bool
	}{
		{"bkt", "bkt", true}, {"bkt", "bk", false}, {"bk", "bkt", false}, {"", "", true}, {"*", "", true}, {"**", "bkt", true},
		{"b*t", "bucket", true}, {"b*t", "bucke", false}, {"b?t", "bkt", true}, {"b?t", "bt", false}, {"*k*", "bkt", true},
		{"a*b*c", "aXbYbZc", true}, {"a*bc", "abXbc", true}, {"a*b?", "ab", false}, {"*x", "bkt", false},
	} {
		if got := wildcardMatch(tc.pattern, tc.s); got != tc.want {
			t.Errorf("wildcardMatch(%q, %q) = %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}
	// A pattern of many wildcards takes no longer than any other.
	if wildcardMatch(strings.Repeat("*a", 5000)+"b", strings.Repeat("a", 63)) {
		t.Fatal("matched")
	}
}

func TestPolicyDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.putPolicy(t, statement(readOnly))
	e.sabotage(t, `UPDATE buckets SET policy = 'not json'`)
	_, err := e.s.GetBucketPolicyStatus(e.ctx, &gen.GetBucketPolicyStatusRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `CREATE TRIGGER no_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err = e.s.PutBucketPolicy(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketPolicyRequest{Bucket: "bkt", Policy: statement(readOnly)})
	wantInternal(t, err)
	_, err = e.s.DeleteBucketPolicy(e.ctx, &gen.DeleteBucketPolicyRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER no_update; ALTER TABLE buckets DROP COLUMN policy`)
	_, err = e.s.GetBucketPolicy(e.ctx, &gen.GetBucketPolicyRequest{Bucket: "bkt"})
	wantInternal(t, err)
}
