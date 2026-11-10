package s3

import (
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const testKMSKey = "arn:aws:kms:us-east-1:" + account + ":key/1234abcd-12ab-34cd-56ef-1234567890ab"

func encryptWith(key string) *gen.ObjectEncryption {
	return &gen.ObjectEncryption{SSEKMS: &gen.SSEKMSEncryption{KMSKeyArn: key}}
}

func TestUpdateObjectEncryption(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	first := e.put(t, e.ctx, "bkt", "k", "one")
	e.put(t, e.ctx, "bkt", "k", "two")
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	before, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k", VersionId: first.VersionId})
	if err != nil {
		t.Fatal(err)
	}

	// An SSE-S3 version moves to SSE-KMS, keeping its ETag and modification time.
	if _, err := e.s.UpdateObjectEncryption(ctx, &gen.UpdateObjectEncryptionRequest{Bucket: "bkt", Key: "k", VersionId: first.VersionId,
		ObjectEncryption: encryptWith(testKMSKey)}); err != nil {
		t.Fatal(err)
	}
	after, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k", VersionId: first.VersionId})
	if err != nil {
		t.Fatal(err)
	}
	if after.ServerSideEncryption != "aws:kms" || after.SSEKMSKeyId != testKMSKey || after.ETag != before.ETag || !after.LastModified.Equal(*before.LastModified) {
		t.Fatalf("%+v", after)
	}
	// The latest version is untouched, and it can change keys again once it uses KMS.
	latest, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k"})
	if err != nil || latest.ServerSideEncryption != "AES256" {
		t.Fatalf("%+v %v", latest, err)
	}
	rotated := testKMSKey[:len(testKMSKey)-1] + "c"
	if _, err := e.s.UpdateObjectEncryption(ctx, &gen.UpdateObjectEncryptionRequest{Bucket: "bkt", Key: "k", VersionId: first.VersionId,
		ObjectEncryption: encryptWith(rotated)}); err != nil {
		t.Fatal(err)
	}
	if out, _ := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k", VersionId: first.VersionId}); out.SSEKMSKeyId != rotated {
		t.Fatalf("%+v", out)
	}
}

func TestUpdateObjectEncryptionErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	e.put(t, e.ctx, "bkt", "dual", "x", func(in *gen.PutObjectRequest) { in.ServerSideEncryption = "aws:kms:dsse" })
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	for _, tc := range []struct {
		name   string
		ctx    bool
		in     gen.UpdateObjectEncryptionRequest
		code   string
		status int
	}{
		{"no checksum", false, gen.UpdateObjectEncryptionRequest{}, "InvalidRequest", 400},
		{"no encryption", true, gen.UpdateObjectEncryptionRequest{ObjectEncryption: &gen.ObjectEncryption{}}, "MalformedXML", 400},
		{"not an ARN", true, gen.UpdateObjectEncryptionRequest{ObjectEncryption: encryptWith("alias/mine")}, "InvalidRequest", 400},
		{"another account's key", true, gen.UpdateObjectEncryptionRequest{ObjectEncryption: encryptWith("arn:aws:kms:us-east-1:999999999999:key/abc")}, "AccessDenied", 403},
		{"dual-layer source", true, gen.UpdateObjectEncryptionRequest{Key: "dual"}, "InvalidRequest", 400},
		{"missing key", true, gen.UpdateObjectEncryptionRequest{Key: "missing"}, "NoSuchKey", 404},
		{"missing bucket", true, gen.UpdateObjectEncryptionRequest{Bucket: "missing"}, "NoSuchBucket", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if in.Bucket == "" {
				in.Bucket = "bkt"
			}
			if in.Key == "" {
				in.Key = "k"
			}
			if in.ObjectEncryption == nil {
				in.ObjectEncryption = encryptWith(testKMSKey)
			}
			c := e.ctx
			if tc.ctx {
				c = ctx
			}
			_, err := e.s.UpdateObjectEncryption(c, &in)
			wantCode(t, err, tc.code, tc.status)
		})
	}
}
