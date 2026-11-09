package s3

import (
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// allowPublic removes a bucket's public access block, which every new bucket has.
func (e *env) allowPublic(t *testing.T, bucket string) {
	t.Helper()
	if _, err := e.s.DeletePublicAccessBlock(e.ctx, &gen.DeletePublicAccessBlockRequest{Bucket: bucket}); err != nil {
		t.Fatal(err)
	}
}

func encryption(algorithm, key string) *gen.ServerSideEncryptionConfiguration {
	return &gen.ServerSideEncryptionConfiguration{Rules: []gen.ServerSideEncryptionRule{
		{ApplyServerSideEncryptionByDefault: &gen.ServerSideEncryptionByDefault{SSEAlgorithm: algorithm, KMSMasterKeyID: key}},
	}}
}

func (e *env) encryption(t *testing.T) gen.ServerSideEncryptionRule {
	t.Helper()
	out, err := e.s.GetBucketEncryption(e.ctx, &gen.GetBucketEncryptionRequest{Bucket: "bkt"})
	if err != nil {
		t.Fatal(err)
	}
	return out.ServerSideEncryptionConfiguration.Rules[0]
}

func TestBucketEncryption(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	// Every bucket encrypts with SSE-S3 unless told otherwise.
	if rule := e.encryption(t); rule.ApplyServerSideEncryptionByDefault.SSEAlgorithm != "AES256" || *rule.BucketKeyEnabled || rule.BlockedEncryptionTypes != nil {
		t.Fatalf("%+v", rule)
	}
	if out := e.put(t, e.ctx, "bkt", "before", "x"); out.ServerSideEncryption != "AES256" || out.SSEKMSKeyId != "" {
		t.Fatalf("%+v", out)
	}

	cfg := encryption("aws:kms", "arn:aws:kms:us-east-1:111111111111:key/k1")
	cfg.Rules[0].BucketKeyEnabled = ptr(true)
	cfg.Rules[0].BlockedEncryptionTypes = &gen.BlockedEncryptionTypes{EncryptionType: []string{"SSE-C"}}
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	if _, err := e.s.PutBucketEncryption(ctx, &gen.PutBucketEncryptionRequest{Bucket: "bkt", ServerSideEncryptionConfiguration: cfg}); err != nil {
		t.Fatal(err)
	}
	rule := e.encryption(t)
	if def := rule.ApplyServerSideEncryptionByDefault; def.SSEAlgorithm != "aws:kms" || def.KMSMasterKeyID != "arn:aws:kms:us-east-1:111111111111:key/k1" ||
		!*rule.BucketKeyEnabled || rule.BlockedEncryptionTypes.EncryptionType[0] != "SSE-C" {
		t.Fatalf("%+v %+v", rule, def)
	}

	// New objects get the default unless the request names its own encryption. Existing
	// objects keep theirs.
	const key = "arn:aws:kms:us-east-1:111111111111:key/k1"
	if out := e.put(t, e.ctx, "bkt", "k", "x"); out.ServerSideEncryption != "aws:kms" || out.SSEKMSKeyId != key {
		t.Fatalf("%+v", out)
	}
	if out := e.put(t, e.ctx, "bkt", "own", "x", func(in *gen.PutObjectRequest) { in.ServerSideEncryption = "AES256" }); out.ServerSideEncryption != "AES256" || out.SSEKMSKeyId != "" {
		t.Fatalf("%+v", out)
	}
	if head, _ := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "before"}); head.ServerSideEncryption != "AES256" {
		t.Fatalf("%+v", head)
	}
	copied, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "copy", CopySource: "bkt/before"})
	if err != nil || copied.ServerSideEncryption != "aws:kms" || copied.SSEKMSKeyId != key {
		t.Fatalf("%+v %v", copied, err)
	}
	upload, err := e.s.CreateMultipartUpload(e.ctx, &gen.CreateMultipartUploadRequest{Bucket: "bkt", Key: "big"})
	if err != nil || upload.ServerSideEncryption != "aws:kms" || upload.SSEKMSKeyId != key {
		t.Fatalf("%+v %v", upload, err)
	}

	if _, err := e.s.DeleteBucketEncryption(e.ctx, &gen.DeleteBucketEncryptionRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
	if rule := e.encryption(t); rule.ApplyServerSideEncryptionByDefault.SSEAlgorithm != "AES256" || rule.ApplyServerSideEncryptionByDefault.KMSMasterKeyID != "" || *rule.BucketKeyEnabled {
		t.Fatalf("%+v", rule)
	}
}

func TestBucketEncryptionErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.PutBucketEncryption(e.ctx, &gen.PutBucketEncryptionRequest{Bucket: "bkt", ServerSideEncryptionConfiguration: encryption("AES256", "")})
	wantCode(t, err, "InvalidRequest", 400)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	blocked := encryption("AES256", "")
	blocked.Rules[0].BlockedEncryptionTypes = &gen.BlockedEncryptionTypes{EncryptionType: []string{"SSE-KMS"}}
	for _, tc := range []struct {
		cfg  *gen.ServerSideEncryptionConfiguration
		code string
	}{
		{&gen.ServerSideEncryptionConfiguration{}, "MalformedXML"},
		{&gen.ServerSideEncryptionConfiguration{Rules: append(encryption("AES256", "").Rules, encryption("aws:kms", "").Rules...)}, "MalformedXML"},
		{&gen.ServerSideEncryptionConfiguration{Rules: []gen.ServerSideEncryptionRule{{BucketKeyEnabled: ptr(true)}}}, "MalformedXML"},
		{encryption("rot13", ""), "MalformedXML"},
		{blocked, "MalformedXML"},
		{encryption("AES256", "k"), "InvalidArgument"},
	} {
		_, err := e.s.PutBucketEncryption(ctx, &gen.PutBucketEncryptionRequest{Bucket: "bkt", ServerSideEncryptionConfiguration: tc.cfg})
		wantCode(t, err, tc.code, 400)
	}
	// A KMS default needs no key, which means the AWS managed key.
	if _, err := e.s.PutBucketEncryption(ctx, &gen.PutBucketEncryptionRequest{Bucket: "bkt", ServerSideEncryptionConfiguration: encryption("aws:kms:dsse", "")}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.PutBucketEncryption(ctx, &gen.PutBucketEncryptionRequest{Bucket: "missing", ServerSideEncryptionConfiguration: encryption("AES256", "")})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketEncryption(e.ctx, &gen.GetBucketEncryptionRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeleteBucketEncryption(e.ctx, &gen.DeleteBucketEncryptionRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func (e *env) ownership(t *testing.T, bucket string) string {
	t.Helper()
	out, err := e.s.GetBucketOwnershipControls(e.ctx, &gen.GetBucketOwnershipControlsRequest{Bucket: bucket})
	if err != nil {
		t.Fatal(err)
	}
	return out.OwnershipControls.Rules[0].ObjectOwnership
}

func ownershipRule(value string) *gen.OwnershipControls {
	return &gen.OwnershipControls{Rules: []gen.OwnershipControlsRule{{ObjectOwnership: value}}}
}

func TestOwnershipControls(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	if got := e.ownership(t, "bkt"); got != "BucketOwnerEnforced" {
		t.Fatal(got)
	}
	_, err := e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body("x"), ACL: "bucket-owner-read"})
	wantCode(t, err, "AccessControlListNotSupported", 400)

	// With ACLs turned on, objects can have them.
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	if _, err := e.s.PutBucketOwnershipControls(ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt", OwnershipControls: ownershipRule("ObjectWriter")}); err != nil {
		t.Fatal(err)
	}
	if got := e.ownership(t, "bkt"); got != "ObjectWriter" {
		t.Fatal(got)
	}
	e.put(t, e.ctx, "bkt", "k", "x", func(in *gen.PutObjectRequest) { in.ACL = "bucket-owner-read" })

	// Without controls, the bucket behaves as ObjectWriter did: ACLs apply.
	if _, err := e.s.DeleteBucketOwnershipControls(e.ctx, &gen.DeleteBucketOwnershipControlsRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetBucketOwnershipControls(e.ctx, &gen.GetBucketOwnershipControlsRequest{Bucket: "bkt"})
	if e := wantCode(t, err, "OwnershipControlsNotFoundError", 404); e.Fields["BucketName"] != "bkt" {
		t.Fatal(e.Fields)
	}
	e.put(t, e.ctx, "bkt", "k", "x", func(in *gen.PutObjectRequest) { in.ACL = "bucket-owner-read" })

	// ACLs can't be turned off while the bucket's own ACL grants others access.
	e.allowPublic(t, "bkt")
	if _, err := e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "bkt", ACL: "public-read", ObjectOwnership: "ObjectWriter"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.PutBucketOwnershipControls(ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt", OwnershipControls: ownershipRule("BucketOwnerEnforced")})
	wantCode(t, err, "InvalidBucketAclWithObjectOwnership", 400)
	if _, err := e.s.PutBucketOwnershipControls(ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt", OwnershipControls: ownershipRule("BucketOwnerPreferred")}); err != nil {
		t.Fatal(err)
	}
}

func TestOwnershipControlsErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.PutBucketOwnershipControls(e.ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt", OwnershipControls: ownershipRule("ObjectWriter")})
	wantCode(t, err, "InvalidRequest", 400)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	for _, bad := range []*gen.OwnershipControls{{}, ownershipRule("Everyone"),
		{Rules: []gen.OwnershipControlsRule{{ObjectOwnership: "ObjectWriter"}, {ObjectOwnership: "ObjectWriter"}}}} {
		_, err := e.s.PutBucketOwnershipControls(ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt", OwnershipControls: bad})
		wantCode(t, err, "MalformedXML", 400)
	}
	_, err = e.s.PutBucketOwnershipControls(ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "missing", OwnershipControls: ownershipRule("ObjectWriter")})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketOwnershipControls(e.ctx, &gen.GetBucketOwnershipControlsRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeleteBucketOwnershipControls(e.ctx, &gen.DeleteBucketOwnershipControlsRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestPublicAccessBlock(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	get := func() *gen.PublicAccessBlockConfiguration {
		t.Helper()
		out, err := e.s.GetPublicAccessBlock(e.ctx, &gen.GetPublicAccessBlockRequest{Bucket: "bkt"})
		if err != nil {
			t.Fatal(err)
		}
		return out.PublicAccessBlockConfiguration
	}
	// A new bucket blocks everything.
	if c := get(); !*c.BlockPublicAcls || !*c.IgnorePublicAcls || !*c.BlockPublicPolicy || !*c.RestrictPublicBuckets {
		t.Fatalf("%+v", c)
	}
	// A flag left out is off.
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	if _, err := e.s.PutPublicAccessBlock(ctx, &gen.PutPublicAccessBlockRequest{Bucket: "bkt",
		PublicAccessBlockConfiguration: &gen.PublicAccessBlockConfiguration{BlockPublicPolicy: ptr(true), IgnorePublicAcls: ptr(false)}}); err != nil {
		t.Fatal(err)
	}
	if c := get(); *c.BlockPublicAcls || *c.IgnorePublicAcls || !*c.BlockPublicPolicy || *c.RestrictPublicBuckets {
		t.Fatalf("%+v", c)
	}
	// Public ACLs are allowed now, and public policies still aren't.
	if _, err := e.s.PutBucketOwnershipControls(ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt", OwnershipControls: ownershipRule("ObjectWriter")}); err != nil {
		t.Fatal(err)
	}
	e.put(t, e.ctx, "bkt", "k", "x", func(in *gen.PutObjectRequest) { in.ACL = "public-read" })
	_, err := e.s.PutBucketPolicy(ctx, &gen.PutBucketPolicyRequest{Bucket: "bkt",
		Policy: statement(`"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::bkt/*"`)})
	wantCode(t, err, "AccessDenied", 403)

	if _, err := e.s.DeletePublicAccessBlock(e.ctx, &gen.DeletePublicAccessBlockRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetPublicAccessBlock(e.ctx, &gen.GetPublicAccessBlockRequest{Bucket: "bkt"})
	if e := wantCode(t, err, "NoSuchPublicAccessBlockConfiguration", 404); e.Fields["BucketName"] != "bkt" {
		t.Fatal(e.Fields)
	}
}

func TestPublicAccessBlockErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	none := &gen.PublicAccessBlockConfiguration{}
	_, err := e.s.PutPublicAccessBlock(e.ctx, &gen.PutPublicAccessBlockRequest{Bucket: "bkt", PublicAccessBlockConfiguration: none})
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.PutPublicAccessBlock(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutPublicAccessBlockRequest{Bucket: "missing", PublicAccessBlockConfiguration: none})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetPublicAccessBlock(e.ctx, &gen.GetPublicAccessBlockRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeletePublicAccessBlock(e.ctx, &gen.DeletePublicAccessBlockRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestSettingsDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	e.sabotage(t, `CREATE TRIGGER no_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	for _, op := range []func() error{
		func() error {
			_, err := e.s.PutBucketEncryption(ctx, &gen.PutBucketEncryptionRequest{Bucket: "bkt", ServerSideEncryptionConfiguration: encryption("AES256", "")})
			return err
		},
		func() error {
			_, err := e.s.DeleteBucketEncryption(e.ctx, &gen.DeleteBucketEncryptionRequest{Bucket: "bkt"})
			return err
		},
		func() error {
			_, err := e.s.PutBucketOwnershipControls(ctx, &gen.PutBucketOwnershipControlsRequest{Bucket: "bkt", OwnershipControls: ownershipRule("ObjectWriter")})
			return err
		},
		func() error {
			_, err := e.s.DeleteBucketOwnershipControls(e.ctx, &gen.DeleteBucketOwnershipControlsRequest{Bucket: "bkt"})
			return err
		},
		func() error {
			_, err := e.s.PutPublicAccessBlock(ctx, &gen.PutPublicAccessBlockRequest{Bucket: "bkt", PublicAccessBlockConfiguration: &gen.PublicAccessBlockConfiguration{}})
			return err
		},
		func() error {
			_, err := e.s.DeletePublicAccessBlock(e.ctx, &gen.DeletePublicAccessBlockRequest{Bucket: "bkt"})
			return err
		},
	} {
		wantInternal(t, op())
	}
	e.sabotage(t, `DROP TRIGGER no_update; ALTER TABLE buckets DROP COLUMN blocked_encryption`)
	_, err := e.s.GetBucketEncryption(e.ctx, &gen.GetBucketEncryptionRequest{Bucket: "bkt"})
	wantInternal(t, err)
}
