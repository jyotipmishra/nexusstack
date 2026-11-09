package s3

import (
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// otherID is a canonical user ID of another account.
var otherID = canonicalID(other)

// describe renders grants as "grantee:permission" entries, in order.
func describe(grants []gen.Grant) string {
	var parts []string
	for _, g := range grants {
		who := g.Grantee.ID
		switch {
		case g.Grantee.URI != "":
			who = g.Grantee.URI[strings.LastIndex(g.Grantee.URI, "/")+1:]
		case who == canonicalID(account):
			who = "owner"
		case who == otherID:
			who = "other"
		case who == execReadID:
			who = "ec2"
		}
		parts = append(parts, who+":"+g.Permission)
	}
	return strings.Join(parts, " ")
}

func (e *env) bucketACL(t *testing.T) string {
	t.Helper()
	out, err := e.s.GetBucketAcl(e.ctx, &gen.GetBucketAclRequest{Bucket: "bkt"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Owner.ID != canonicalID(account) {
		t.Fatalf("owner %+v", out.Owner)
	}
	return describe(out.Grants)
}

func (e *env) objectACL(t *testing.T, key, version string) string {
	t.Helper()
	out, err := e.s.GetObjectAcl(e.ctx, &gen.GetObjectAclRequest{Bucket: "bkt", Key: key, VersionId: version})
	if err != nil {
		t.Fatal(err)
	}
	return describe(out.Grants)
}

// withACLs lets a bucket have ACLs, including public ones.
func (e *env) withACLs(t *testing.T) {
	t.Helper()
	if _, err := e.s.PutBucketOwnershipControls(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt",
		OwnershipControls: ownershipRule("ObjectWriter")}); err != nil {
		t.Fatal(err)
	}
	e.allowPublic(t, "bkt")
}

func TestBucketAcl(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	if got := e.bucketACL(t); got != "owner:FULL_CONTROL" {
		t.Fatal(got)
	}
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	put := func(in gen.PutBucketAclRequest) error {
		in.Bucket = "bkt"
		_, err := e.s.PutBucketAcl(ctx, &in)
		return err
	}
	// Without ACLs, only an ACL that grants the owner alone is accepted.
	wantCode(t, put(gen.PutBucketAclRequest{ACL: "public-read"}), "AccessControlListNotSupported", 400)
	if err := put(gen.PutBucketAclRequest{ACL: "private"}); err != nil {
		t.Fatal(err)
	}
	// With ACLs on, public grants still wait for the public access block to go.
	if _, err := e.s.PutBucketOwnershipControls(ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt", OwnershipControls: ownershipRule("ObjectWriter")}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, put(gen.PutBucketAclRequest{ACL: "authenticated-read"}), "AccessDenied", 403)
	if err := put(gen.PutBucketAclRequest{GrantRead: `id="` + otherID + `"`}); err != nil {
		t.Fatal(err)
	}
	if got := e.bucketACL(t); got != "other:READ" {
		t.Fatal(got)
	}
	e.allowPublic(t, "bkt")

	for _, tc := range []struct {
		in   gen.PutBucketAclRequest
		want string
	}{
		{gen.PutBucketAclRequest{ACL: "public-read"}, "owner:FULL_CONTROL AllUsers:READ"},
		{gen.PutBucketAclRequest{ACL: "public-read-write"}, "owner:FULL_CONTROL AllUsers:READ AllUsers:WRITE"},
		{gen.PutBucketAclRequest{ACL: "authenticated-read"}, "owner:FULL_CONTROL AuthenticatedUsers:READ"},
		{gen.PutBucketAclRequest{ACL: "log-delivery-write"}, "owner:FULL_CONTROL LogDelivery:WRITE LogDelivery:READ_ACP"},
		// Grant headers are listed in S3's order of permissions, whatever order they came in.
		{gen.PutBucketAclRequest{GrantWriteACP: `id="` + otherID + `"`, GrantFullControl: `id="` + canonicalID(account) + `"`,
			GrantRead: `uri="` + allUsers + `", id=` + otherID}, "owner:FULL_CONTROL AllUsers:READ other:READ other:WRITE_ACP"},
		{gen.PutBucketAclRequest{AccessControlPolicy: &gen.AccessControlPolicy{Owner: &gen.Owner{ID: canonicalID(account)}, Grants: []gen.Grant{
			{Grantee: &gen.Grantee{Type: "CanonicalUser", ID: canonicalID(account), DisplayName: "me"}, Permission: "FULL_CONTROL"},
			{Grantee: &gen.Grantee{Type: "Group", URI: logDelivery}, Permission: "WRITE"},
		}}}, "owner:FULL_CONTROL LogDelivery:WRITE"},
	} {
		if err := put(tc.in); err != nil {
			t.Fatalf("%+v: %v", tc.in, err)
		}
		if got := e.bucketACL(t); got != tc.want {
			t.Errorf("%+v: %s, want %s", tc.in, got, tc.want)
		}
	}
	// ACLs can't be turned off while the bucket's ACL grants others access.
	_, err := e.s.PutBucketOwnershipControls(ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt", OwnershipControls: ownershipRule("BucketOwnerEnforced")})
	wantCode(t, err, "InvalidBucketAclWithObjectOwnership", 400)
	if err := put(gen.PutBucketAclRequest{GrantFullControl: `id="` + canonicalID(account) + `"`}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.PutBucketOwnershipControls(ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt", OwnershipControls: ownershipRule("BucketOwnerEnforced")}); err != nil {
		t.Fatal(err)
	}
}

func TestObjectAcl(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	v1 := e.put(t, e.ctx, "bkt", "k", "1").VersionId
	if got := e.objectACL(t, "k", ""); got != "owner:FULL_CONTROL" {
		t.Fatal(got)
	}
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	_, err := e.s.PutObjectAcl(ctx, &gen.PutObjectAclRequest{Bucket: "bkt", Key: "k", ACL: "public-read"})
	wantCode(t, err, "AccessControlListNotSupported", 400)
	e.withACLs(t)
	e.put(t, e.ctx, "bkt", "k", "2", func(in *gen.PutObjectRequest) { in.ACL = "public-read" })

	// The latest version, or the one named.
	if got := e.objectACL(t, "k", ""); got != "owner:FULL_CONTROL AllUsers:READ" {
		t.Fatal(got)
	}
	if _, err := e.s.PutObjectAcl(ctx, &gen.PutObjectAclRequest{Bucket: "bkt", Key: "k", VersionId: v1, ACL: "aws-exec-read"}); err != nil {
		t.Fatal(err)
	}
	if got := e.objectACL(t, "k", v1); got != "owner:FULL_CONTROL ec2:READ" {
		t.Fatal(got)
	}
	if _, err := e.s.PutObjectAcl(ctx, &gen.PutObjectAclRequest{Bucket: "bkt", Key: "k", GrantReadACP: `id="` + otherID + `"`}); err != nil {
		t.Fatal(err)
	}
	if got := e.objectACL(t, "k", ""); got != "other:READ_ACP" {
		t.Fatal(got)
	}
	// Canned ACLs that name the bucket owner mean the owner, who wrote the object here.
	if _, err := e.s.PutObjectAcl(ctx, &gen.PutObjectAclRequest{Bucket: "bkt", Key: "k", ACL: "bucket-owner-full-control"}); err != nil {
		t.Fatal(err)
	}
	if got := e.objectACL(t, "k", ""); got != "owner:FULL_CONTROL" {
		t.Fatal(got)
	}

	// A delete marker has no ACL.
	marker, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetObjectAcl(e.ctx, &gen.GetObjectAclRequest{Bucket: "bkt", Key: "k"})
	wantCode(t, err, "NoSuchKey", 404)
	_, err = e.s.PutObjectAcl(ctx, &gen.PutObjectAclRequest{Bucket: "bkt", Key: "k", VersionId: marker.VersionId, ACL: "private"})
	wantCode(t, err, "MethodNotAllowed", 405)
}

func TestAclErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	e.withACLs(t)
	_, err := e.s.PutBucketAcl(e.ctx, &gen.PutBucketAclRequest{Bucket: "bkt", ACL: "private"})
	wantCode(t, err, "InvalidRequest", 400)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	grants := func(gs ...gen.Grant) *gen.AccessControlPolicy { return &gen.AccessControlPolicy{Grants: gs} }
	many := grants()
	for range 101 {
		many.Grants = append(many.Grants, canonicalGrant(otherID, "READ"))
	}
	for _, tc := range []struct {
		name   string
		in     gen.PutObjectAclRequest
		code   string
		status int
	}{
		{"canned and body", gen.PutObjectAclRequest{ACL: "private", AccessControlPolicy: grants()}, "UnexpectedContent", 400},
		{"headers and body", gen.PutObjectAclRequest{GrantRead: `id="` + otherID + `"`, AccessControlPolicy: grants()}, "UnexpectedContent", 400},
		{"canned and headers", gen.PutObjectAclRequest{ACL: "private", GrantRead: `id="` + otherID + `"`}, "InvalidRequest", 400},
		{"nothing", gen.PutObjectAclRequest{}, "MissingSecurityHeader", 400},
		{"unknown canned", gen.PutObjectAclRequest{ACL: "log-delivery-write"}, "InvalidArgument", 400},
		{"header without a value", gen.PutObjectAclRequest{GrantRead: "everyone"}, "InvalidArgument", 400},
		{"header with an unknown kind", gen.PutObjectAclRequest{GrantRead: `name="x"`}, "InvalidArgument", 400},
		{"e-mail grantee", gen.PutObjectAclRequest{GrantRead: `emailAddress="a@example.com"`}, "UnresolvableGrantByEmailAddress", 400},
		{"bad id", gen.PutObjectAclRequest{GrantRead: `id="abc"`}, "InvalidArgument", 400},
		{"bad group", gen.PutObjectAclRequest{GrantRead: `uri="http://example.com/everyone"`}, "InvalidArgument", 400},
		{"no grantee", gen.PutObjectAclRequest{AccessControlPolicy: grants(gen.Grant{Permission: "READ"})}, "MalformedACLError", 400},
		{"bad permission", gen.PutObjectAclRequest{AccessControlPolicy: grants(canonicalGrant(otherID, "DELETE"))}, "MalformedACLError", 400},
		{"bad type", gen.PutObjectAclRequest{AccessControlPolicy: grants(gen.Grant{Grantee: &gen.Grantee{Type: "Robot"}, Permission: "READ"})}, "MalformedACLError", 400},
		{"bad grantee", gen.PutObjectAclRequest{AccessControlPolicy: grants(groupGrant("x", "READ"))}, "InvalidArgument", 400},
		{"too many grants", gen.PutObjectAclRequest{AccessControlPolicy: many}, "MalformedACLError", 400},
		{"missing key", gen.PutObjectAclRequest{Key: "missing", ACL: "private"}, "NoSuchKey", 404},
		{"missing bucket", gen.PutObjectAclRequest{Bucket: "missing", ACL: "private"}, "NoSuchBucket", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.in.Bucket == "" {
				tc.in.Bucket = "bkt"
			}
			if tc.in.Key == "" {
				tc.in.Key = "k"
			}
			_, err := e.s.PutObjectAcl(ctx, &tc.in)
			wantCode(t, err, tc.code, tc.status)
		})
	}
	_, err = e.s.PutObjectAcl(e.ctx, &gen.PutObjectAclRequest{Bucket: "bkt", Key: "k", ACL: "private"})
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.PutBucketAcl(ctx, &gen.PutBucketAclRequest{Bucket: "bkt", GrantRead: `id="abc"`})
	wantCode(t, err, "InvalidArgument", 400)
	_, err = e.s.PutBucketAcl(ctx, &gen.PutBucketAclRequest{Bucket: "missing", ACL: "private"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketAcl(e.ctx, &gen.GetBucketAclRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetObjectAcl(e.ctx, &gen.GetObjectAclRequest{Bucket: "missing", Key: "k"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetObjectAcl(e.ctx, &gen.GetObjectAclRequest{Bucket: "bkt", Key: "missing"})
	wantCode(t, err, "NoSuchKey", 404)
	// The public access block applies to object ACLs too.
	if _, err := e.s.PutPublicAccessBlock(ctx, &gen.PutPublicAccessBlockRequest{Bucket: "bkt",
		PublicAccessBlockConfiguration: &gen.PublicAccessBlockConfiguration{BlockPublicAcls: ptr(true)}}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.PutObjectAcl(ctx, &gen.PutObjectAclRequest{Bucket: "bkt", Key: "k", GrantRead: `uri="` + authenticatedUsers + `"`})
	wantCode(t, err, "AccessDenied", 403)
}

func TestAclDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	e.sabotage(t, `CREATE TRIGGER no_bucket BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_object BEFORE UPDATE ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.s.PutBucketAcl(ctx, &gen.PutBucketAclRequest{Bucket: "bkt", ACL: "private"})
	wantInternal(t, err)
	_, err = e.s.PutObjectAcl(ctx, &gen.PutObjectAclRequest{Bucket: "bkt", Key: "k", ACL: "private"})
	wantInternal(t, err)
}
