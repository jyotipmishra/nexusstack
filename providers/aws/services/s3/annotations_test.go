package s3

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func (e *env) annotate(t *testing.T, key, name, payload string, adjust ...func(*gen.PutObjectAnnotationRequest)) *gen.PutObjectAnnotationOutput {
	t.Helper()
	in := &gen.PutObjectAnnotationRequest{Bucket: "bkt", Key: key, AnnotationName: name, AnnotationPayload: body(payload)}
	for _, f := range adjust {
		f(in)
	}
	out, err := e.s.PutObjectAnnotation(e.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *env) annotation(t *testing.T, in gen.GetObjectAnnotationRequest) (*gen.GetObjectAnnotationOutput, string) {
	t.Helper()
	in.Bucket = "bkt"
	out, err := e.s.GetObjectAnnotation(e.ctx, &in)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(out.AnnotationPayload)
	if err != nil {
		t.Fatal(err)
	}
	_ = out.AnnotationPayload.Close()
	return out, string(data)
}

func (e *env) annotations(t *testing.T, in gen.ListObjectAnnotationsRequest) *gen.ListObjectAnnotationsOutput {
	t.Helper()
	in.Bucket = "bkt"
	out, err := e.s.ListObjectAnnotations(e.ctx, &in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func annotationNames(out *gen.ListObjectAnnotationsOutput) string {
	var names []string
	for _, a := range out.Annotations {
		names = append(names, a.AnnotationName)
	}
	return strings.Join(names, ",")
}

func TestObjectAnnotations(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	obj := e.put(t, e.ctx, "bkt", "k", "data")

	// A payload is stored with its checksum, CRC64NVME unless the request names another, and
	// takes the object's encryption.
	put := e.annotate(t, "k", "review", "approved")
	if put.AnnotationName != "review" || put.Key != "k" || put.ETag != `"`+md5Hex("approved")+`"` || put.ChecksumCRC64NVME != crc64Base64("approved") ||
		put.ChecksumType != "FULL_OBJECT" || put.ServerSideEncryption != "AES256" || put.ObjectVersionId != "" {
		t.Fatalf("%+v", put)
	}
	e.annotate(t, "k", "owner", "team-a", func(in *gen.PutObjectAnnotationRequest) { in.ChecksumAlgorithm = "SHA256"; in.ObjectIfMatch = obj.ETag })
	out, data := e.annotation(t, gen.GetObjectAnnotationRequest{Key: "k", AnnotationName: "review"})
	if data != "approved" || *out.ContentLength != 8 || out.ETag != put.ETag || out.LastModified == nil || out.ChecksumCRC64NVME != "" || out.ServerSideEncryption != "AES256" {
		t.Fatalf("%+v %q", out, data)
	}
	if out, _ := e.annotation(t, gen.GetObjectAnnotationRequest{Key: "k", AnnotationName: "owner", ChecksumMode: "ENABLED"}); out.ChecksumSHA256 == "" || out.ChecksumType != "FULL_OBJECT" {
		t.Fatalf("%+v", out)
	}
	// Writing an annotation again replaces it.
	e.annotate(t, "k", "review", "rejected")
	if _, data := e.annotation(t, gen.GetObjectAnnotationRequest{Key: "k", AnnotationName: "review"}); data != "rejected" {
		t.Fatal(data)
	}

	// Lists are in name order, can be filtered by prefix, and page by continuation token.
	e.annotate(t, "k", "owner-backup", "team-b")
	list := e.annotations(t, gen.ListObjectAnnotationsRequest{Key: "k"})
	if annotationNames(list) != "owner,owner-backup,review" || *list.AnnotationCount != 3 || list.NextContinuationToken != "" || *list.MaxAnnotationResults != 1000 {
		t.Fatalf("%+v", list)
	}
	if a := list.Annotations[2]; *a.Size != 8 || a.ETag != `"`+md5Hex("rejected")+`"` || a.ChecksumAlgorithm[0] != "CRC64NVME" || a.LastModified == nil {
		t.Fatalf("%+v", a)
	}
	list = e.annotations(t, gen.ListObjectAnnotationsRequest{Key: "k", AnnotationPrefix: "owner", MaxAnnotationResults: ptr(int32(1))})
	if annotationNames(list) != "owner" || list.NextContinuationToken == "" || list.AnnotationPrefix != "owner" {
		t.Fatalf("%+v", list)
	}
	list = e.annotations(t, gen.ListObjectAnnotationsRequest{Key: "k", AnnotationPrefix: "owner", ContinuationToken: list.NextContinuationToken})
	if annotationNames(list) != "owner-backup" || list.NextContinuationToken != "" {
		t.Fatalf("%+v", list)
	}
	// An empty page has nothing to continue from.
	if list := e.annotations(t, gen.ListObjectAnnotationsRequest{Key: "k", MaxAnnotationResults: ptr(int32(-1))}); len(list.Annotations) != 0 || list.NextContinuationToken != "" {
		t.Fatalf("%+v", list)
	}

	// Deleting an annotation is final, and deleting one that's gone succeeds.
	for range 2 {
		if _, err := e.s.DeleteObjectAnnotation(e.ctx, &gen.DeleteObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "owner-backup"}); err != nil {
			t.Fatal(err)
		}
	}
	if list := e.annotations(t, gen.ListObjectAnnotationsRequest{Key: "k"}); annotationNames(list) != "owner,review" {
		t.Fatalf("%+v", list)
	}

	// Overwriting an unversioned object replaces the version, and its annotations go with it.
	e.put(t, e.ctx, "bkt", "k", "new data")
	if list := e.annotations(t, gen.ListObjectAnnotationsRequest{Key: "k"}); len(list.Annotations) != 0 {
		t.Fatalf("%+v", list)
	}
}

func TestVersionedObjectAnnotations(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	first := e.put(t, e.ctx, "bkt", "k", "one").VersionId
	second := e.put(t, e.ctx, "bkt", "k", "two", func(in *gen.PutObjectRequest) { in.ServerSideEncryption = "aws:kms" }).VersionId

	// Each version keeps its own annotations, and the latest is the default.
	if out := e.annotate(t, "k", "note", "latest"); out.ObjectVersionId != second || out.ServerSideEncryption != "aws:kms" {
		t.Fatalf("%+v", out)
	}
	e.annotate(t, "k", "note", "first", func(in *gen.PutObjectAnnotationRequest) { in.VersionId = first })
	if out, data := e.annotation(t, gen.GetObjectAnnotationRequest{Key: "k", AnnotationName: "note", VersionId: first}); data != "first" || out.ObjectVersionId != first {
		t.Fatalf("%+v %q", out, data)
	}
	if list := e.annotations(t, gen.ListObjectAnnotationsRequest{Key: "k"}); list.ObjectVersionId != second || annotationNames(list) != "note" {
		t.Fatalf("%+v", list)
	}
	out, err := e.s.DeleteObjectAnnotation(e.ctx, &gen.DeleteObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "note", VersionId: first})
	if err != nil || out.ObjectVersionId != first {
		t.Fatalf("%+v %v", out, err)
	}
	if _, data := e.annotation(t, gen.GetObjectAnnotationRequest{Key: "k", AnnotationName: "note"}); data != "latest" {
		t.Fatal(data)
	}

	// Deleting a version removes its annotations. A delete marker has none to read.
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k", VersionId: second}); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.s.db.QueryRow(`SELECT count(*) FROM object_annotations`).Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetObjectAnnotation(e.ctx, &gen.GetObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "note"})
	wantCode(t, err, "NoSuchKey", 404)

	// An object stored without encryption reports its annotations as SSE-S3.
	e.put(t, e.ctx, "bkt", "plain", "x")
	e.sabotage(t, `UPDATE objects SET sse = '' WHERE key = 'plain'`)
	if out := e.annotate(t, "plain", "note", "x"); out.ServerSideEncryption != "AES256" {
		t.Fatalf("%+v", out)
	}
}

func TestPutObjectAnnotationErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	for _, tc := range []struct {
		name   string
		in     gen.PutObjectAnnotationRequest
		code   string
		status int
	}{
		{"name too long", gen.PutObjectAnnotationRequest{AnnotationName: strings.Repeat("n", 513)}, "AnnotationNameTooLong", 400},
		{"reserved aws prefix", gen.PutObjectAnnotationRequest{AnnotationName: "AWS-thing"}, "InvalidAnnotationName", 400},
		{"reserved s3 prefix", gen.PutObjectAnnotationRequest{AnnotationName: "s3note"}, "InvalidAnnotationName", 400},
		{"name not UTF-8", gen.PutObjectAnnotationRequest{AnnotationName: "bad\xff"}, "InvalidAnnotationName", 400},
		{"empty payload", gen.PutObjectAnnotationRequest{AnnotationPayload: body("")}, "InvalidRequest", 400},
		{"payload too large", gen.PutObjectAnnotationRequest{AnnotationPayload: body(strings.Repeat("a", maxAnnotationPayload+1))}, "EntityTooLarge", 400},
		{"payload not UTF-8", gen.PutObjectAnnotationRequest{AnnotationPayload: body("\xff\xfe")}, "UnsupportedMediaType", 415},
		{"wrong checksum", gen.PutObjectAnnotationRequest{ChecksumCRC32: "AAAAAA=="}, "BadDigest", 400},
		{"unsupported checksum", gen.PutObjectAnnotationRequest{ChecksumAlgorithm: "XXHASH64"}, "NotImplemented", 501},
		{"etag mismatch", gen.PutObjectAnnotationRequest{ObjectIfMatch: `"other"`}, "PreconditionFailed", 412},
		{"missing key", gen.PutObjectAnnotationRequest{Key: "missing"}, "NoSuchKey", 404},
		{"missing bucket", gen.PutObjectAnnotationRequest{Bucket: "missing"}, "NoSuchBucket", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if in.Bucket == "" {
				in.Bucket = "bkt"
			}
			if in.Key == "" {
				in.Key = "k"
			}
			if in.AnnotationName == "" {
				in.AnnotationName = "note"
			}
			if in.AnnotationPayload == nil {
				in.AnnotationPayload = body("payload")
			}
			_, err := e.s.PutObjectAnnotation(e.ctx, &in)
			wantCode(t, err, tc.code, tc.status)
		})
	}
	// The largest payload is accepted.
	e.annotate(t, "k", "big", strings.Repeat("a", maxAnnotationPayload))

	// An object can have 1,000 annotations. Replacing one is still allowed at the limit.
	e.sabotage(t, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 999)
		INSERT INTO object_annotations SELECT 'bkt', 'k', 'null', 'filler-' || i, 'x', 1, 'e', 'CRC64NVME', 'c', 0 FROM n`)
	_, err := e.s.PutObjectAnnotation(e.ctx, &gen.PutObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "one-more", AnnotationPayload: body("x")})
	wantCode(t, err, "AnnotationLimitExceeded", 400)
	e.annotate(t, "k", "filler-1", "replaced")

	// The object can change while the payload arrives, which the save notices.
	_, err = e.s.PutObjectAnnotation(e.ctx, &gen.PutObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "late", AnnotationPayload: deleteWhileReading{e, "k"}})
	wantCode(t, err, "NoSuchKey", 404)

	// A table that can't be read is an internal error.
	e.put(t, e.ctx, "bkt", "k", "x")
	e.sabotage(t, `DROP TABLE object_annotations`)
	_, err = e.s.PutObjectAnnotation(e.ctx, &gen.PutObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "note", AnnotationPayload: body("x")})
	wantInternal(t, err)
}

// deleteWhileReading is a payload whose object is deleted as it's read.
type deleteWhileReading struct {
	e   *env
	key string
}

func (d deleteWhileReading) Read(p []byte) (int, error) {
	if _, err := d.e.s.db.Exec(`DELETE FROM objects WHERE key = ?`, d.key); err != nil {
		return 0, err
	}
	return copy(p, "x"), io.EOF
}

func (deleteWhileReading) Close() error { return nil }

func TestObjectAnnotationReadErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	e.annotate(t, "k", "note", "payload")

	_, err := e.s.GetObjectAnnotation(e.ctx, &gen.GetObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "other"})
	wantCode(t, err, "NoSuchAnnotation", 404)
	_, err = e.s.GetObjectAnnotation(e.ctx, &gen.GetObjectAnnotationRequest{Bucket: "missing", Key: "k", AnnotationName: "note"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetObjectAnnotation(e.ctx, &gen.GetObjectAnnotationRequest{Bucket: "bkt", Key: "missing", AnnotationName: "note"})
	wantCode(t, err, "NoSuchKey", 404)
	_, err = e.s.DeleteObjectAnnotation(e.ctx, &gen.DeleteObjectAnnotationRequest{Bucket: "missing", Key: "k", AnnotationName: "note"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeleteObjectAnnotation(e.ctx, &gen.DeleteObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "note", ObjectIfMatch: `"other"`})
	wantCode(t, err, "PreconditionFailed", 412)

	for _, tc := range []struct {
		name   string
		in     gen.ListObjectAnnotationsRequest
		code   string
		status int
	}{
		{"prefix too long", gen.ListObjectAnnotationsRequest{AnnotationPrefix: strings.Repeat("p", 513)}, "InvalidPrefix", 400},
		{"prefix not UTF-8", gen.ListObjectAnnotationsRequest{AnnotationPrefix: "\xff"}, "InvalidPrefix", 400},
		{"bad token", gen.ListObjectAnnotationsRequest{ContinuationToken: "!"}, "InvalidArgument", 400},
		{"missing key", gen.ListObjectAnnotationsRequest{Key: "missing"}, "NoSuchKey", 404},
		{"missing bucket", gen.ListObjectAnnotationsRequest{Bucket: "missing"}, "NoSuchBucket", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if in.Bucket == "" {
				in.Bucket = "bkt"
			}
			if in.Key == "" {
				in.Key = "k"
			}
			_, err := e.s.ListObjectAnnotations(e.ctx, &in)
			wantCode(t, err, tc.code, tc.status)
		})
	}

	// Rows that can't be read, contents that can't be opened and a table that's gone are
	// internal errors.
	e.sabotage(t, `UPDATE object_annotations SET size = 'x'`)
	_, err = e.s.ListObjectAnnotations(e.ctx, &gen.ListObjectAnnotationsRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
	_, err = e.s.GetObjectAnnotation(e.ctx, &gen.GetObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "note"})
	wantInternal(t, err)
	e.sabotage(t, `UPDATE object_annotations SET size = 7`)
	var hash string
	if err := e.s.db.QueryRow(`SELECT blob FROM object_annotations`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(e.dir, "blobs", hash[:2])); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetObjectAnnotation(e.ctx, &gen.GetObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "note"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE object_annotations`)
	_, err = e.s.ListObjectAnnotations(e.ctx, &gen.ListObjectAnnotationsRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
	_, err = e.s.DeleteObjectAnnotation(e.ctx, &gen.DeleteObjectAnnotationRequest{Bucket: "bkt", Key: "k", AnnotationName: "note"})
	wantInternal(t, err)
	// Without the table, a version can't be removed either.
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
}
