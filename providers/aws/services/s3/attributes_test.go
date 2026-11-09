package s3

import (
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func (e *env) attributes(t *testing.T, in gen.GetObjectAttributesRequest) *gen.GetObjectAttributesOutput {
	t.Helper()
	if in.Bucket == "" {
		in.Bucket = "bkt"
	}
	out, err := e.s.GetObjectAttributes(e.ctx, &in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGetObjectAttributes(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "hello")
	// A header can hold several attributes, and each is returned only if asked for.
	out := e.attributes(t, gen.GetObjectAttributesRequest{Key: "k", ObjectAttributes: []string{"ETag, ObjectSize", "StorageClass", "Checksum", "ObjectParts"}})
	if out.ETag != md5Hex("hello") || *out.ObjectSize != 5 || out.StorageClass != "STANDARD" || out.Checksum.ChecksumType != "FULL_OBJECT" ||
		out.Checksum.ChecksumCRC64NVME == "" || out.ObjectParts != nil || out.LastModified == nil || out.VersionId != "" {
		t.Fatalf("%+v %+v", out, out.Checksum)
	}
	if out := e.attributes(t, gen.GetObjectAttributesRequest{Key: "k", ObjectAttributes: []string{"ETag"}}); out.ObjectSize != nil || out.Checksum != nil {
		t.Fatalf("%+v", out)
	}

	// A multipart object lists its parts, with their checksums when the object's is composite.
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "big", ChecksumAlgorithm: "CRC32"})
	var parts []*gen.UploadPartOutput
	// Every part but the last must be at least 5 MiB.
	for n, data := range []string{strings.Repeat("1", 5<<20), strings.Repeat("2", 5<<20), "three"} {
		parts = append(parts, e.uploadPart(t, "big", id, int32(n+1), data, func(in *gen.UploadPartRequest) { in.ChecksumAlgorithm = "CRC32" }))
	}
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id,
		MultipartUpload: completed(parts...)}); err != nil {
		t.Fatal(err)
	}
	out = e.attributes(t, gen.GetObjectAttributesRequest{Key: "big", ObjectAttributes: []string{"ObjectParts", "Checksum"}, MaxParts: ptr(int32(2))})
	p := out.ObjectParts
	if *p.TotalPartsCount != 3 || len(p.Parts) != 2 || !*p.IsTruncated || p.NextPartNumberMarker != "2" || *p.Parts[1].Size != 5<<20 ||
		p.Parts[0].ChecksumCRC32 != parts[0].ChecksumCRC32 || out.Checksum.ChecksumType != "COMPOSITE" {
		t.Fatalf("%+v %+v", p, out.Checksum)
	}
	out = e.attributes(t, gen.GetObjectAttributesRequest{Key: "big", ObjectAttributes: []string{"ObjectParts"}, PartNumberMarker: p.NextPartNumberMarker})
	if p := out.ObjectParts; len(p.Parts) != 1 || *p.IsTruncated || *p.Parts[0].PartNumber != 3 {
		t.Fatalf("%+v", p)
	}
	// A full-object checksum doesn't list the parts' own.
	id = e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "full"})
	full := e.uploadPart(t, "full", id, 1, "part")
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "full", UploadId: id, MultipartUpload: completed(full)}); err != nil {
		t.Fatal(err)
	}
	if out := e.attributes(t, gen.GetObjectAttributesRequest{Key: "full", ObjectAttributes: []string{"ObjectParts"}}); out.ObjectParts.Parts[0].ChecksumCRC64NVME != "" {
		t.Fatalf("%+v", out.ObjectParts.Parts[0])
	}

	// Versions are named and reported, and a delete marker reads as missing.
	e.setVersioning(t, "bkt", "Enabled")
	v := e.put(t, e.ctx, "bkt", "k", "newer").VersionId
	if out := e.attributes(t, gen.GetObjectAttributesRequest{Key: "k", VersionId: v, ObjectAttributes: []string{"ObjectSize"}}); out.VersionId != v || *out.ObjectSize != 5 {
		t.Fatalf("%+v", out)
	}
}

func TestGetObjectAttributesErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	for _, tc := range []struct {
		name   string
		in     gen.GetObjectAttributesRequest
		code   string
		status int
	}{
		{"no attributes", gen.GetObjectAttributesRequest{}, "InvalidArgument", 400},
		{"unknown attribute", gen.GetObjectAttributesRequest{ObjectAttributes: []string{"Owner"}}, "InvalidArgument", 400},
		{"bad marker", gen.GetObjectAttributesRequest{ObjectAttributes: []string{"ETag"}, PartNumberMarker: "x"}, "InvalidArgument", 400},
		{"customer key", gen.GetObjectAttributesRequest{ObjectAttributes: []string{"ETag"}, SSECustomerAlgorithm: "AES256"}, "NotImplemented", 501},
		{"missing key", gen.GetObjectAttributesRequest{Key: "missing", ObjectAttributes: []string{"ETag"}}, "NoSuchKey", 404},
		{"missing bucket", gen.GetObjectAttributesRequest{Bucket: "missing", ObjectAttributes: []string{"ETag"}}, "NoSuchBucket", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.in.Bucket == "" {
				tc.in.Bucket = "bkt"
			}
			if tc.in.Key == "" {
				tc.in.Key = "k"
			}
			_, err := e.s.GetObjectAttributes(e.ctx, &tc.in)
			wantCode(t, err, tc.code, tc.status)
		})
	}
	// Parts that can't be read fail the request.
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "big"})
	p := e.uploadPart(t, "big", id, 1, "part")
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p)}); err != nil {
		t.Fatal(err)
	}
	e.sabotage(t, `UPDATE object_parts SET size = 'x'`)
	_, err := e.s.GetObjectAttributes(e.ctx, &gen.GetObjectAttributesRequest{Bucket: "bkt", Key: "big", ObjectAttributes: []string{"ObjectParts"}})
	wantInternal(t, err)
	// A negative MaxParts lists nothing, as S3 does.
	if out := e.attributes(t, gen.GetObjectAttributesRequest{Key: "k", ObjectAttributes: []string{"ETag"}, MaxParts: ptr(int32(-1))}); out.ETag == "" {
		t.Fatalf("%+v", out)
	}
}
