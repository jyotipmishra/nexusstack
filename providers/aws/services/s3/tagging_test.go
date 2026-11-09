package s3

import (
	"net/http/httptest"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// tags renders a tag set as "k=v" pairs, in order.
func tags(set []gen.Tag) string {
	var parts []string
	for _, t := range set {
		parts = append(parts, t.Key+"="+t.Value)
	}
	return strings.Join(parts, " ")
}

func tagging(pairs ...string) *gen.Tagging {
	t := &gen.Tagging{TagSet: []gen.Tag{}}
	for i := 0; i < len(pairs); i += 2 {
		t.TagSet = append(t.TagSet, gen.Tag{Key: pairs[i], Value: pairs[i+1]})
	}
	return t
}

func (e *env) bucketTags(t *testing.T, bucket string) string {
	t.Helper()
	out, err := e.s.GetBucketTagging(e.ctx, &gen.GetBucketTaggingRequest{Bucket: bucket})
	if err != nil {
		t.Fatal(err)
	}
	return tags(out.TagSet)
}

func (e *env) objectTags(t *testing.T, key, version string) (string, string) {
	t.Helper()
	out, err := e.s.GetObjectTagging(e.ctx, &gen.GetObjectTaggingRequest{Bucket: "bkt", Key: key, VersionId: version})
	if err != nil {
		t.Fatal(err)
	}
	return tags(out.TagSet), out.VersionId
}

func TestBucketTagging(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.GetBucketTagging(e.ctx, &gen.GetBucketTaggingRequest{Bucket: "bkt"})
	if e := wantCode(t, err, "NoSuchTagSet", 404); e.Fields["BucketName"] != "bkt" {
		t.Fatal(e.Fields)
	}
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	if _, err := e.s.PutBucketTagging(ctx, &gen.PutBucketTaggingRequest{Bucket: "bkt", Tagging: tagging("team", "data", "env", "")}); err != nil {
		t.Fatal(err)
	}
	if got := e.bucketTags(t, "bkt"); got != "team=data env=" {
		t.Fatal(got)
	}
	// A new set replaces the old one, and an empty set is the same as none.
	if _, err := e.s.PutBucketTagging(ctx, &gen.PutBucketTaggingRequest{Bucket: "bkt", Tagging: tagging("a", "1")}); err != nil {
		t.Fatal(err)
	}
	if got := e.bucketTags(t, "bkt"); got != "a=1" {
		t.Fatal(got)
	}
	if _, err := e.s.PutBucketTagging(ctx, &gen.PutBucketTaggingRequest{Bucket: "bkt", Tagging: tagging()}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetBucketTagging(e.ctx, &gen.GetBucketTaggingRequest{Bucket: "bkt"})
	wantCode(t, err, "NoSuchTagSet", 404)

	// Tags given when the bucket is created can be read, and deleted.
	e.create(t, e.ctx, "tagged", &gen.CreateBucketConfiguration{Tags: tagging("x", "y").TagSet})
	if got := e.bucketTags(t, "tagged"); got != "x=y" {
		t.Fatal(got)
	}
	if _, err := e.s.DeleteBucketTagging(e.ctx, &gen.DeleteBucketTaggingRequest{Bucket: "tagged"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetBucketTagging(e.ctx, &gen.GetBucketTaggingRequest{Bucket: "tagged"})
	wantCode(t, err, "NoSuchTagSet", 404)
}

func TestBucketTaggingErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	_, err := e.s.PutBucketTagging(e.ctx, &gen.PutBucketTaggingRequest{Bucket: "bkt", Tagging: tagging("a", "1")})
	wantCode(t, err, "InvalidRequest", 400)
	many := tagging()
	for i := range 51 {
		many.TagSet = append(many.TagSet, gen.Tag{Key: strings.Repeat("k", i+1)})
	}
	for _, bad := range []*gen.Tagging{tagging("aws:owner", "me"), tagging("", "v"), tagging("a", "1", "a", "2"), tagging("a", strings.Repeat("v", 257)), many} {
		_, err := e.s.PutBucketTagging(ctx, &gen.PutBucketTaggingRequest{Bucket: "bkt", Tagging: bad})
		wantCode(t, err, "InvalidTag", 400)
	}
	_, err = e.s.PutBucketTagging(ctx, &gen.PutBucketTaggingRequest{Bucket: "missing", Tagging: tagging()})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketTagging(e.ctx, &gen.GetBucketTaggingRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeleteBucketTagging(e.ctx, &gen.DeleteBucketTaggingRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketTagging(as(other, "us-east-1"), &gen.GetBucketTaggingRequest{Bucket: "bkt"})
	wantCode(t, err, "AccessDenied", 403)
	// System tags can't be set when a bucket is created either.
	_, err = e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "sys", CreateBucketConfiguration: &gen.CreateBucketConfiguration{Tags: tagging("aws:x", "y").TagSet}})
	wantCode(t, err, "InvalidTag", 400)
}

func TestObjectTagging(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	// Tags sent with an upload are sorted by key, and reads count them.
	e.put(t, e.ctx, "bkt", "k", "x", func(in *gen.PutObjectRequest) { in.Tagging = "b=2&a=1" })
	if got, version := e.objectTags(t, "k", ""); got != "a=1 b=2" || version != "" {
		t.Fatal(got, version)
	}
	before, _ := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k"})
	e.clock.Advance(1e9)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	out, err := e.s.PutObjectTagging(ctx, &gen.PutObjectTaggingRequest{Bucket: "bkt", Key: "k", Tagging: tagging("z", "26", "c", "3", "m", "13")})
	if err != nil || out.VersionId != "" {
		t.Fatalf("%+v %v", out, err)
	}
	if got, _ := e.objectTags(t, "k", ""); got != "c=3 m=13 z=26" {
		t.Fatal(got)
	}
	// Changing tags changes nothing else about the object.
	after, _ := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k"})
	if *after.TagCount != 3 || !after.LastModified.Equal(*before.LastModified) || after.ETag != before.ETag {
		t.Fatalf("%+v, was %+v", after, before)
	}
	deleted, err := e.s.DeleteObjectTagging(e.ctx, &gen.DeleteObjectTaggingRequest{Bucket: "bkt", Key: "k"})
	if err != nil || deleted.VersionId != "" {
		t.Fatalf("%+v %v", deleted, err)
	}
	if got, _ := e.objectTags(t, "k", ""); got != "" {
		t.Fatal(got)
	}
	if head, _ := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k"}); head.TagCount != nil {
		t.Fatal(*head.TagCount)
	}
}

func TestVersionedObjectTagging(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	v1 := e.put(t, e.ctx, "bkt", "k", "1", func(in *gen.PutObjectRequest) { in.Tagging = "v=1" }).VersionId
	v2 := e.put(t, e.ctx, "bkt", "k", "2").VersionId
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	// Without a version ID, tagging applies to the latest version.
	out, err := e.s.PutObjectTagging(ctx, &gen.PutObjectTaggingRequest{Bucket: "bkt", Key: "k", Tagging: tagging("v", "2")})
	if err != nil || out.VersionId != v2 {
		t.Fatalf("%+v %v", out, err)
	}
	for version, want := range map[string]string{v1: "v=1", v2: "v=2", "": "v=2"} {
		if got, reported := e.objectTags(t, "k", version); got != want || reported != v2 && version != v1 || reported != v1 && version == v1 {
			t.Fatalf("%q: %q %q", version, got, reported)
		}
	}
	deleted, err := e.s.DeleteObjectTagging(e.ctx, &gen.DeleteObjectTaggingRequest{Bucket: "bkt", Key: "k", VersionId: v1})
	if err != nil || deleted.VersionId != v1 {
		t.Fatalf("%+v %v", deleted, err)
	}
	if got, _ := e.objectTags(t, "k", v1); got != "" {
		t.Fatal(got)
	}
	// Behind a delete marker the key reads as missing, and a marker has no tags.
	marker, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetObjectTagging(e.ctx, &gen.GetObjectTaggingRequest{Bucket: "bkt", Key: "k"})
	wantCode(t, err, "NoSuchKey", 404)
	_, err = e.s.PutObjectTagging(ctx, &gen.PutObjectTaggingRequest{Bucket: "bkt", Key: "k", VersionId: marker.VersionId, Tagging: tagging()})
	wantCode(t, err, "MethodNotAllowed", 405)
	_, err = e.s.DeleteObjectTagging(e.ctx, &gen.DeleteObjectTaggingRequest{Bucket: "bkt", Key: "k", VersionId: "gone"})
	wantCode(t, err, "NoSuchVersion", 404)
}

func TestObjectTaggingErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	ctx := withHeaders(e.ctx, "x-amz-checksum-crc32", "x")
	_, err := e.s.PutObjectTagging(e.ctx, &gen.PutObjectTaggingRequest{Bucket: "bkt", Key: "k", Tagging: tagging()})
	wantCode(t, err, "InvalidRequest", 400)
	many := tagging()
	for i := range 11 {
		many.TagSet = append(many.TagSet, gen.Tag{Key: strings.Repeat("k", i+1)})
	}
	_, err = e.s.PutObjectTagging(ctx, &gen.PutObjectTaggingRequest{Bucket: "bkt", Key: "k", Tagging: many})
	wantCode(t, err, "BadRequest", 400)
	_, err = e.s.PutObjectTagging(ctx, &gen.PutObjectTaggingRequest{Bucket: "bkt", Key: "k", Tagging: tagging("aws:x", "y")})
	wantCode(t, err, "InvalidTag", 400)
	// The x-amz-tagging header follows the same rules.
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body("x"), Tagging: "aws:x=y"})
	wantCode(t, err, "InvalidTag", 400)
	_, err = e.s.PutObjectTagging(ctx, &gen.PutObjectTaggingRequest{Bucket: "bkt", Key: "missing", Tagging: tagging()})
	wantCode(t, err, "NoSuchKey", 404)
	_, err = e.s.GetObjectTagging(e.ctx, &gen.GetObjectTaggingRequest{Bucket: "bkt", Key: "k", VersionId: "not/valid"})
	wantCode(t, err, "InvalidArgument", 400)
	_, err = e.s.PutObjectTagging(ctx, &gen.PutObjectTaggingRequest{Bucket: "missing", Key: "k", Tagging: tagging()})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetObjectTagging(e.ctx, &gen.GetObjectTaggingRequest{Bucket: "missing", Key: "k"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeleteObjectTagging(e.ctx, &gen.DeleteObjectTaggingRequest{Bucket: "missing", Key: "k"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestTaggingDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	e.sabotage(t, `CREATE TRIGGER no_bucket_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_object_update BEFORE UPDATE ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END;`)
	_, err := e.s.PutBucketTagging(ctx, &gen.PutBucketTaggingRequest{Bucket: "bkt", Tagging: tagging("a", "1")})
	wantInternal(t, err)
	_, err = e.s.DeleteBucketTagging(e.ctx, &gen.DeleteBucketTaggingRequest{Bucket: "bkt"})
	wantInternal(t, err)
	_, err = e.s.PutObjectTagging(ctx, &gen.PutObjectTaggingRequest{Bucket: "bkt", Key: "k", Tagging: tagging("a", "1")})
	wantInternal(t, err)
	_, err = e.s.DeleteObjectTagging(e.ctx, &gen.DeleteObjectTaggingRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER no_bucket_update; DROP TRIGGER no_object_update; UPDATE buckets SET tags = 'not json'; UPDATE objects SET size = 'x'`)
	_, err = e.s.GetBucketTagging(e.ctx, &gen.GetBucketTaggingRequest{Bucket: "bkt"})
	wantInternal(t, err)
	_, err = e.s.GetObjectTagging(e.ctx, &gen.GetObjectTaggingRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
	e.sabotage(t, `ALTER TABLE buckets DROP COLUMN tags`)
	_, err = e.s.GetBucketTagging(e.ctx, &gen.GetBucketTaggingRequest{Bucket: "bkt"})
	wantInternal(t, err)
}

func TestServeTagging(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	const body = `<Tagging xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><TagSet><Tag><Key>a</Key><Value>1</Value></Tag></TagSet></Tagging>`
	// Clients send no x-id for these, and ?tagging must win over the object operation the
	// method and path alone would imply.
	for _, target := range []string{"/bkt/k?tagging", "/bkt?tagging"} {
		r := httptest.NewRequest("PUT", target, strings.NewReader(body))
		r.Header.Set("Content-MD5", "x")
		if w := serve(e, r); w.Code != 200 {
			t.Fatalf("put %s: %d %s", target, w.Code, w.Body)
		}
		w := serve(e, httptest.NewRequest("GET", target, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), `<Tagging xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><TagSet><Tag><Key>a</Key><Value>1</Value></Tag></TagSet></Tagging>`) {
			t.Fatalf("get %s: %d %s", target, w.Code, w.Body)
		}
		if w := serve(e, httptest.NewRequest("DELETE", target, nil)); w.Code != 204 {
			t.Fatalf("delete %s: %d %s", target, w.Code, w.Body)
		}
	}
	// The object is still there: none of those requests reached the object operations.
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "k"}); data != "x" {
		t.Fatal(data)
	}
}
