package s3

import (
	"context"
	"crypto/md5" //nolint:gosec // S3 ETags are MD5s.
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/blob"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func body(s string) io.ReadCloser { return io.NopCloser(strings.NewReader(s)) }

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s)) //nolint:gosec // See the import.
	return hex.EncodeToString(sum[:])
}

// put stores an object, letting a test adjust the request first.
func (e *env) put(t *testing.T, ctx context.Context, bucket, key, contents string, adjust ...func(*gen.PutObjectRequest)) *gen.PutObjectOutput {
	t.Helper()
	in := &gen.PutObjectRequest{Bucket: bucket, Key: key, Body: body(contents)}
	for _, f := range adjust {
		f(in)
	}
	out, err := e.s.PutObject(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *env) get(t *testing.T, in *gen.GetObjectRequest) (*gen.GetObjectOutput, string) {
	t.Helper()
	out, err := e.s.GetObject(e.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Body.Close(); err != nil {
		t.Fatal(err)
	}
	return out, string(data)
}

// withHeaders returns a context carrying request headers, as ServeHTTP passes them.
func withHeaders(ctx context.Context, pairs ...string) context.Context {
	h := http.Header{}
	for i := 0; i < len(pairs); i += 2 {
		h.Set(pairs[i], pairs[i+1])
	}
	return context.WithValue(ctx, headersKey{}, h)
}

// crc64NVMEBitwise is an independent, bit-at-a-time CRC-64/NVME, to check the table.
func crc64NVMEBitwise(data []byte) uint64 {
	crc := ^uint64(0)
	for _, b := range data {
		crc ^= uint64(b)
		for range 8 {
			if crc&1 == 1 {
				crc = crc>>1 ^ 0x9a6c9329ac4bc9b5
			} else {
				crc >>= 1
			}
		}
	}
	return ^crc
}

func crc64Base64(data string) string {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], crc64NVMEBitwise([]byte(data)))
	return base64.StdEncoding.EncodeToString(b[:])
}

func TestCRC64NVME(t *testing.T) {
	// The check value from the CRC-64/NVME specification.
	if got := crc64NVMEBitwise([]byte("123456789")); got != 0xae8b14860a799888 {
		t.Fatalf("check value %x", got)
	}
	h := checksums["CRC64NVME"]()
	h.Write([]byte("hello world"))
	if encodeSum(h) != crc64Base64("hello world") {
		t.Fatal("the table disagrees with the bitwise CRC")
	}
}

func TestPutAndGetObject(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "photos", nil)
	put := e.put(t, e.ctx, "photos", "cat.jpg", "meow", func(in *gen.PutObjectRequest) {
		in.ContentType, in.CacheControl, in.ContentDisposition, in.ContentLanguage = "image/jpeg", "max-age=60", "inline", "en"
		in.ContentEncoding, in.Expires, in.WebsiteRedirectLocation = "gzip", "Thu, 01 Jan 2026 00:00:00 GMT", "/dog.jpg"
		in.Metadata, in.Tagging = map[string]string{"color": "black"}, "a=1&b=2"
	})
	if put.ETag != `"`+md5Hex("meow")+`"` || put.ServerSideEncryption != "AES256" || put.ChecksumCRC64NVME != crc64Base64("meow") || put.ChecksumType != "FULL_OBJECT" {
		t.Fatalf("%+v", put)
	}

	out, data := e.get(t, &gen.GetObjectRequest{Bucket: "photos", Key: "cat.jpg"})
	if data != "meow" || *out.ContentLength != 4 || out.ContentType != "image/jpeg" || out.ETag != put.ETag || out.AcceptRanges != "bytes" ||
		out.CacheControl != "max-age=60" || out.ContentDisposition != "inline" || out.ContentLanguage != "en" || out.ContentEncoding != "gzip" ||
		out.Expires != "Thu, 01 Jan 2026 00:00:00 GMT" || out.WebsiteRedirectLocation != "/dog.jpg" || out.Metadata["color"] != "black" ||
		*out.TagCount != 2 || !out.LastModified.Equal(start) || out.ServerSideEncryption != "AES256" || out.StorageClass != "" ||
		out.ContentRange != "" || out.ChecksumCRC64NVME != "" || out.PartsCount != nil {
		t.Fatalf("%+v", out)
	}
	// A checksum is reported only when asked for.
	out, _ = e.get(t, &gen.GetObjectRequest{Bucket: "photos", Key: "cat.jpg", ChecksumMode: "ENABLED"})
	if out.ChecksumCRC64NVME != put.ChecksumCRC64NVME || out.ChecksumType != "FULL_OBJECT" {
		t.Fatalf("%+v", out)
	}

	// Overwriting replaces everything, and an object without a type gets S3's default.
	e.clock.Advance(time.Minute)
	e.put(t, e.ctx, "photos", "cat.jpg", "purr", func(in *gen.PutObjectRequest) { in.StorageClass = "STANDARD_IA" })
	out, data = e.get(t, &gen.GetObjectRequest{Bucket: "photos", Key: "cat.jpg", VersionId: "null"})
	if data != "purr" || out.ContentType != "binary/octet-stream" || len(out.Metadata) != 0 || out.TagCount != nil || out.StorageClass != "STANDARD_IA" ||
		out.CacheControl != "" || !out.LastModified.Equal(start.Add(time.Minute)) {
		t.Fatalf("%+v", out)
	}

	head, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "photos", Key: "cat.jpg", ChecksumMode: "enabled"})
	if err != nil || *head.ContentLength != 4 || head.ETag != `"`+md5Hex("purr")+`"` || head.StorageClass != "STANDARD_IA" || head.ChecksumCRC64NVME != crc64Base64("purr") {
		t.Fatalf("%+v %v", head, err)
	}

	// An empty object.
	e.put(t, e.ctx, "photos", "empty", "", func(in *gen.PutObjectRequest) { in.Body = nil })
	out, data = e.get(t, &gen.GetObjectRequest{Bucket: "photos", Key: "empty"})
	if data != "" || *out.ContentLength != 0 || out.ETag != `"`+md5Hex("")+`"` {
		t.Fatalf("%+v", out)
	}

	// KMS settings are kept and reported.
	kms := e.put(t, e.ctx, "photos", "secret", "x", func(in *gen.PutObjectRequest) { in.ServerSideEncryption, in.SSEKMSKeyId = "aws:kms", "alias/mine" })
	head, err = e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "photos", Key: "secret"})
	if err != nil || kms.SSEKMSKeyId != "alias/mine" || head.ServerSideEncryption != "aws:kms" || head.SSEKMSKeyId != "alias/mine" {
		t.Fatalf("%+v %+v %v", kms, head, err)
	}
}

func TestReadErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "photos", nil)
	e.create(t, e.ctx, "eu-photos", &gen.CreateBucketConfiguration{LocationConstraint: "eu-west-1"})
	e.put(t, e.ctx, "photos", "cat", "meow")

	_, err := e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "photos", Key: "dog"})
	if e := wantCode(t, err, "NoSuchKey", 404); e.Fields["Key"] != "dog" {
		t.Error(e.Fields)
	}
	_, err = e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "photos", Key: "dog"})
	wantCode(t, err, "NoSuchKey", 404)
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "missing", Key: "cat"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "eu-photos", Key: "cat"})
	wantCode(t, err, "PermanentRedirect", 301)
	_, err = e.s.GetObject(as(other, "us-east-1"), &gen.GetObjectRequest{Bucket: "photos", Key: "cat"})
	wantCode(t, err, "AccessDenied", 403)
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "photos", Key: "cat", VersionId: "3HL4kqtJlcpXroDTDmJ"})
	wantCode(t, err, "InvalidArgument", 400)
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "photos", Key: "cat", SSECustomerAlgorithm: "AES256"})
	wantCode(t, err, "NotImplemented", 501)
	_, err = e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "photos", Key: "cat", SSECustomerKey: "k"})
	wantCode(t, err, "NotImplemented", 501)

	// Archived objects can be described but not read.
	e.put(t, e.ctx, "photos", "old", "x", func(in *gen.PutObjectRequest) { in.StorageClass = "GLACIER" })
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "photos", Key: "old"})
	wantCode(t, err, "InvalidObjectState", 403)
	if head, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "photos", Key: "old"}); err != nil || head.StorageClass != "GLACIER" {
		t.Fatalf("%+v %v", head, err)
	}

	// A missing blob is an internal error, not a missing key.
	e.sabotage(t, `UPDATE objects SET blob = '`+strings.Repeat("0", 64)+`' WHERE key = 'cat'`)
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "photos", Key: "cat"})
	wantInternal(t, err)
}

func TestRanges(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "digits", "0123456789")
	for _, tc := range []struct {
		header, body, contentRange string
	}{
		{"bytes=0-3", "0123", "bytes 0-3/10"},
		{"bytes=7-", "789", "bytes 7-9/10"},
		{"bytes=-3", "789", "bytes 7-9/10"},
		{"bytes=-30", "0123456789", "bytes 0-9/10"},
		{"bytes=5-100", "56789", "bytes 5-9/10"},
		{"bytes=9-9", "9", "bytes 9-9/10"},
		// Ranges S3 can't use are ignored, and the whole object is returned.
		{"bytes=0-1,4-5", "0123456789", ""},
		{"items=0-3", "0123456789", ""},
		{"bytes=3", "0123456789", ""},
		{"bytes=x-3", "0123456789", ""},
		{"bytes=-1-3", "0123456789", ""},
		{"bytes=-x", "0123456789", ""},
		{"bytes=5-2", "0123456789", ""},
		{"bytes=5-x", "0123456789", ""},
		{"", "0123456789", ""},
	} {
		out, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "digits", Range: tc.header, ChecksumMode: "ENABLED"})
		if data != tc.body || out.ContentRange != tc.contentRange || *out.ContentLength != int64(len(tc.body)) {
			t.Errorf("%q: %q %q %d", tc.header, data, out.ContentRange, *out.ContentLength)
		}
		// A checksum covers the whole object, so only a whole read reports it.
		if (out.ChecksumCRC64NVME != "") != (tc.contentRange == "") {
			t.Errorf("%q: checksum %q", tc.header, out.ChecksumCRC64NVME)
		}
	}
	for _, header := range []string{"bytes=10-", "bytes=10-20", "bytes=-0"} {
		_, err := e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "digits", Range: header})
		if e := wantCode(t, err, "InvalidRange", 416); e.Fields["ActualObjectSize"] != int64(10) || e.Fields["RangeRequested"] != header {
			t.Errorf("%s: %v", header, e.Fields)
		}
	}
	head, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "digits", Range: "bytes=2-4"})
	if err != nil || *head.ContentLength != 3 || head.ContentRange != "bytes 2-4/10" {
		t.Fatalf("%+v %v", head, err)
	}

	// An object uploaded in one go is a single part.
	out, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "digits", PartNumber: ptr(int32(1))})
	if data != "0123456789" || out.ContentRange != "bytes 0-9/10" || *out.PartsCount != 1 {
		t.Fatalf("%+v", out)
	}
	head, err = e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "digits", PartNumber: ptr(int32(1))})
	if err != nil || *head.PartsCount != 1 {
		t.Fatalf("%+v %v", head, err)
	}
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "digits", PartNumber: ptr(int32(2))})
	wantCode(t, err, "InvalidPartNumber", 416)
	for _, n := range []int32{0, 10001} {
		_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "digits", PartNumber: ptr(n)})
		wantCode(t, err, "InvalidArgument", 400)
	}
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "digits", PartNumber: ptr(int32(10000))})
	wantCode(t, err, "InvalidPartNumber", 416)
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "digits", PartNumber: ptr(int32(1)), Range: "bytes=0-1"})
	wantCode(t, err, "InvalidRequest", 400)

	// Nothing in an empty object can be asked for.
	e.put(t, e.ctx, "bkt", "empty", "")
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "empty", Range: "bytes=0-"})
	wantCode(t, err, "InvalidRange", 416)
	out, data = e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "empty", PartNumber: ptr(int32(1))})
	if data != "" || out.ContentRange != "" {
		t.Fatalf("%+v", out)
	}
}

func TestReadConditions(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	etag := md5Hex("x")
	e.put(t, e.ctx, "bkt", "k", "x")
	before, at, after := start.Add(-time.Hour), start, start.Add(time.Hour)
	for _, tc := range []struct {
		name string
		c    readConditions
		want string
	}{
		{"none", readConditions{}, ""},
		{"if-match", readConditions{ifMatch: `"` + etag + `"`}, ""},
		{"if-match list", readConditions{ifMatch: `"other", W/"` + etag + `"`}, ""},
		{"if-match any", readConditions{ifMatch: "*"}, ""},
		{"if-match fails", readConditions{ifMatch: `"other"`}, "PreconditionFailed"},
		{"unmodified since later", readConditions{ifUnmodifiedSince: &after}, ""},
		{"unmodified since then", readConditions{ifUnmodifiedSince: &at}, ""},
		{"unmodified since earlier", readConditions{ifUnmodifiedSince: &before}, "PreconditionFailed"},
		// If-Match wins over If-Unmodified-Since.
		{"if-match and unmodified", readConditions{ifMatch: etag, ifUnmodifiedSince: &before}, ""},
		{"if-none-match", readConditions{ifNoneMatch: `"other"`}, ""},
		{"if-none-match fails", readConditions{ifNoneMatch: `"` + etag + `"`}, "NotModified"},
		{"modified since earlier", readConditions{ifModifiedSince: &before}, ""},
		{"modified since then", readConditions{ifModifiedSince: &at}, "NotModified"},
		{"modified since later", readConditions{ifModifiedSince: &after}, "NotModified"},
		// If-None-Match wins over If-Modified-Since.
		{"if-none-match and modified", readConditions{ifNoneMatch: `"other"`, ifModifiedSince: &after}, ""},
	} {
		_, err := e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "k", IfMatch: tc.c.ifMatch, IfNoneMatch: tc.c.ifNoneMatch,
			IfModifiedSince: tc.c.ifModifiedSince, IfUnmodifiedSince: tc.c.ifUnmodifiedSince})
		_, headErr := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k", IfMatch: tc.c.ifMatch, IfNoneMatch: tc.c.ifNoneMatch,
			IfModifiedSince: tc.c.ifModifiedSince, IfUnmodifiedSince: tc.c.ifUnmodifiedSince})
		switch tc.want {
		case "":
			if err != nil || headErr != nil {
				t.Errorf("%s: %v %v", tc.name, err, headErr)
			}
		case "NotModified":
			wantCode(t, err, tc.want, 304)
			wantCode(t, headErr, tc.want, 304)
		default:
			wantCode(t, err, tc.want, 412)
			wantCode(t, headErr, tc.want, 412)
		}
	}
}

func TestResponseOverrides(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x", func(in *gen.PutObjectRequest) { in.ContentType = "text/plain" })
	expires := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	out, _ := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "k", ResponseContentType: "application/json", ResponseCacheControl: "no-cache",
		ResponseContentDisposition: "attachment", ResponseContentEncoding: "br", ResponseContentLanguage: "fr", ResponseExpires: &expires})
	if out.ContentType != "application/json" || out.CacheControl != "no-cache" || out.ContentDisposition != "attachment" || out.ContentEncoding != "br" ||
		out.ContentLanguage != "fr" || out.Expires != "Sat, 02 Jan 2027 03:04:05 GMT" {
		t.Fatalf("%+v", out)
	}
	head, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k", ResponseContentType: "text/csv", ResponseExpires: &expires})
	if err != nil || head.ContentType != "text/csv" || head.Expires != "Sat, 02 Jan 2027 03:04:05 GMT" {
		t.Fatalf("%+v %v", head, err)
	}
}

func TestPutObjectChecksums(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	crc := func(table *crc32.Table) string {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], crc32.Checksum([]byte("data"), table))
		return base64.StdEncoding.EncodeToString(b[:])
	}
	sha := sha256.Sum256([]byte("data"))
	md5sum := md5.Sum([]byte("data")) //nolint:gosec // See the import.
	shaB64, md5B64 := base64.StdEncoding.EncodeToString(sha[:]), base64.StdEncoding.EncodeToString(md5sum[:])
	for algorithm, set := range map[string]func(*gen.PutObjectRequest, string){
		"CRC32":     func(in *gen.PutObjectRequest, v string) { in.ChecksumCRC32 = v },
		"CRC32C":    func(in *gen.PutObjectRequest, v string) { in.ChecksumCRC32C = v },
		"CRC64NVME": func(in *gen.PutObjectRequest, v string) { in.ChecksumCRC64NVME = v },
		"SHA256":    func(in *gen.PutObjectRequest, v string) { in.ChecksumSHA256 = v },
		"SHA1":      func(in *gen.PutObjectRequest, v string) { in.ChecksumSHA1 = v },
		"MD5":       func(in *gen.PutObjectRequest, v string) { in.ChecksumMD5 = v },
		"SHA512":    func(in *gen.PutObjectRequest, v string) { in.ChecksumSHA512 = v },
	} {
		// Declaring only the algorithm has it computed.
		out := e.put(t, e.ctx, "bkt", "k", "data", func(in *gen.PutObjectRequest) { in.ChecksumAlgorithm = strings.ToLower(algorithm) })
		value := out.ChecksumCRC32 + out.ChecksumCRC32C + out.ChecksumCRC64NVME + out.ChecksumSHA256 + out.ChecksumSHA1 + out.ChecksumMD5 + out.ChecksumSHA512
		if value == "" {
			t.Fatalf("%s: no checksum in %+v", algorithm, out)
		}
		// Sending the right value works, and a wrong one is refused.
		e.put(t, e.ctx, "bkt", "k", "data", func(in *gen.PutObjectRequest) { set(in, value); in.ChecksumAlgorithm = algorithm })
		in := &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body("tampered")}
		set(in, value)
		_, err := e.s.PutObject(e.ctx, in)
		if e := wantCode(t, err, "BadDigest", 400); !strings.Contains(e.Message, algorithm) {
			t.Errorf("%s: %s", algorithm, e.Message)
		}
	}
	// Computed values match independent implementations.
	for algorithm, want := range map[string]string{
		"CRC32":  crc(crc32.IEEETable),
		"CRC32C": crc(crc32.MakeTable(crc32.Castagnoli)),
		"SHA256": shaB64,
	} {
		in := &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body("data"), ChecksumAlgorithm: algorithm}
		out, err := e.s.PutObject(e.ctx, in)
		if err != nil || out.ChecksumCRC32+out.ChecksumCRC32C+out.ChecksumSHA256 != want {
			t.Errorf("%s: %+v %v", algorithm, out, err)
		}
	}

	if _, err := e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body("data"), ContentMD5: md5B64}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		in   gen.PutObjectRequest
		code string
	}{
		{gen.PutObjectRequest{ContentMD5: md5B64, Body: body("other")}, "BadDigest"},
		{gen.PutObjectRequest{ContentMD5: "not base64!"}, "InvalidDigest"},
		{gen.PutObjectRequest{ContentMD5: base64.StdEncoding.EncodeToString([]byte("short"))}, "InvalidDigest"},
		{gen.PutObjectRequest{ChecksumCRC32: "a", ChecksumSHA1: "b"}, "InvalidRequest"},
		{gen.PutObjectRequest{ChecksumAlgorithm: "ADLER32"}, "InvalidRequest"},
		{gen.PutObjectRequest{ChecksumAlgorithm: "SHA1", ChecksumCRC32: "a"}, "InvalidRequest"},
	} {
		tc.in.Bucket, tc.in.Key = "bkt", "k"
		if tc.in.Body == nil {
			tc.in.Body = body("data")
		}
		_, err := e.s.PutObject(e.ctx, &tc.in)
		wantCode(t, err, tc.code, 400)
	}
	for _, in := range []gen.PutObjectRequest{{ChecksumAlgorithm: "XXHASH64"}, {ChecksumXXHASH3: "a"}, {ChecksumXXHASH128: "a"}} {
		in.Bucket, in.Key, in.Body = "bkt", "k", body("data")
		_, err := e.s.PutObject(e.ctx, &in)
		wantCode(t, err, "NotImplemented", 501)
	}
}

// chunked encodes a body as aws-chunked, with the given chunk extension and trailer.
func chunked(ext string, trailer string, chunks ...string) string {
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString(strings.ToUpper(hexLen(len(c))) + ext + "\r\n" + c + "\r\n")
	}
	b.WriteString("0" + ext + "\r\n" + trailer + "\r\n")
	return b.String()
}

func hexLen(n int) string {
	return strings.TrimLeft(hex.EncodeToString([]byte{byte(n >> 8), byte(n)}), "0")
}

func TestChunkedUploads(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	sha := sha256.Sum256([]byte("hello world"))
	value := base64.StdEncoding.EncodeToString(sha[:])

	// Unsigned chunks with the checksum in the trailer, as SDKs send over HTTPS.
	ctx := withHeaders(e.ctx, "X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER", "X-Amz-Trailer", "x-amz-checksum-sha256", "X-Amz-Decoded-Content-Length", "11")
	out := e.put(t, ctx, "bkt", "trailer", chunked("", "x-amz-checksum-sha256:"+value+"\r\n", "hello ", "world"), func(in *gen.PutObjectRequest) {
		in.ContentEncoding, in.ChecksumAlgorithm = "aws-chunked", "SHA256"
	})
	got, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "trailer"})
	if data != "hello world" || out.ChecksumSHA256 != value || got.ContentEncoding != "" {
		t.Fatalf("%q %+v %+v", data, out, got)
	}
	// Signed chunks carry their signature as an extension. The real encoding survives.
	ctx = withHeaders(e.ctx, "X-Amz-Content-Sha256", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD")
	e.put(t, ctx, "bkt", "signed", chunked(";chunk-signature="+strings.Repeat("a", 64), "", "hello", " world"), func(in *gen.PutObjectRequest) {
		in.ContentEncoding = "aws-chunked, gzip"
	})
	got, data = e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "signed"})
	if data != "hello world" || got.ContentEncoding != "gzip" {
		t.Fatalf("%q %+v", data, got)
	}

	for name, tc := range map[string]struct {
		headers []string
		body    string
		code    string
	}{
		"decoded length": {[]string{"X-Amz-Decoded-Content-Length", "12"}, chunked("", "", "hello world"), "IncompleteBody"},
		"bad checksum": {[]string{"X-Amz-Trailer", "x-amz-checksum-sha256"},
			chunked("", "x-amz-checksum-sha256:"+base64.StdEncoding.EncodeToString(make([]byte, 32))+"\r\n", "hello world"), "BadDigest"},
		"missing trailer":   {[]string{"X-Amz-Trailer", "x-amz-checksum-sha256"}, chunked("", "", "hello world"), "InvalidRequest"},
		"unknown trailer":   {[]string{"X-Amz-Trailer", "x-amz-checksum-adler"}, chunked("", "", "x"), "InvalidRequest"},
		"not a checksum":    {[]string{"X-Amz-Trailer", "x-amz-meta-a"}, chunked("", "", "x"), "InvalidRequest"},
		"bad size":          {nil, "zz\r\nhello\r\n0\r\n\r\n", "InvalidRequest"},
		"negative size":     {nil, "-5\r\nhello\r\n0\r\n\r\n", "InvalidRequest"},
		"missing CRLF":      {nil, "5\nhello\r\n0\r\n\r\n", "InvalidRequest"},
		"no chunk end":      {nil, "5\r\nhelloX\r\n0\r\n\r\n", "InvalidRequest"},
		"truncated data":    {nil, "5\r\nhel", "IncompleteBody"},
		"truncated header":  {nil, "5", "IncompleteBody"},
		"truncated trailer": {nil, "5\r\nhello\r\n0\r\nx-amz-checksum-crc32:AAAAAA==\r\n", "IncompleteBody"},
		"bad trailer line":  {nil, "5\r\nhello\r\n0\r\nnot a header\r\n\r\n", "InvalidRequest"},
		"long line":         {nil, strings.Repeat("1", maxChunkLine+1), "InvalidRequest"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := withHeaders(e.ctx, append([]string{"X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER"}, tc.headers...)...)
			_, err := e.s.PutObject(ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "bad", Body: body(tc.body), ContentEncoding: "aws-chunked"})
			wantCode(t, err, tc.code, 400)
		})
	}
	if _, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "bad"}); err == nil {
		t.Fatal("a rejected upload was stored")
	}
	if got := withoutChunked("aws-chunked"); got != "" {
		t.Errorf("withoutChunked = %q", got)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestUploadReadErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: io.NopCloser(failingReader{})})
	wantInternal(t, err)
	// A body over the limit is refused as S3 refuses it.
	tooLarge := http.MaxBytesReader(nil, body("12345"), 2)
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: tooLarge})
	wantCode(t, err, "EntityTooLarge", 400)
	// A body that fails its signature's hash keeps that error.
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: io.NopCloser(io.MultiReader(strings.NewReader("x"), errorReader{s3Error("XAmzContentSHA256Mismatch", 400, "m")}))})
	wantCode(t, err, "XAmzContentSHA256Mismatch", 400)
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

func TestPutObjectValidation(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	if _, err := e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "writer", ObjectOwnership: "ObjectWriter"}); err != nil {
		t.Fatal(err)
	}
	e.create(t, e.ctx, "eu-bkt", &gen.CreateBucketConfiguration{LocationConstraint: "eu-west-1"})
	tags := make([]string, 11)
	for i := range tags {
		tags[i] = string(rune('a'+i)) + "=v"
	}
	until := start.Add(time.Hour)
	for _, tc := range []struct {
		name   string
		in     gen.PutObjectRequest
		code   string
		status int
	}{
		{"missing bucket", gen.PutObjectRequest{Bucket: "missing"}, "NoSuchBucket", 404},
		{"other region", gen.PutObjectRequest{Bucket: "eu-bkt"}, "PermanentRedirect", 301},
		{"long key", gen.PutObjectRequest{Key: strings.Repeat("k", 1025)}, "KeyTooLongError", 400},
		{"storage class", gen.PutObjectRequest{StorageClass: "EXPRESS_ONEZONE"}, "InvalidStorageClass", 400},
		{"acl", gen.PutObjectRequest{Bucket: "writer", ACL: "everyone"}, "InvalidArgument", 400},
		{"acl without acls", gen.PutObjectRequest{ACL: "public-read"}, "AccessControlListNotSupported", 400},
		{"public acl blocked", gen.PutObjectRequest{Bucket: "writer", ACL: "authenticated-read"}, "AccessDenied", 403},
		{"grant without acls", gen.PutObjectRequest{GrantRead: "id=x"}, "AccessControlListNotSupported", 400},
		{"grant", gen.PutObjectRequest{Bucket: "writer", GrantRead: "id=x"}, "NotImplemented", 501},
		{"customer key", gen.PutObjectRequest{SSECustomerAlgorithm: "AES256"}, "NotImplemented", 501},
		{"encryption", gen.PutObjectRequest{ServerSideEncryption: "rot13"}, "InvalidArgument", 400},
		{"kms key without kms", gen.PutObjectRequest{SSEKMSKeyId: "k"}, "InvalidArgument", 400},
		{"lock mode", gen.PutObjectRequest{ObjectLockMode: "GOVERNANCE"}, "InvalidRequest", 400},
		{"legal hold", gen.PutObjectRequest{ObjectLockLegalHoldStatus: "ON"}, "InvalidRequest", 400},
		{"retain until", gen.PutObjectRequest{ObjectLockRetainUntilDate: &until}, "InvalidRequest", 400},
		{"metadata", gen.PutObjectRequest{Metadata: map[string]string{"k": strings.Repeat("v", 2048)}}, "MetadataTooLarge", 400},
		{"tagging", gen.PutObjectRequest{Tagging: "a=%zz"}, "InvalidArgument", 400},
		{"duplicate tag", gen.PutObjectRequest{Tagging: "a=1&a=2"}, "InvalidTag", 400},
		{"too many tags", gen.PutObjectRequest{Tagging: strings.Join(tags, "&")}, "BadRequest", 400},
		{"long tag", gen.PutObjectRequest{Tagging: "a=" + strings.Repeat("v", 257)}, "InvalidTag", 400},
		{"append", gen.PutObjectRequest{WriteOffsetBytes: ptr(int64(0))}, "NotImplemented", 501},
		{"too large", gen.PutObjectRequest{ContentLength: ptr(int64(5<<30 + 1))}, "EntityTooLarge", 400},
		{"if-none-match etag", gen.PutObjectRequest{IfNoneMatch: `"abc"`}, "NotImplemented", 501},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.in.Bucket == "" {
				tc.in.Bucket = "bkt"
			}
			if tc.in.Key == "" {
				tc.in.Key = "k"
			}
			tc.in.Body = body("x")
			_, err := e.s.PutObject(e.ctx, &tc.in)
			wantCode(t, err, tc.code, tc.status)
		})
	}
	// The limits themselves, and the ACLs that give the bucket owner full control, are fine.
	// Public ACLs are fine once the bucket no longer blocks them.
	if _, err := e.s.DeletePublicAccessBlock(e.ctx, &gen.DeletePublicAccessBlockRequest{Bucket: "writer"}); err != nil {
		t.Fatal(err)
	}
	for _, in := range []gen.PutObjectRequest{
		{Key: strings.Repeat("k", 1024)},
		{Metadata: map[string]string{"k": strings.Repeat("v", 2047)}},
		{Tagging: strings.Join(tags[:10], "&")},
		{ACL: "private"},
		{ACL: "bucket-owner-full-control"},
		{Bucket: "writer", ACL: "public-read"},
		{ServerSideEncryption: "aws:kms:dsse"},
		{ContentLength: ptr(int64(1))},
	} {
		if in.Bucket == "" {
			in.Bucket = "bkt"
		}
		if in.Key == "" {
			in.Key = "k"
		}
		in.Body = body("x")
		if _, err := e.s.PutObject(e.ctx, &in); err != nil {
			t.Errorf("%+v: %v", in, err)
		}
	}
}

func TestConditionalWrites(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "new", "1", func(in *gen.PutObjectRequest) { in.IfNoneMatch = "*" })
	_, err := e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "new", Body: body("2"), IfNoneMatch: "*"})
	if e := wantCode(t, err, "PreconditionFailed", 412); e.Fields["Condition"] != "If-None-Match" {
		t.Error(e.Fields)
	}
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "missing", Body: body("2"), IfMatch: `"x"`})
	wantCode(t, err, "NoSuchKey", 404)
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "new", Body: body("2"), IfMatch: `"x"`})
	wantCode(t, err, "PreconditionFailed", 412)
	e.put(t, e.ctx, "bkt", "new", "2", func(in *gen.PutObjectRequest) { in.IfMatch = `"` + md5Hex("1") + `"` })
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "new"}); data != "2" {
		t.Fatal(data)
	}
}

func TestDeleteObject(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "data")
	// Deleting a key that holds nothing succeeds.
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "missing"}); err != nil {
		t.Fatal(err)
	}
	modified := start
	for _, tc := range []struct {
		in   gen.DeleteObjectRequest
		code string
	}{
		{gen.DeleteObjectRequest{Key: "missing", IfMatch: "*"}, "NoSuchKey"},
		{gen.DeleteObjectRequest{IfMatch: `"other"`}, "PreconditionFailed"},
		{gen.DeleteObjectRequest{IfMatchSize: ptr(int64(5))}, "PreconditionFailed"},
		{gen.DeleteObjectRequest{IfMatchLastModifiedTime: ptr(start.Add(time.Second))}, "PreconditionFailed"},
		{gen.DeleteObjectRequest{VersionId: "v2"}, "InvalidArgument"},
		{gen.DeleteObjectRequest{Bucket: "missing"}, "NoSuchBucket"},
	} {
		if tc.in.Bucket == "" {
			tc.in.Bucket = "bkt"
		}
		if tc.in.Key == "" {
			tc.in.Key = "k"
		}
		_, err := e.s.DeleteObject(e.ctx, &tc.in)
		var e2 interface{ Error() string }
		if err == nil {
			t.Fatalf("%+v: no error", tc.in)
		}
		e2 = err
		if !strings.Contains(e2.Error(), tc.code) {
			t.Errorf("%+v: %v", tc.in, err)
		}
	}
	out, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k", IfMatch: md5Hex("data"), IfMatchSize: ptr(int64(4)),
		IfMatchLastModifiedTime: &modified, VersionId: "null"})
	if err != nil || out.DeleteMarker != nil || out.VersionId != "" {
		t.Fatalf("%+v %v", out, err)
	}
	_, err = e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k"})
	wantCode(t, err, "NoSuchKey", 404)
}

func TestDeleteObjects(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	for _, k := range []string{"a", "b", "c"} {
		e.put(t, e.ctx, "bkt", k, k)
	}
	ctx := withHeaders(e.ctx, "X-Amz-Checksum-Crc32", "AAAAAA==")
	out, err := e.s.DeleteObjects(ctx, &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{Objects: []gen.ObjectIdentifier{
		{Key: "a"}, {Key: "missing"}, {Key: "b", VersionId: "v1"}, {Key: "c", ETag: `"wrong"`}, {Key: "c", VersionId: "null", Size: ptr(int64(1))},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	var deleted, failed []string
	for _, d := range out.Deleted {
		deleted = append(deleted, d.Key+"@"+d.VersionId)
	}
	for _, f := range out.Errors {
		failed = append(failed, f.Key+":"+f.Code)
	}
	if strings.Join(deleted, " ") != "a@ missing@ c@null" || strings.Join(failed, " ") != "b:InvalidArgument c:PreconditionFailed" {
		t.Fatalf("deleted %v, failed %v", deleted, failed)
	}

	e.put(t, e.ctx, "bkt", "q", "q")
	out, err = e.s.DeleteObjects(withHeaders(e.ctx, "Content-MD5", "x"), &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{Quiet: ptr(true), Objects: []gen.ObjectIdentifier{{Key: "q"}}}})
	if err != nil || len(out.Deleted) != 0 || len(out.Errors) != 0 {
		t.Fatalf("quiet: %+v %v", out, err)
	}
	if _, err := e.s.DeleteObjects(e.ctx, &gen.DeleteObjectsRequest{Bucket: "bkt", ChecksumAlgorithm: "CRC32", Delete: &gen.Delete{Objects: []gen.ObjectIdentifier{{Key: "q"}}}}); err != nil {
		t.Fatal(err)
	}

	_, err = e.s.DeleteObjects(e.ctx, &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{Objects: []gen.ObjectIdentifier{{Key: "q"}}}})
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.DeleteObjects(ctx, &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{}})
	wantCode(t, err, "MalformedXML", 400)
	_, err = e.s.DeleteObjects(ctx, &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{Objects: make([]gen.ObjectIdentifier, 1001)}})
	wantCode(t, err, "MalformedXML", 400)
	if _, err := e.s.DeleteObjects(ctx, &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{Objects: make([]gen.ObjectIdentifier, 1000)}}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.DeleteObjects(ctx, &gen.DeleteObjectsRequest{Bucket: "missing", Delete: &gen.Delete{Objects: []gen.ObjectIdentifier{{Key: "q"}}}})
	wantCode(t, err, "NoSuchBucket", 404)

	e.sabotage(t, `CREATE TRIGGER no_delete BEFORE DELETE ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	e.put(t, e.ctx, "bkt", "a", "a")
	_, err = e.s.DeleteObjects(ctx, &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{Objects: []gen.ObjectIdentifier{{Key: "a"}}}})
	wantInternal(t, err)
}

func TestCopyObject(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "src", nil)
	e.create(t, e.ctx, "dst", nil)
	e.create(t, e.ctx, "eu-src", &gen.CreateBucketConfiguration{LocationConstraint: "eu-west-1"})
	e.put(t, e.ctx, "src", "a b", "contents", func(in *gen.PutObjectRequest) {
		in.ContentType, in.Metadata, in.Tagging, in.CacheControl = "text/plain", map[string]string{"m": "1"}, "t=1", "no-store"
		in.WebsiteRedirectLocation, in.StorageClass = "/elsewhere", "STANDARD_IA"
	})
	e.put(t, as(account, "eu-west-1"), "eu-src", "k", "far away")

	e.clock.Advance(time.Minute)
	out, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "dst", Key: "copy", CopySource: "src/a%20b"})
	if err != nil || out.CopyObjectResult.ETag != `"`+md5Hex("contents")+`"` || !out.CopyObjectResult.LastModified.Equal(start.Add(time.Minute)) ||
		out.CopyObjectResult.ChecksumCRC64NVME != crc64Base64("contents") || out.ServerSideEncryption != "AES256" {
		t.Fatalf("%+v %v", out, err)
	}
	got, data := e.get(t, &gen.GetObjectRequest{Bucket: "dst", Key: "copy"})
	// Metadata and tags are copied by default. The storage class and redirect aren't.
	if data != "contents" || got.ContentType != "text/plain" || got.Metadata["m"] != "1" || *got.TagCount != 1 || got.CacheControl != "no-store" ||
		got.StorageClass != "" || got.WebsiteRedirectLocation != "" {
		t.Fatalf("%+v", got)
	}

	// REPLACE takes the request's metadata and tags instead.
	if _, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "dst", Key: "replaced", CopySource: "/src/a b?versionId=null", MetadataDirective: "REPLACE",
		TaggingDirective: "REPLACE", Metadata: map[string]string{"n": "2"}, ContentType: "text/csv", StorageClass: "GLACIER_IR", WebsiteRedirectLocation: "/r"}); err != nil {
		t.Fatal(err)
	}
	got, _ = e.get(t, &gen.GetObjectRequest{Bucket: "dst", Key: "replaced"})
	if got.ContentType != "text/csv" || got.Metadata["n"] != "2" || got.Metadata["m"] != "" || got.TagCount != nil || got.CacheControl != "" ||
		got.StorageClass != "GLACIER_IR" || got.WebsiteRedirectLocation != "/r" {
		t.Fatalf("%+v", got)
	}

	// A source can be in another region, and a new checksum algorithm is computed.
	sha := sha256.Sum256([]byte("far away"))
	out, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "dst", Key: "near", CopySource: "eu-src/k", ChecksumAlgorithm: "sha256"})
	if err != nil || out.CopyObjectResult.ChecksumSHA256 != base64.StdEncoding.EncodeToString(sha[:]) {
		t.Fatalf("%+v %v", out, err)
	}
	// The same algorithm keeps the checksum.
	if out, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "dst", Key: "same", CopySource: "eu-src/k", ChecksumAlgorithm: "CRC64NVME"}); err != nil ||
		out.CopyObjectResult.ChecksumCRC64NVME != crc64Base64("far away") {
		t.Fatalf("%+v %v", out, err)
	}

	// Copying onto itself needs a change.
	_, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "src", Key: "a b", CopySource: "src/a b"})
	wantCode(t, err, "InvalidRequest", 400)
	for _, in := range []gen.CopyObjectRequest{{MetadataDirective: "REPLACE"}, {StorageClass: "STANDARD"}, {ServerSideEncryption: "AES256"},
		{WebsiteRedirectLocation: "/x"}, {ChecksumAlgorithm: "CRC32"}} {
		in.Bucket, in.Key, in.CopySource = "src", "a b", "src/a b"
		if _, err := e.s.CopyObject(e.ctx, &in); err != nil {
			t.Errorf("%+v: %v", in, err)
		}
	}

	etag := `"` + md5Hex("contents") + `"`
	before, after := start.Add(-time.Hour), start.Add(time.Hour)
	for _, in := range []gen.CopyObjectRequest{
		{CopySourceIfMatch: `"other"`}, {CopySourceIfNoneMatch: etag}, {CopySourceIfModifiedSince: &after}, {CopySourceIfUnmodifiedSince: &before},
	} {
		in.Bucket, in.Key, in.CopySource = "dst", "conditional", "dst/copy"
		_, err := e.s.CopyObject(e.ctx, &in)
		wantCode(t, err, "PreconditionFailed", 412)
	}
	if _, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "dst", Key: "conditional", CopySource: "dst/copy", CopySourceIfMatch: etag,
		CopySourceIfModifiedSince: &before}); err != nil {
		t.Fatal(err)
	}

	e.put(t, e.ctx, "src", "cold", "x", func(in *gen.PutObjectRequest) { in.StorageClass = "DEEP_ARCHIVE" })
	if _, err := e.s.CreateBucket(as(other, "us-east-1"), &gen.CreateBucketRequest{Bucket: "theirs"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		in     gen.CopyObjectRequest
		code   string
		status int
	}{
		{gen.CopyObjectRequest{CopySource: "src"}, "InvalidArgument", 400},
		{gen.CopyObjectRequest{CopySource: "/src/"}, "InvalidArgument", 400},
		{gen.CopyObjectRequest{CopySource: "src/a%zz"}, "InvalidArgument", 400},
		{gen.CopyObjectRequest{CopySource: "src/k?versionId=%zz"}, "InvalidArgument", 400},
		{gen.CopyObjectRequest{CopySource: "src/k?versionId=v2"}, "InvalidArgument", 400},
		{gen.CopyObjectRequest{CopySource: "arn:aws:s3:us-east-1:111111111111:accesspoint/ap/object/k"}, "NotImplemented", 501},
		{gen.CopyObjectRequest{CopySource: "src/missing"}, "NoSuchKey", 404},
		{gen.CopyObjectRequest{CopySource: "missing/k"}, "NoSuchBucket", 404},
		{gen.CopyObjectRequest{CopySource: "theirs/k"}, "AccessDenied", 403},
		{gen.CopyObjectRequest{CopySource: "src/a b", ExpectedSourceBucketOwner: other}, "AccessDenied", 403},
		{gen.CopyObjectRequest{CopySource: "src/cold"}, "InvalidObjectState", 403},
		{gen.CopyObjectRequest{CopySource: "src/a b", MetadataDirective: "MERGE"}, "InvalidArgument", 400},
		{gen.CopyObjectRequest{CopySource: "src/a b", TaggingDirective: "MERGE"}, "InvalidArgument", 400},
		{gen.CopyObjectRequest{CopySource: "src/a b", ChecksumAlgorithm: "ADLER32"}, "InvalidRequest", 400},
		{gen.CopyObjectRequest{CopySource: "src/a b", StorageClass: "WARM"}, "InvalidStorageClass", 400},
		{gen.CopyObjectRequest{CopySource: "src/a b", IfNoneMatch: "*", Key: "copy"}, "PreconditionFailed", 412},
		{gen.CopyObjectRequest{CopySource: "src/a b", Bucket: "eu-src"}, "PermanentRedirect", 301},
	} {
		if tc.in.Bucket == "" {
			tc.in.Bucket = "dst"
		}
		if tc.in.Key == "" {
			tc.in.Key = "new"
		}
		_, err := e.s.CopyObject(e.ctx, &tc.in)
		wantCode(t, err, tc.code, tc.status)
	}

	// The source is too large to copy in one go.
	e.sabotage(t, `UPDATE objects SET size = 5368709121 WHERE key = 'copy'`)
	_, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "dst", Key: "big", CopySource: "dst/copy"})
	wantCode(t, err, "InvalidRequest", 400)
	// An unreadable source fails a checksum recalculation.
	e.sabotage(t, `UPDATE objects SET blob = '`+strings.Repeat("0", 64)+`' WHERE key = 'near'`)
	_, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "dst", Key: "x", CopySource: "dst/near", ChecksumAlgorithm: "CRC32"})
	wantInternal(t, err)
}

func TestBucketNotEmpty(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	_, err := e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "bkt"})
	if e := wantCode(t, err, "BucketNotEmpty", 409); e.Fields["BucketName"] != "bkt" {
		t.Error(e.Fields)
	}
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
	// An upload that finishes after its bucket is deleted is refused.
	e.create(t, e.ctx, "bkt", nil)
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: readerFunc(func() {
		if _, err := e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "bkt"}); err != nil {
			t.Error(err)
		}
	})})
	wantCode(t, err, "NoSuchBucket", 404)
}

// readerFunc is an empty body that runs a function when it's read.
type readerFunc func()

func (f readerFunc) Read([]byte) (int, error) { f(); return 0, io.EOF }
func (readerFunc) Close() error               { return nil }

func TestBlobsAreCollected(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "first")
	e.put(t, e.ctx, "bkt", "k", "second")
	e.put(t, e.ctx, "bkt", "copy", "second")
	first, second := sha256.Sum256([]byte("first")), sha256.Sum256([]byte("second"))
	// Blob ages come from file times, which the fake clock must pass.
	e.clock.Advance(time.Since(start) + 2*time.Hour)
	if _, err := e.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.blobs.Open(hex.EncodeToString(first[:])); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("the replaced contents are still there: %v", err)
	}
	f, err := e.s.blobs.Open(hex.EncodeToString(second[:]))
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	e.sabotage(t, `DROP TABLE objects`)
	if err := e.s.collectBlobs(context.Background(), scheduler.Timer{}); err == nil {
		t.Fatal("a failed lookup didn't stop the collection")
	}
}

func TestUploadFailuresMidway(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	// The bucket table breaks while the contents upload, after the bucket was found.
	_, err := e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: readerFunc(func() {
		e.sabotage(t, `ALTER TABLE buckets RENAME TO gone`)
	})})
	wantInternal(t, err)

	// A chunked body whose connection fails.
	e = newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	ctx := withHeaders(e.ctx, "X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
	_, err = e.s.PutObject(ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: io.NopCloser(failingReader{})})
	wantInternal(t, err)

	// A checksum named by both a header and the trailer.
	ctx = withHeaders(e.ctx, "X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER", "X-Amz-Trailer", "x-amz-checksum-sha256")
	_, err = e.s.PutObject(ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body(chunked("", "", "x")), ChecksumCRC32: "AAAAAA=="})
	wantCode(t, err, "InvalidRequest", 400)
	// The same algorithm in both is fine: the trailer's value is the one checked.
	sum := crc32.ChecksumIEEE([]byte("x"))
	value := base64.StdEncoding.EncodeToString([]byte{byte(sum >> 24), byte(sum >> 16), byte(sum >> 8), byte(sum)})
	ctx = withHeaders(e.ctx, "X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER", "X-Amz-Trailer", "x-amz-checksum-crc32")
	if _, err := e.s.PutObject(ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body(chunked("", "x-amz-checksum-crc32:"+value+"\r\n", "x")), ChecksumCRC32: "ignored"}); err != nil {
		t.Fatal(err)
	}

	// Contents that can't be read fail a copy that recomputes the checksum.
	broken := strings.Repeat("1", 64)
	if err := os.MkdirAll(filepath.Join(e.dir, "blobs", broken[:2], broken[2:4], broken), 0o700); err != nil {
		t.Fatal(err)
	}
	e.sabotage(t, `UPDATE objects SET blob = '`+broken+`' WHERE key = 'k'`)
	_, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "copy", CopySource: "bkt/k", ChecksumAlgorithm: "SHA1"})
	wantInternal(t, err)
}
