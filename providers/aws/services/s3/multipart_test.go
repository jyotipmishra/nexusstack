package s3

import (
	"crypto/md5" //nolint:gosec // Checking S3's multipart ETags.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

var (
	bigPart   = strings.Repeat("a", minPartSize)
	smallPart = "the end"
)

func (e *env) startUpload(t *testing.T, in gen.CreateMultipartUploadRequest) string {
	t.Helper()
	if in.Bucket == "" {
		in.Bucket = "bkt"
	}
	if in.Key == "" {
		in.Key = "big"
	}
	out, err := e.s.CreateMultipartUpload(e.ctx, &in)
	if err != nil {
		t.Fatal(err)
	}
	return out.UploadId
}

func (e *env) uploadPart(t *testing.T, key, id string, n int32, contents string, adjust ...func(*gen.UploadPartRequest)) *gen.UploadPartOutput {
	t.Helper()
	in := &gen.UploadPartRequest{Bucket: "bkt", Key: key, UploadId: id, PartNumber: ptr(n), Body: body(contents)}
	for _, f := range adjust {
		f(in)
	}
	out, err := e.s.UploadPart(e.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func completed(parts ...*gen.UploadPartOutput) *gen.CompletedMultipartUpload {
	c := &gen.CompletedMultipartUpload{}
	for i, p := range parts {
		c.Parts = append(c.Parts, gen.CompletedPart{PartNumber: ptr(int32(i + 1)), ETag: p.ETag})
	}
	return c
}

func expectedETag(parts ...string) string {
	h := md5.New() //nolint:gosec // See the import.
	for _, p := range parts {
		sum := md5.Sum([]byte(p)) //nolint:gosec // See the import.
		h.Write(sum[:])
	}
	return `"` + hex.EncodeToString(h.Sum(nil)) + "-" + itoa(len(parts)) + `"`
}

func TestMultipartUpload(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	created, err := e.s.CreateMultipartUpload(e.ctx, &gen.CreateMultipartUploadRequest{Bucket: "bkt", Key: "big", ContentType: "text/plain",
		Metadata: map[string]string{"m": "1"}, Tagging: "t=1", StorageClass: "STANDARD_IA"})
	if err != nil || created.ChecksumAlgorithm != "CRC64NVME" || created.ChecksumType != "FULL_OBJECT" || created.ServerSideEncryption != "AES256" || len(created.UploadId) != 52 {
		t.Fatalf("%+v %v", created, err)
	}
	id := created.UploadId
	p1 := e.uploadPart(t, "big", id, 1, bigPart)
	p2 := e.uploadPart(t, "big", id, 2, "replaced")
	p2 = e.uploadPart(t, "big", id, 2, smallPart)
	if p1.ETag != `"`+md5Hex(bigPart)+`"` || p2.ChecksumCRC64NVME != crc64Base64(smallPart) {
		t.Fatalf("%+v %+v", p1, p2)
	}

	parts, err := e.s.ListParts(e.ctx, &gen.ListPartsRequest{Bucket: "bkt", Key: "big", UploadId: id})
	if err != nil || len(parts.Parts) != 2 || *parts.Parts[1].Size != int64(len(smallPart)) || *parts.IsTruncated || parts.ChecksumAlgorithm != "CRC64NVME" ||
		parts.StorageClass != "STANDARD_IA" || parts.Initiator.ID != canonicalID(account) || parts.Parts[0].ChecksumCRC64NVME != crc64Base64(bigPart) {
		t.Fatalf("%+v %v", parts, err)
	}

	e.clock.Advance(time.Minute)
	done, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id,
		MultipartUpload: completed(p1, p2), MpuObjectSize: ptr(int64(len(bigPart) + len(smallPart))), ChecksumType: "FULL_OBJECT"})
	whole := bigPart + smallPart
	if err != nil || done.ETag != expectedETag(bigPart, smallPart) || done.ChecksumCRC64NVME != crc64Base64(whole) || done.Location != "/bkt/big" || done.Key != "big" {
		t.Fatalf("%+v %v", done, err)
	}

	out, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "big", ChecksumMode: "ENABLED"})
	if data != whole || out.ETag != done.ETag || out.ContentType != "text/plain" || out.Metadata["m"] != "1" || *out.TagCount != 1 ||
		out.StorageClass != "STANDARD_IA" || out.ChecksumCRC64NVME != done.ChecksumCRC64NVME || !out.LastModified.Equal(start.Add(time.Minute)) {
		t.Fatalf("%+v", out)
	}
	// Reads by part, and ranges that span parts.
	out, data = e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "big", PartNumber: ptr(int32(2))})
	if data != smallPart || *out.PartsCount != 2 || out.ContentRange != "bytes 5242880-5242886/5242887" {
		t.Fatalf("%q %+v", data, out)
	}
	_, data = e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "big", Range: "bytes=5242878-5242882"})
	if data != "aathe" {
		t.Fatalf("%q", data)
	}
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "big", PartNumber: ptr(int32(3))})
	wantCode(t, err, "InvalidPartNumber", 416)
	head, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "big", PartNumber: ptr(int32(1))})
	if err != nil || *head.ContentLength != minPartSize || *head.PartsCount != 2 {
		t.Fatalf("%+v %v", head, err)
	}

	list, err := e.s.ListObjectsV2(e.ctx, &gen.ListObjectsV2Request{Bucket: "bkt"})
	if err != nil || list.Contents[0].ETag != done.ETag || *list.Contents[0].Size != int64(len(whole)) {
		t.Fatalf("%+v %v", list, err)
	}
	// The upload is gone once it's complete.
	_, err = e.s.ListParts(e.ctx, &gen.ListPartsRequest{Bucket: "bkt", Key: "big", UploadId: id})
	if e := wantCode(t, err, "NoSuchUpload", 404); e.Fields["UploadId"] != id {
		t.Error(e.Fields)
	}
	_, err = e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p1, p2)})
	wantCode(t, err, "NoSuchUpload", 404)

	// A copy shares the parts. A copy with a new checksum reads across them.
	copied, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "copy", CopySource: "bkt/big"})
	if err != nil || copied.CopyObjectResult.ETag != done.ETag || copied.CopyObjectResult.ChecksumType != "FULL_OBJECT" {
		t.Fatalf("%+v %v", copied, err)
	}
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "copy", PartNumber: ptr(int32(2))}); data != smallPart {
		t.Fatal(data)
	}
	sha := sha256.Sum256([]byte(whole))
	copied, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "sha", CopySource: "bkt/big", ChecksumAlgorithm: "SHA256"})
	if err != nil || copied.CopyObjectResult.ChecksumSHA256 != base64.StdEncoding.EncodeToString(sha[:]) {
		t.Fatalf("%+v %v", copied, err)
	}

	// Overwriting or deleting the object drops its parts.
	e.put(t, e.ctx, "bkt", "big", "small now")
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "big"}); data != "small now" {
		t.Fatal(data)
	}
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "copy"}); err != nil {
		t.Fatal(err)
	}
	var parts2 int
	if err := e.s.db.QueryRow(`SELECT count(*) FROM object_parts`).Scan(&parts2); err != nil || parts2 != 2 {
		t.Fatalf("%d parts are left, want the 2 of sha's: %v", parts2, err)
	}
}

func TestCompositeChecksums(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{ChecksumAlgorithm: "sha256"})
	sum := func(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }
	p1 := e.uploadPart(t, "big", id, 1, bigPart, func(in *gen.UploadPartRequest) { in.ChecksumAlgorithm = "SHA256" })
	p2 := e.uploadPart(t, "big", id, 2, smallPart)
	if p1.ChecksumSHA256 != base64.StdEncoding.EncodeToString(sum(bigPart)) {
		t.Fatalf("%+v", p1)
	}
	composite := sha256.Sum256(append(sum(bigPart), sum(smallPart)...))
	want := base64.StdEncoding.EncodeToString(composite[:]) + "-2"

	// A part's algorithm must be the upload's.
	_, err := e.s.UploadPart(e.ctx, &gen.UploadPartRequest{Bucket: "bkt", Key: "big", UploadId: id, PartNumber: ptr(int32(3)), Body: body("x"), ChecksumAlgorithm: "CRC32"})
	wantCode(t, err, "InvalidRequest", 400)

	c := completed(p1, p2)
	c.Parts[1].ChecksumSHA256 = p1.ChecksumSHA256
	for _, in := range []gen.CompleteMultipartUploadRequest{
		{MultipartUpload: c},
		{MultipartUpload: completed(p1, p2), ChecksumType: "FULL_OBJECT"},
	} {
		in.Bucket, in.Key, in.UploadId = "bkt", "big", id
		_, err := e.s.CompleteMultipartUpload(e.ctx, &in)
		if err == nil {
			t.Fatalf("%+v completed", in)
		}
	}
	_, err = e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p1, p2), ChecksumSHA256: "wrong"})
	wantCode(t, err, "BadDigest", 400)

	c = completed(p1, p2)
	c.Parts[0].ChecksumSHA256 = p1.ChecksumSHA256
	done, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: c,
		ChecksumSHA256: want, ChecksumType: "COMPOSITE"})
	if err != nil || done.ChecksumSHA256 != want || done.ChecksumType != "COMPOSITE" {
		t.Fatalf("%+v %v", done, err)
	}
	head, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "big", ChecksumMode: "ENABLED"})
	if err != nil || head.ChecksumSHA256 != want || head.ChecksumType != "COMPOSITE" {
		t.Fatalf("%+v %v", head, err)
	}

	// A CRC can cover the whole object instead.
	id = e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "crc", ChecksumAlgorithm: "CRC32", ChecksumType: "FULL_OBJECT"})
	part := e.uploadPart(t, "crc", id, 1, "only part")
	done, err = e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "crc", UploadId: id, MultipartUpload: completed(part)})
	if err != nil || done.ChecksumCRC32 != part.ChecksumCRC32 || done.ETag != expectedETag("only part") {
		t.Fatalf("%+v %v", done, err)
	}
}

func TestMultipartChecksumChoices(t *testing.T) {
	for _, tc := range []struct {
		algorithm, checksumType, want, wantType, code string
	}{
		{"", "", "CRC64NVME", "FULL_OBJECT", ""},
		{"crc32", "", "CRC32", "COMPOSITE", ""},
		{"CRC32C", "FULL_OBJECT", "CRC32C", "FULL_OBJECT", ""},
		{"CRC64NVME", "", "CRC64NVME", "FULL_OBJECT", ""},
		{"SHA1", "COMPOSITE", "SHA1", "COMPOSITE", ""},
		{"SHA256", "FULL_OBJECT", "", "", "InvalidRequest"},
		{"CRC64NVME", "COMPOSITE", "", "", "InvalidRequest"},
		{"MD5", "", "", "", "InvalidRequest"},
		{"", "COMPOSITE", "", "", "InvalidRequest"},
		{"CRC32", "PARTIAL", "", "", "InvalidRequest"},
	} {
		algorithm, checksumType, err := multipartChecksum(tc.algorithm, tc.checksumType)
		if tc.code != "" {
			wantCode(t, err, tc.code, 400)
			continue
		}
		if err != nil || algorithm != tc.want || checksumType != tc.wantType {
			t.Errorf("%+v: %s %s %v", tc, algorithm, checksumType, err)
		}
	}
}

func TestMultipartErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{})
	p1 := e.uploadPart(t, "big", id, 1, smallPart)
	p2 := e.uploadPart(t, "big", id, 2, smallPart)
	for _, tc := range []struct {
		in     gen.UploadPartRequest
		code   string
		status int
	}{
		{gen.UploadPartRequest{UploadId: "nope"}, "NoSuchUpload", 404},
		{gen.UploadPartRequest{Key: "other"}, "NoSuchUpload", 404},
		{gen.UploadPartRequest{Bucket: "missing"}, "NoSuchBucket", 404},
		{gen.UploadPartRequest{PartNumber: ptr(int32(0))}, "InvalidArgument", 400},
		{gen.UploadPartRequest{PartNumber: ptr(int32(10001))}, "InvalidArgument", 400},
		{gen.UploadPartRequest{ContentLength: ptr(int64(5<<30 + 1))}, "EntityTooLarge", 400},
		{gen.UploadPartRequest{SSECustomerKey: "k"}, "NotImplemented", 501},
		{gen.UploadPartRequest{ChecksumCRC64NVME: "wrong"}, "BadDigest", 400},
	} {
		in := tc.in
		if in.Bucket == "" {
			in.Bucket = "bkt"
		}
		if in.Key == "" {
			in.Key = "big"
		}
		if in.UploadId == "" {
			in.UploadId = id
		}
		if in.PartNumber == nil {
			in.PartNumber = ptr(int32(3))
		}
		in.Body = body("x")
		_, err := e.s.UploadPart(e.ctx, &in)
		wantCode(t, err, tc.code, tc.status)
	}
	_, err := e.s.UploadPart(e.ctx, &gen.UploadPartRequest{Bucket: "bkt", Key: "big", UploadId: id, Body: body("x")})
	wantCode(t, err, "InvalidArgument", 400)
	if _, err := e.s.UploadPart(e.ctx, &gen.UploadPartRequest{Bucket: "bkt", Key: "big", UploadId: id, PartNumber: ptr(int32(10000)), Body: body("x")}); err != nil {
		t.Fatal(err)
	}

	tooSmall := completed(p1, p2)
	outOfOrder := completed(p1, p2)
	outOfOrder.Parts[0].PartNumber, outOfOrder.Parts[1].PartNumber = ptr(int32(2)), ptr(int32(1))
	duplicate := completed(p1, p1)
	duplicate.Parts[1].PartNumber = ptr(int32(1))
	wrongETag := completed(p1)
	wrongETag.Parts[0].ETag = `"other"`
	unknown := completed(p1)
	unknown.Parts[0].PartNumber = ptr(int32(7))
	noNumber := completed(p1)
	noNumber.Parts[0].PartNumber = nil
	for _, tc := range []struct {
		in   gen.CompleteMultipartUploadRequest
		code string
	}{
		{gen.CompleteMultipartUploadRequest{}, "InvalidRequest"},
		{gen.CompleteMultipartUploadRequest{MultipartUpload: &gen.CompletedMultipartUpload{}}, "InvalidRequest"},
		{gen.CompleteMultipartUploadRequest{MultipartUpload: tooSmall}, "EntityTooSmall"},
		{gen.CompleteMultipartUploadRequest{MultipartUpload: outOfOrder}, "InvalidPartOrder"},
		{gen.CompleteMultipartUploadRequest{MultipartUpload: duplicate}, "InvalidPartOrder"},
		{gen.CompleteMultipartUploadRequest{MultipartUpload: wrongETag}, "InvalidPart"},
		{gen.CompleteMultipartUploadRequest{MultipartUpload: unknown}, "InvalidPart"},
		{gen.CompleteMultipartUploadRequest{MultipartUpload: noNumber}, "MalformedXML"},
		{gen.CompleteMultipartUploadRequest{MultipartUpload: completed(p1), MpuObjectSize: ptr(int64(1))}, "InvalidRequest"},
		{gen.CompleteMultipartUploadRequest{MultipartUpload: completed(p1), IfNoneMatch: `"etag"`}, "NotImplemented"},
	} {
		in := tc.in
		in.Bucket, in.Key, in.UploadId = "bkt", "big", id
		_, err := e.s.CompleteMultipartUpload(e.ctx, &in)
		var e2 interface{ Error() string } = err
		if err == nil || !strings.Contains(e2.Error(), tc.code) {
			t.Errorf("%+v: %v, want %s", tc.in, err, tc.code)
		}
	}
	_, err = e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "missing", Key: "big", UploadId: id})
	wantCode(t, err, "NoSuchBucket", 404)

	// Conditional completion.
	e.put(t, e.ctx, "bkt", "big", "existing")
	_, err = e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p1), IfNoneMatch: "*"})
	wantCode(t, err, "PreconditionFailed", 412)
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p1),
		IfMatch: `"` + md5Hex("existing") + `"`}); err != nil {
		t.Fatal(err)
	}

	// Creating validates like PutObject.
	for _, in := range []gen.CreateMultipartUploadRequest{{Key: strings.Repeat("k", 1025)}, {StorageClass: "WARM"}, {ChecksumAlgorithm: "MD5"}, {Bucket: "missing"}} {
		if in.Bucket == "" {
			in.Bucket = "bkt"
		}
		if in.Key == "" {
			in.Key = "k"
		}
		if _, err := e.s.CreateMultipartUpload(e.ctx, &in); err == nil {
			t.Errorf("%+v was accepted", in)
		}
	}
}

func TestAbortMultipartUpload(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{})
	e.uploadPart(t, "big", id, 1, "x")
	later := start.Add(time.Hour)
	_, err := e.s.AbortMultipartUpload(e.ctx, &gen.AbortMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, IfMatchInitiatedTime: &later})
	wantCode(t, err, "PreconditionFailed", 412)
	if _, err := e.s.AbortMultipartUpload(e.ctx, &gen.AbortMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, IfMatchInitiatedTime: &start}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.AbortMultipartUpload(e.ctx, &gen.AbortMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id})
	wantCode(t, err, "NoSuchUpload", 404)
	_, err = e.s.AbortMultipartUpload(e.ctx, &gen.AbortMultipartUploadRequest{Bucket: "missing", Key: "big", UploadId: id})
	wantCode(t, err, "NoSuchBucket", 404)
	var left int
	if err := e.s.db.QueryRow(`SELECT count(*) FROM upload_parts`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d parts left: %v", left, err)
	}
	// A part that arrives after the upload is aborted is refused.
	id = e.startUpload(t, gen.CreateMultipartUploadRequest{})
	_, err = e.s.UploadPart(e.ctx, &gen.UploadPartRequest{Bucket: "bkt", Key: "big", UploadId: id, PartNumber: ptr(int32(1)), Body: readerFunc(func() {
		if _, err := e.s.AbortMultipartUpload(e.ctx, &gen.AbortMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id}); err != nil {
			t.Error(err)
		}
	})})
	wantCode(t, err, "NoSuchUpload", 404)
}

func TestUploadPartCopy(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.create(t, e.ctx, "eu-bkt", &gen.CreateBucketConfiguration{LocationConstraint: "eu-west-1"})
	e.put(t, e.ctx, "bkt", "src", "0123456789")
	e.put(t, as(account, "eu-west-1"), "eu-bkt", "far", bigPart)
	e.put(t, e.ctx, "bkt", "cold", "x", func(in *gen.PutObjectRequest) { in.StorageClass = "GLACIER" })
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{ChecksumAlgorithm: "SHA256"})

	first, err := e.s.UploadPartCopy(e.ctx, &gen.UploadPartCopyRequest{Bucket: "bkt", Key: "big", UploadId: id, PartNumber: ptr(int32(1)), CopySource: "eu-bkt/far"})
	if err != nil || first.CopyPartResult.ETag != `"`+md5Hex(bigPart)+`"` || first.CopyPartResult.ChecksumSHA256 == "" || !first.CopyPartResult.LastModified.Equal(start) {
		t.Fatalf("%+v %v", first, err)
	}
	second, err := e.s.UploadPartCopy(e.ctx, &gen.UploadPartCopyRequest{Bucket: "bkt", Key: "big", UploadId: id, PartNumber: ptr(int32(2)), CopySource: "/bkt/src",
		CopySourceRange: "bytes=2-5", CopySourceIfMatch: `"` + md5Hex("0123456789") + `"`})
	if err != nil || second.CopyPartResult.ETag != `"`+md5Hex("2345")+`"` {
		t.Fatalf("%+v %v", second, err)
	}
	c := &gen.CompletedMultipartUpload{Parts: []gen.CompletedPart{{PartNumber: ptr(int32(1)), ETag: first.CopyPartResult.ETag}, {PartNumber: ptr(int32(2)), ETag: second.CopyPartResult.ETag}}}
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: c}); err != nil {
		t.Fatal(err)
	}
	// A multipart source can be copied from too, across its parts.
	id = e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "again"})
	part, err := e.s.UploadPartCopy(e.ctx, &gen.UploadPartCopyRequest{Bucket: "bkt", Key: "again", UploadId: id, PartNumber: ptr(int32(1)), CopySource: "bkt/big",
		CopySourceRange: "bytes=5242878-5242881"})
	if err != nil || part.CopyPartResult.ETag != `"`+md5Hex("aa23")+`"` {
		t.Fatalf("%+v %v", part, err)
	}

	for _, tc := range []struct {
		in     gen.UploadPartCopyRequest
		code   string
		status int
	}{
		{gen.UploadPartCopyRequest{CopySourceRange: "bytes=5"}, "InvalidArgument", 400},
		{gen.UploadPartCopyRequest{CopySourceRange: "2-5"}, "InvalidArgument", 400},
		{gen.UploadPartCopyRequest{CopySourceRange: "bytes=5-2"}, "InvalidArgument", 400},
		{gen.UploadPartCopyRequest{CopySourceRange: "bytes=x-2"}, "InvalidArgument", 400},
		{gen.UploadPartCopyRequest{CopySourceRange: "bytes=-2"}, "InvalidArgument", 400},
		{gen.UploadPartCopyRequest{CopySourceRange: "bytes=5-10"}, "InvalidRange", 416},
		{gen.UploadPartCopyRequest{CopySource: "bkt"}, "InvalidArgument", 400},
		{gen.UploadPartCopyRequest{CopySource: "bkt/src?versionId=v1"}, "InvalidArgument", 400},
		{gen.UploadPartCopyRequest{CopySource: "missing/src"}, "NoSuchBucket", 404},
		{gen.UploadPartCopyRequest{CopySource: "bkt/missing"}, "NoSuchKey", 404},
		{gen.UploadPartCopyRequest{CopySource: "bkt/cold"}, "InvalidObjectState", 403},
		{gen.UploadPartCopyRequest{CopySourceIfNoneMatch: "*"}, "PreconditionFailed", 412},
		{gen.UploadPartCopyRequest{PartNumber: ptr(int32(0))}, "InvalidArgument", 400},
		{gen.UploadPartCopyRequest{UploadId: "nope"}, "NoSuchUpload", 404},
		{gen.UploadPartCopyRequest{Bucket: "missing"}, "NoSuchBucket", 404},
	} {
		in := tc.in
		if in.Bucket == "" {
			in.Bucket = "bkt"
		}
		if in.UploadId == "" {
			in.UploadId = id
		}
		if in.PartNumber == nil {
			in.PartNumber = ptr(int32(2))
		}
		if in.CopySource == "" {
			in.CopySource = "bkt/src"
		}
		in.Key = "again"
		_, err := e.s.UploadPartCopy(e.ctx, &in)
		wantCode(t, err, tc.code, tc.status)
	}

	e.sabotage(t, `UPDATE objects SET size = 5368709121 WHERE key = 'src'`)
	_, err = e.s.UploadPartCopy(e.ctx, &gen.UploadPartCopyRequest{Bucket: "bkt", Key: "again", UploadId: id, PartNumber: ptr(int32(2)), CopySource: "bkt/src"})
	wantCode(t, err, "InvalidRequest", 400)
	broken := strings.Repeat("2", 64)
	if err := os.MkdirAll(filepath.Join(e.dir, "blobs", broken[:2], broken[2:4], broken), 0o700); err != nil {
		t.Fatal(err)
	}
	e.sabotage(t, `UPDATE objects SET blob = '`+broken+`', size = 10 WHERE key = 'src'`)
	_, err = e.s.UploadPartCopy(e.ctx, &gen.UploadPartCopyRequest{Bucket: "bkt", Key: "again", UploadId: id, PartNumber: ptr(int32(2)), CopySource: "bkt/src"})
	wantInternal(t, err)
	e.sabotage(t, `UPDATE objects SET blob = '`+strings.Repeat("3", 64)+`' WHERE key = 'src'`)
	_, err = e.s.UploadPartCopy(e.ctx, &gen.UploadPartCopyRequest{Bucket: "bkt", Key: "again", UploadId: id, PartNumber: ptr(int32(2)), CopySource: "bkt/src"})
	wantInternal(t, err)
}

func TestListParts(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{})
	for n := range int32(5) {
		e.uploadPart(t, "big", id, n+1, "x")
	}
	var numbers []string
	marker := ""
	for {
		out, err := e.s.ListParts(e.ctx, &gen.ListPartsRequest{Bucket: "bkt", Key: "big", UploadId: id, MaxParts: ptr(int32(2)), PartNumberMarker: marker})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range out.Parts {
			numbers = append(numbers, itoa(int(*p.PartNumber)))
		}
		if !*out.IsTruncated {
			break
		}
		marker = out.NextPartNumberMarker
	}
	if strings.Join(numbers, ",") != "1,2,3,4,5" {
		t.Fatal(numbers)
	}
	if out, err := e.s.ListParts(e.ctx, &gen.ListPartsRequest{Bucket: "bkt", Key: "big", UploadId: id, MaxParts: ptr(int32(5000))}); err != nil || *out.MaxParts != 1000 {
		t.Fatalf("%+v %v", out, err)
	}
	for _, in := range []gen.ListPartsRequest{{MaxParts: ptr(int32(-1))}, {PartNumberMarker: "x"}, {PartNumberMarker: "-1"}} {
		in.Bucket, in.Key, in.UploadId = "bkt", "big", id
		_, err := e.s.ListParts(e.ctx, &in)
		wantCode(t, err, "InvalidArgument", 400)
	}
	_, err := e.s.ListParts(e.ctx, &gen.ListPartsRequest{Bucket: "missing", Key: "big", UploadId: id})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestListMultipartUploads(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	a1 := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "a"})
	e.clock.Advance(time.Second)
	a2 := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "a", StorageClass: "STANDARD_IA"})
	b := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "dir/b"})
	c := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "dir/c"})
	z := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "z z"})
	render := func(out *gen.ListMultipartUploadsOutput) string {
		var parts []string
		for _, u := range out.Uploads {
			parts = append(parts, u.Key+"#"+u.UploadId[:4])
		}
		for _, p := range out.CommonPrefixes {
			parts = append(parts, p.Prefix)
		}
		return strings.Join(parts, " ")
	}
	short := func(ids ...string) []string {
		for i, id := range ids {
			ids[i] = id[:4]
		}
		return ids
	}
	ids := short(a1, a2, b, c, z)

	out, err := e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "bkt"})
	if err != nil || render(out) != "a#"+ids[0]+" a#"+ids[1]+" dir/b#"+ids[2]+" dir/c#"+ids[3]+" z z#"+ids[4] || *out.IsTruncated ||
		out.Uploads[1].StorageClass != "STANDARD_IA" || out.Uploads[0].ChecksumAlgorithm != "CRC64NVME" || !out.Uploads[1].Initiated.Equal(start.Add(time.Second)) {
		t.Fatalf("%s %+v %v", render(out), out, err)
	}
	out, err = e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "bkt", Delimiter: "/", EncodingType: "url"})
	if err != nil || render(out) != "a#"+ids[0]+" a#"+ids[1]+" z+z#"+ids[4]+" dir/" {
		t.Fatalf("%s %v", render(out), err)
	}
	out, err = e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "bkt", Prefix: "dir/"})
	if err != nil || render(out) != "dir/b#"+ids[2]+" dir/c#"+ids[3] {
		t.Fatalf("%s %v", render(out), err)
	}

	// Pages of two, continuing from both markers.
	var pages []string
	key, upload := "", ""
	for {
		out, err := e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "bkt", MaxUploads: ptr(int32(2)), KeyMarker: key, UploadIdMarker: upload, Delimiter: "/"})
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, render(out))
		if !*out.IsTruncated {
			if out.NextKeyMarker != "" {
				t.Fatal("a last page has a next marker")
			}
			break
		}
		key, upload = out.NextKeyMarker, out.NextUploadIdMarker
	}
	if strings.Join(pages, " | ") != "a#"+ids[0]+" a#"+ids[1]+" | z z#"+ids[4]+" dir/" {
		t.Fatalf("pages: %q", pages)
	}
	// A key marker alone skips that key's uploads, and an unknown upload marker does too.
	for _, in := range []gen.ListMultipartUploadsRequest{{KeyMarker: "a"}, {KeyMarker: "a", UploadIdMarker: "unknown"}} {
		in.Bucket = "bkt"
		out, err := e.s.ListMultipartUploads(e.ctx, &in)
		if err != nil || !strings.HasPrefix(render(out), "dir/b") {
			t.Fatalf("%+v: %s %v", in, render(out), err)
		}
	}
	out, err = e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "bkt", KeyMarker: "dir/", Delimiter: "/"})
	if err != nil || render(out) != "z z#"+ids[4] {
		t.Fatalf("%s %v", render(out), err)
	}
	if out, err := e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "bkt", MaxUploads: ptr(int32(5000))}); err != nil || *out.MaxUploads != 1000 {
		t.Fatalf("%v", err)
	}
	for _, in := range []gen.ListMultipartUploadsRequest{{MaxUploads: ptr(int32(-1))}, {EncodingType: "x"}} {
		in.Bucket = "bkt"
		_, err := e.s.ListMultipartUploads(e.ctx, &in)
		wantCode(t, err, "InvalidArgument", 400)
	}
	_, err = e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)

	// Deleting the bucket discards its uploads.
	e.uploadPart(t, "a", a1, 1, "x")
	if _, err := e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.s.db.QueryRow(`SELECT (SELECT count(*) FROM uploads) + (SELECT count(*) FROM upload_parts)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d left: %v", left, err)
	}
}

func TestMultipartBlobsStayUntilUnused(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{})
	e.uploadPart(t, "big", id, 1, "in progress")
	e.put(t, e.ctx, "bkt", "k", "x")
	done := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "done"})
	p := e.uploadPart(t, "done", done, 1, "completed part")
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "done", UploadId: done, MultipartUpload: completed(p)}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Since(start) + 2*time.Hour)
	if _, err := e.sched.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, contents := range []string{"in progress", "completed part", "x"} {
		sum := sha256.Sum256([]byte(contents))
		f, err := e.s.blobs.Open(hex.EncodeToString(sum[:]))
		if err != nil {
			t.Fatalf("%s was collected: %v", contents, err)
		}
		_ = f.Close()
	}
}

func TestMultipartDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{})
	p := e.uploadPart(t, "big", id, 1, "x")
	done := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "done"})
	dp := e.uploadPart(t, "done", done, 1, "y")
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "done", UploadId: done, MultipartUpload: completed(dp)}); err != nil {
		t.Fatal(err)
	}

	e.sabotage(t, `CREATE TRIGGER no_parts BEFORE INSERT ON object_parts BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_upload BEFORE INSERT ON uploads BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_upload_part BEFORE INSERT ON upload_parts BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_part_delete BEFORE DELETE ON upload_parts BEGIN SELECT RAISE(ABORT, 'broken'); END;`)
	_, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p)})
	wantInternal(t, err)
	_, err = e.s.CreateMultipartUpload(e.ctx, &gen.CreateMultipartUploadRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
	_, err = e.s.UploadPart(e.ctx, &gen.UploadPartRequest{Bucket: "bkt", Key: "big", UploadId: id, PartNumber: ptr(int32(2)), Body: body("z")})
	wantInternal(t, err)
	_, err = e.s.AbortMultipartUpload(e.ctx, &gen.AbortMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id})
	wantInternal(t, err)
	// Parts that can't be read fail a read and a copy.
	e.sabotage(t, `DROP TRIGGER no_parts; UPDATE object_parts SET size = 'x'`)
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "done"})
	wantInternal(t, err)
	_, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "copy", CopySource: "bkt/done"})
	wantInternal(t, err)
	_, err = e.s.UploadPartCopy(e.ctx, &gen.UploadPartCopyRequest{Bucket: "bkt", Key: "big", UploadId: id, PartNumber: ptr(int32(2)), CopySource: "bkt/done"})
	wantInternal(t, err)
	// Unreadable settings and parts.
	e.sabotage(t, `UPDATE upload_parts SET size = 'x'`)
	_, err = e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p)})
	wantInternal(t, err)
	_, err = e.s.ListParts(e.ctx, &gen.ListPartsRequest{Bucket: "bkt", Key: "big", UploadId: id})
	wantInternal(t, err)
	e.sabotage(t, `UPDATE uploads SET settings = 'not json'`)
	_, err = e.s.ListParts(e.ctx, &gen.ListPartsRequest{Bucket: "bkt", Key: "big", UploadId: id})
	wantInternal(t, err)
	_, err = e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `UPDATE uploads SET initiated = 'x'`)
	_, err = e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "bkt"})
	wantInternal(t, err)
	// An empty bucket's uploads go with it, so failing to remove them fails the delete.
	e.sabotage(t, `DELETE FROM objects`)
	_, err = e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER no_part_delete; CREATE TRIGGER no_upload_delete BEFORE DELETE ON uploads BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err = e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE upload_parts`)
	e.sabotage(t, `DROP TABLE uploads`)
	_, err = e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "bkt"})
	wantInternal(t, err)
	_, err = e.s.UploadPart(e.ctx, &gen.UploadPartRequest{Bucket: "bkt", Key: "big", UploadId: id, PartNumber: ptr(int32(2)), Body: body("z")})
	wantInternal(t, err)
}

func TestMultipartRaces(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{})
	p := e.uploadPart(t, "big", id, 1, "x")
	// Another request aborts the upload while this one completes it.
	e.sabotage(t, `CREATE TRIGGER abort_meanwhile BEFORE INSERT ON objects BEGIN DELETE FROM uploads; END`)
	_, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p)})
	wantCode(t, err, "NoSuchUpload", 404)
	if _, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "big"}); err == nil {
		t.Fatal("the object was created anyway")
	}

	// A part whose contents can't be read fails a full-object checksum.
	id = e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "unreadable"})
	p = e.uploadPart(t, "unreadable", id, 1, "y")
	broken := strings.Repeat("4", 64)
	if err := os.MkdirAll(filepath.Join(e.dir, "blobs", broken[:2], broken[2:4], broken), 0o700); err != nil {
		t.Fatal(err)
	}
	e.sabotage(t, `UPDATE upload_parts SET blob = '`+broken+`' WHERE upload = '`+id+`'`)
	_, err = e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "unreadable", UploadId: id, MultipartUpload: completed(p)})
	wantInternal(t, err)

	// Failing to remove an upload fails the abort.
	e.sabotage(t, `CREATE TRIGGER no_upload_delete BEFORE DELETE ON uploads BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err = e.s.AbortMultipartUpload(e.ctx, &gen.AbortMultipartUploadRequest{Bucket: "bkt", Key: "unreadable", UploadId: id})
	wantInternal(t, err)
}

func TestMultipartTablesMissing(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{})
	p := e.uploadPart(t, "big", id, 1, "x")
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p)}); err != nil {
		t.Fatal(err)
	}
	other := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "other"})
	e.sabotage(t, `DROP TABLE upload_parts`)
	_, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "other", UploadId: other, MultipartUpload: completed(p)})
	wantInternal(t, err)
	_, err = e.s.ListParts(e.ctx, &gen.ListPartsRequest{Bucket: "bkt", Key: "other", UploadId: other})
	wantInternal(t, err)
	_, err = e.s.UploadPartCopy(e.ctx, &gen.UploadPartCopyRequest{Bucket: "bkt", Key: "other", UploadId: other, PartNumber: ptr(int32(1)), CopySource: "bkt/big"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE object_parts`)
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "big"})
	wantInternal(t, err)
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "new", Body: body("x")})
	wantInternal(t, err)
	e.sabotage(t, `ALTER TABLE objects RENAME TO gone`)
	_, err = e.s.UploadPartCopy(e.ctx, &gen.UploadPartCopyRequest{Bucket: "bkt", Key: "other", UploadId: other, PartNumber: ptr(int32(1)), CopySource: "bkt/big"})
	wantInternal(t, err)
}
