package s3

import (
	"strings"
	"testing"
	"time"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func (e *env) setVersioning(t *testing.T, bucket, status string) {
	t.Helper()
	if _, err := e.s.PutBucketVersioning(e.ctx, &gen.PutBucketVersioningRequest{Bucket: bucket, VersioningConfiguration: &gen.VersioningConfiguration{Status: status}}); err != nil {
		t.Fatal(err)
	}
}

// versions renders ListObjectVersions as "key@contents-or-marker*" entries, newest first,
// with * on the latest.
func (e *env) versions(t *testing.T, in gen.ListObjectVersionsRequest) (string, *gen.ListObjectVersionsOutput) {
	t.Helper()
	if in.Bucket == "" {
		in.Bucket = "bkt"
	}
	out, err := e.s.ListObjectVersions(e.ctx, &in)
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, v := range out.Versions {
		entry := v.Key + "@" + v.VersionId
		if *v.IsLatest {
			entry += "*"
		}
		parts = append(parts, entry)
	}
	for _, m := range out.DeleteMarkers {
		entry := m.Key + "@marker"
		if *m.IsLatest {
			entry += "*"
		}
		parts = append(parts, entry)
	}
	for _, p := range out.CommonPrefixes {
		parts = append(parts, p.Prefix)
	}
	return strings.Join(parts, " "), out
}

func TestVersioning(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	got, err := e.s.GetBucketVersioning(e.ctx, &gen.GetBucketVersioningRequest{Bucket: "bkt"})
	if err != nil || got.Status != "" {
		t.Fatalf("%+v %v", got, err)
	}
	// Before versioning, objects have the null version and responses don't name it.
	if out := e.put(t, e.ctx, "bkt", "k", "v0"); out.VersionId != "" {
		t.Fatalf("%+v", out)
	}
	e.setVersioning(t, "bkt", "Enabled")
	if got, _ := e.s.GetBucketVersioning(e.ctx, &gen.GetBucketVersioningRequest{Bucket: "bkt"}); got.Status != "Enabled" {
		t.Fatalf("%+v", got)
	}

	v1 := e.put(t, e.ctx, "bkt", "k", "v1").VersionId
	e.clock.Advance(time.Second)
	v2 := e.put(t, e.ctx, "bkt", "k", "v2").VersionId
	if len(v1) != 32 || v1 == v2 {
		t.Fatalf("version IDs %q %q", v1, v2)
	}
	out, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "k"})
	if data != "v2" || out.VersionId != v2 {
		t.Fatalf("%q %+v", data, out)
	}
	for version, want := range map[string]string{v1: "v1", "null": "v0"} {
		out, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "k", VersionId: version})
		if data != want || out.VersionId != version {
			t.Fatalf("%s: %q %+v", version, data, out)
		}
	}
	head, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k", VersionId: v1})
	if err != nil || head.VersionId != v1 || *head.ContentLength != 2 {
		t.Fatalf("%+v %v", head, err)
	}
	if listing, _ := e.versions(t, gen.ListObjectVersionsRequest{}); listing != "k@"+v2+"* k@"+v1+" k@null" {
		t.Fatal(listing)
	}

	// A delete adds a marker, which hides the key but keeps its versions.
	deleted, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	if err != nil || deleted.DeleteMarker == nil || !*deleted.DeleteMarker || len(deleted.VersionId) != 32 {
		t.Fatalf("%+v %v", deleted, err)
	}
	marker := deleted.VersionId
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "k"})
	if e := wantCode(t, err, "NoSuchKey", 404); e.Headers["x-amz-delete-marker"] != "true" || e.Headers["x-amz-version-id"] != marker {
		t.Fatalf("%+v", e.Headers)
	}
	_, err = e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k", VersionId: marker})
	wantCode(t, err, "MethodNotAllowed", 405)
	if out, _ := e.s.ListObjectsV2(e.ctx, &gen.ListObjectsV2Request{Bucket: "bkt"}); len(out.Contents) != 0 {
		t.Fatalf("a deleted key is listed: %+v", out.Contents)
	}
	if listing, _ := e.versions(t, gen.ListObjectVersionsRequest{}); listing != "k@"+v2+" k@"+v1+" k@null k@marker*" {
		t.Fatal(listing)
	}
	// Writing is allowed again, and If-None-Match: * sees no object behind a marker.
	e.put(t, e.ctx, "bkt", "other", "x", func(in *gen.PutObjectRequest) { in.IfNoneMatch = "*" })

	// Deleting the marker brings the latest version back.
	deleted, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k", VersionId: marker})
	if err != nil || !*deleted.DeleteMarker || deleted.VersionId != marker {
		t.Fatalf("%+v %v", deleted, err)
	}
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "k"}); data != "v2" {
		t.Fatal(data)
	}
	// Deleting a version removes it for good. A missing one is fine.
	deleted, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k", VersionId: v2})
	if err != nil || deleted.DeleteMarker != nil || deleted.VersionId != v2 {
		t.Fatalf("%+v %v", deleted, err)
	}
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k", VersionId: v2}); err != nil {
		t.Fatal(err)
	}
	if out, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "k"}); data != "v1" || out.VersionId != v1 {
		t.Fatalf("%q %+v", data, out)
	}
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "k", VersionId: v2})
	if e := wantCode(t, err, "NoSuchVersion", 404); e.Fields["VersionId"] != v2 {
		t.Fatal(e.Fields)
	}
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "k", VersionId: "not/valid"})
	wantCode(t, err, "InvalidArgument", 400)
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k", VersionId: "not/valid"})
	wantCode(t, err, "InvalidArgument", 400)

	// Copying an older version over the key restores it, and copies report both versions.
	copied, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "k", CopySource: "bkt/k?versionId=null"})
	if err != nil || copied.CopySourceVersionId != "null" || len(copied.VersionId) != 32 {
		t.Fatalf("%+v %v", copied, err)
	}
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "k"}); data != "v0" {
		t.Fatal(data)
	}

	// Suspending versioning makes writes and deletes replace the null version.
	e.setVersioning(t, "bkt", "Suspended")
	if put := e.put(t, e.ctx, "bkt", "k", "s1"); put.VersionId != "null" {
		t.Fatalf("%+v", put)
	}
	e.put(t, e.ctx, "bkt", "k", "s2")
	listing, _ := e.versions(t, gen.ListObjectVersionsRequest{Prefix: "k"})
	if strings.Count(listing, "k@null") != 1 || !strings.HasPrefix(listing, "k@null*") || !strings.Contains(listing, "k@"+v1) {
		t.Fatal(listing)
	}
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "k", VersionId: "null"}); data != "s2" {
		t.Fatal(data)
	}
	deleted, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	if err != nil || deleted.VersionId != "null" || !*deleted.DeleteMarker {
		t.Fatalf("%+v %v", deleted, err)
	}
	listing, _ = e.versions(t, gen.ListObjectVersionsRequest{Prefix: "k"})
	if !strings.Contains(listing, "k@marker*") || strings.Contains(listing, "k@null") {
		t.Fatal(listing)
	}

	// A bucket holding only versions or markers isn't empty.
	_, err = e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "bkt"})
	wantCode(t, err, "BucketNotEmpty", 409)
}

func TestVersioningErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	for _, tc := range []struct {
		in     gen.PutBucketVersioningRequest
		code   string
		status int
	}{
		{gen.PutBucketVersioningRequest{VersioningConfiguration: &gen.VersioningConfiguration{Status: "On"}}, "MalformedXML", 400},
		{gen.PutBucketVersioningRequest{VersioningConfiguration: &gen.VersioningConfiguration{}}, "MalformedXML", 400},
		{gen.PutBucketVersioningRequest{VersioningConfiguration: &gen.VersioningConfiguration{Status: "Enabled", MFADelete: "Enabled"}}, "NotImplemented", 501},
		{gen.PutBucketVersioningRequest{VersioningConfiguration: &gen.VersioningConfiguration{Status: "Enabled"}, MFA: "serial 123456"}, "NotImplemented", 501},
		{gen.PutBucketVersioningRequest{VersioningConfiguration: &gen.VersioningConfiguration{Status: "Enabled", MFADelete: "Maybe"}}, "MalformedXML", 400},
		{gen.PutBucketVersioningRequest{Bucket: "missing", VersioningConfiguration: &gen.VersioningConfiguration{Status: "Enabled"}}, "NoSuchBucket", 404},
	} {
		if tc.in.Bucket == "" {
			tc.in.Bucket = "bkt"
		}
		_, err := e.s.PutBucketVersioning(e.ctx, &tc.in)
		wantCode(t, err, tc.code, tc.status)
	}
	if _, err := e.s.PutBucketVersioning(e.ctx, &gen.PutBucketVersioningRequest{Bucket: "bkt", VersioningConfiguration: &gen.VersioningConfiguration{Status: "Enabled", MFADelete: "Disabled"}}); err != nil {
		t.Fatal(err)
	}
	_, err := e.s.GetBucketVersioning(e.ctx, &gen.GetBucketVersioningRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)

	v1 := e.put(t, e.ctx, "bkt", "k", "x").VersionId
	marker, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	// A copy can't name a delete marker, and its latest version being one means it's gone.
	_, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "c", CopySource: "bkt/k?versionId=" + marker.VersionId})
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "c", CopySource: "bkt/k"})
	wantCode(t, err, "NoSuchKey", 404)
	_, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "c", CopySource: "bkt/k?versionId=gone"})
	wantCode(t, err, "NoSuchVersion", 404)
	if _, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "c", CopySource: "bkt/k?versionId=" + v1}); err != nil {
		t.Fatal(err)
	}
	// A conditional delete of a missing version fails, as one of a missing key does.
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k", VersionId: "gone", IfMatch: "*"})
	wantCode(t, err, "NoSuchKey", 404)

	for _, in := range []gen.ListObjectVersionsRequest{{VersionIdMarker: "v"}, {KeyMarker: "k", VersionIdMarker: "unknown"}, {EncodingType: "x"}, {MaxKeys: ptr(int32(-1))}} {
		in.Bucket = "bkt"
		_, err := e.s.ListObjectVersions(e.ctx, &in)
		wantCode(t, err, "InvalidArgument", 400)
	}
	_, err = e.s.ListObjectVersions(e.ctx, &gen.ListObjectVersionsRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestListObjectVersionsPaging(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	for _, k := range []string{"a", "a", "a", "dir/b", "dir/c", "z z"} {
		e.put(t, e.ctx, "bkt", k, k)
	}
	all, _ := e.versions(t, gen.ListObjectVersionsRequest{})
	var pages []string
	key, version := "", ""
	for {
		page, out := e.versions(t, gen.ListObjectVersionsRequest{MaxKeys: ptr(int32(2)), KeyMarker: key, VersionIdMarker: version})
		pages = append(pages, page)
		if !*out.IsTruncated {
			if out.NextKeyMarker != "" {
				t.Fatal("a last page has a next marker")
			}
			break
		}
		key, version = out.NextKeyMarker, out.NextVersionIdMarker
	}
	if strings.Join(pages, " ") != all || len(pages) != 3 {
		t.Fatalf("pages %q, want %q", pages, all)
	}
	if listing, _ := e.versions(t, gen.ListObjectVersionsRequest{Delimiter: "/", EncodingType: "url"}); !strings.HasSuffix(listing, " dir/") || !strings.Contains(listing, "z+z@") {
		t.Fatal(listing)
	}
	// A key marker alone starts after all of that key's versions, and a prefix already
	// listed isn't listed again.
	if listing, _ := e.versions(t, gen.ListObjectVersionsRequest{KeyMarker: "a"}); strings.Contains(listing, "a@") {
		t.Fatal(listing)
	}
	if listing, _ := e.versions(t, gen.ListObjectVersionsRequest{KeyMarker: "dir/", Delimiter: "/"}); strings.Contains(listing, "dir/") {
		t.Fatal(listing)
	}
	if _, out := e.versions(t, gen.ListObjectVersionsRequest{MaxKeys: ptr(int32(5000))}); *out.MaxKeys != 1000 {
		t.Fatal(*out.MaxKeys)
	}
}

func TestDeleteObjectsWithVersions(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	v1 := e.put(t, e.ctx, "bkt", "a", "1").VersionId
	e.put(t, e.ctx, "bkt", "b", "2")
	marker, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "c"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	out, err := e.s.DeleteObjects(ctx, &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{Objects: []gen.ObjectIdentifier{
		{Key: "a", VersionId: v1}, {Key: "b"}, {Key: "c", VersionId: marker.VersionId}, {Key: "d", VersionId: "bad/id"},
	}}})
	if err != nil || len(out.Deleted) != 3 || len(out.Errors) != 1 {
		t.Fatalf("%+v %v", out, err)
	}
	a, b, c := out.Deleted[0], out.Deleted[1], out.Deleted[2]
	if a.VersionId != v1 || a.DeleteMarker != nil || !*b.DeleteMarker || len(b.DeleteMarkerVersionId) != 32 || !*c.DeleteMarker ||
		c.DeleteMarkerVersionId != marker.VersionId || out.Errors[0].Code != "InvalidArgument" {
		t.Fatalf("%+v %+v %+v %+v", a, b, c, out.Errors)
	}
}

func TestVersionedMultipartUploads(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	src := e.put(t, e.ctx, "bkt", "src", "source").VersionId
	e.put(t, e.ctx, "bkt", "src", "newer")
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{})
	copied, err := e.s.UploadPartCopy(e.ctx, &gen.UploadPartCopyRequest{Bucket: "bkt", Key: "big", UploadId: id, PartNumber: ptr(int32(1)), CopySource: "bkt/src?versionId=" + src})
	if err != nil || copied.CopySourceVersionId != src || copied.CopyPartResult.ETag != `"`+md5Hex("source")+`"` {
		t.Fatalf("%+v %v", copied, err)
	}
	done, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id,
		MultipartUpload: &gen.CompletedMultipartUpload{Parts: []gen.CompletedPart{{PartNumber: ptr(int32(1)), ETag: copied.CopyPartResult.ETag}}}})
	if err != nil || len(done.VersionId) != 32 {
		t.Fatalf("%+v %v", done, err)
	}
	// Each version of a multipart object keeps its own parts.
	id = e.startUpload(t, gen.CreateMultipartUploadRequest{})
	p := e.uploadPart(t, "big", id, 1, "second")
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p)}); err != nil {
		t.Fatal(err)
	}
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "big", VersionId: done.VersionId, PartNumber: ptr(int32(1))}); data != "source" {
		t.Fatal(data)
	}
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "big"}); data != "second" {
		t.Fatal(data)
	}
}

func TestVersioningDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	v := e.put(t, e.ctx, "bkt", "k", "x").VersionId
	e.sabotage(t, `CREATE TRIGGER no_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_insert BEFORE INSERT ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END;`)
	_, err := e.s.PutBucketVersioning(e.ctx, &gen.PutBucketVersioningRequest{Bucket: "bkt", VersioningConfiguration: &gen.VersioningConfiguration{Status: "Suspended"}})
	wantInternal(t, err)
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)

	e.sabotage(t, `DROP TRIGGER no_insert; UPDATE objects SET metadata = 'not json'`)
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
	_, err = e.s.ListObjectVersions(e.ctx, &gen.ListObjectVersionsRequest{Bucket: "bkt", KeyMarker: "k", VersionIdMarker: v})
	wantInternal(t, err)
	e.sabotage(t, `UPDATE objects SET size = 'x'`)
	_, err = e.s.ListObjectVersions(e.ctx, &gen.ListObjectVersionsRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `CREATE TRIGGER no_part_delete BEFORE DELETE ON object_parts BEGIN SELECT RAISE(ABORT, 'broken'); END;
		INSERT INTO object_parts VALUES ('bkt', 'k', 'null', 1, 'b', 1, 'e', '')`)
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k", VersionId: "null"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE objects`)
	_, err = e.s.ListObjectVersions(e.ctx, &gen.ListObjectVersionsRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `ALTER TABLE buckets RENAME TO gone`)
	_, err = e.s.DeleteObjects(withHeaders(e.ctx, "Content-MD5", "x"), &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{Objects: []gen.ObjectIdentifier{{Key: "k"}}}})
	wantInternal(t, err)
}

func TestBucketDeletedDuringBatchDelete(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	// The first delete marker takes the bucket with it, as a concurrent delete could.
	e.sabotage(t, `CREATE TRIGGER gone AFTER INSERT ON objects BEGIN DELETE FROM buckets; END`)
	out, err := e.s.DeleteObjects(withHeaders(e.ctx, "Content-MD5", "x"), &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{Objects: []gen.ObjectIdentifier{{Key: "a"}, {Key: "b"}}}})
	if err != nil || len(out.Deleted) != 1 || len(out.Errors) != 1 || out.Errors[0].Code != "NoSuchBucket" {
		t.Fatalf("%+v %v", out, err)
	}
}
