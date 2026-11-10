package s3

import (
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func TestBucketAbac(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	status := func() string {
		t.Helper()
		out, err := e.s.GetBucketAbac(e.ctx, &gen.GetBucketAbacRequest{Bucket: "bkt"})
		if err != nil {
			t.Fatal(err)
		}
		return out.AbacStatus.Status
	}
	// A new bucket has ABAC off, and its tags can be set as usual.
	if got := status(); got != "Disabled" {
		t.Fatal(got)
	}
	tagged := &gen.PutBucketTaggingRequest{Bucket: "bkt", Tagging: &gen.Tagging{TagSet: []gen.Tag{{Key: "team", Value: "a"}}}}
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	if _, err := e.s.PutBucketTagging(ctx, tagged); err != nil {
		t.Fatal(err)
	}
	// With ABAC on, tags control access, so the bucket tagging API can't change them.
	if _, err := e.s.PutBucketAbac(e.ctx, &gen.PutBucketAbacRequest{Bucket: "bkt", AbacStatus: &gen.AbacStatus{Status: "Enabled"}}); err != nil {
		t.Fatal(err)
	}
	if got := status(); got != "Enabled" {
		t.Fatal(got)
	}
	_, err := e.s.PutBucketTagging(ctx, tagged)
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.DeleteBucketTagging(e.ctx, &gen.DeleteBucketTaggingRequest{Bucket: "bkt"})
	wantCode(t, err, "InvalidRequest", 400)
	if _, err := e.s.GetBucketTagging(e.ctx, &gen.GetBucketTaggingRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
	// Turning it off again allows the changes.
	if _, err := e.s.PutBucketAbac(e.ctx, &gen.PutBucketAbacRequest{Bucket: "bkt", AbacStatus: &gen.AbacStatus{Status: "Disabled"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DeleteBucketTagging(e.ctx, &gen.DeleteBucketTaggingRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
}

func TestBucketAbacErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	for _, status := range []*gen.AbacStatus{nil, {}, {Status: "On"}} {
		_, err := e.s.PutBucketAbac(e.ctx, &gen.PutBucketAbacRequest{Bucket: "bkt", AbacStatus: status})
		wantCode(t, err, "MalformedXML", 400)
	}
	_, err := e.s.PutBucketAbac(e.ctx, &gen.PutBucketAbacRequest{Bucket: "missing", AbacStatus: &gen.AbacStatus{Status: "Enabled"}})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketAbac(e.ctx, &gen.GetBucketAbacRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.PutBucketTagging(e.ctx, &gen.PutBucketTaggingRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeleteBucketTagging(e.ctx, &gen.DeleteBucketTaggingRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}
