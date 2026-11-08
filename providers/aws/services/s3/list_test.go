package s3

import (
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func (e *env) bucketWith(t *testing.T, name string, keys ...string) {
	t.Helper()
	e.create(t, e.ctx, name, nil)
	for _, k := range keys {
		e.put(t, e.ctx, name, k, k)
	}
}

// page renders a listing as "keys | prefixes".
func page(contents []gen.Object, prefixes []gen.CommonPrefix) string {
	var keys, cps []string
	for _, o := range contents {
		keys = append(keys, o.Key)
	}
	for _, p := range prefixes {
		cps = append(cps, p.Prefix)
	}
	return strings.Join(keys, " ") + " | " + strings.Join(cps, " ")
}

func TestListObjectsV2(t *testing.T) {
	e := newEnv(t)
	e.bucketWith(t, "photos", "a.jpg", "b/1.jpg", "b/2.jpg", "b/c/3.jpg", "d.jpg", "e/4.jpg", "space key")
	list := func(in gen.ListObjectsV2Request) *gen.ListObjectsV2Output {
		t.Helper()
		in.Bucket = "photos"
		out, err := e.s.ListObjectsV2(e.ctx, &in)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	out := list(gen.ListObjectsV2Request{})
	if got := page(out.Contents, out.CommonPrefixes); got != "a.jpg b/1.jpg b/2.jpg b/c/3.jpg d.jpg e/4.jpg space key | " {
		t.Fatal(got)
	}
	o := out.Contents[0]
	if *out.KeyCount != 7 || *out.MaxKeys != 1000 || *out.IsTruncated || out.Name != "photos" || o.ETag != `"`+md5Hex("a.jpg")+`"` ||
		*o.Size != 5 || o.StorageClass != "STANDARD" || o.Owner != nil || o.ChecksumAlgorithm[0] != "CRC64NVME" || o.ChecksumType != "FULL_OBJECT" || !o.LastModified.Equal(start) {
		t.Fatalf("%+v %+v", out, o)
	}

	for _, tc := range []struct {
		in   gen.ListObjectsV2Request
		want string
	}{
		{gen.ListObjectsV2Request{Delimiter: "/"}, "a.jpg d.jpg space key | b/ e/"},
		{gen.ListObjectsV2Request{Prefix: "b/"}, "b/1.jpg b/2.jpg b/c/3.jpg | "},
		{gen.ListObjectsV2Request{Prefix: "b/", Delimiter: "/"}, "b/1.jpg b/2.jpg | b/c/"},
		{gen.ListObjectsV2Request{Delimiter: ".jpg"}, "space key | a.jpg b/1.jpg b/2.jpg b/c/3.jpg d.jpg e/4.jpg"},
		{gen.ListObjectsV2Request{StartAfter: "b/2.jpg"}, "b/c/3.jpg d.jpg e/4.jpg space key | "},
		{gen.ListObjectsV2Request{StartAfter: "b/", Delimiter: "/"}, "d.jpg space key | e/"},
		{gen.ListObjectsV2Request{StartAfter: "b", Delimiter: "/"}, "d.jpg space key | b/ e/"},
		{gen.ListObjectsV2Request{Prefix: "zzz"}, " | "},
		{gen.ListObjectsV2Request{MaxKeys: ptr(int32(0))}, " | "},
	} {
		out := list(tc.in)
		if got := page(out.Contents, out.CommonPrefixes); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.in, got, tc.want)
		}
	}

	// Pages of two, where a common prefix counts as one entry.
	var pages []string
	token := ""
	for {
		out := list(gen.ListObjectsV2Request{Delimiter: "/", MaxKeys: ptr(int32(2)), ContinuationToken: token, FetchOwner: ptr(true)})
		pages = append(pages, page(out.Contents, out.CommonPrefixes))
		if out.ContinuationToken != token || *out.KeyCount > 2 {
			t.Fatalf("%+v", out)
		}
		for _, o := range out.Contents {
			if o.Owner == nil || o.Owner.ID != canonicalID(account) {
				t.Fatalf("owner %+v", o.Owner)
			}
		}
		if !*out.IsTruncated {
			if out.NextContinuationToken != "" {
				t.Fatal("a last page has a next token")
			}
			break
		}
		token = out.NextContinuationToken
	}
	if strings.Join(pages, " / ") != "a.jpg | b/ / d.jpg | e/ / space key | " {
		t.Fatalf("pages: %q", pages)
	}

	out = list(gen.ListObjectsV2Request{EncodingType: "url", Prefix: "space ", StartAfter: "a b", Delimiter: " "})
	if out.Contents[0].Key != "space+key" || out.Prefix != "space+" || out.StartAfter != "a+b" || out.Delimiter != "+" || out.EncodingType != "url" {
		t.Fatalf("%+v", out)
	}
	out = list(gen.ListObjectsV2Request{EncodingType: "url", Delimiter: "/", Prefix: "b/"})
	if out.CommonPrefixes[0].Prefix != "b/c/" {
		t.Fatalf("%+v", out.CommonPrefixes)
	}
	if out := list(gen.ListObjectsV2Request{MaxKeys: ptr(int32(5000))}); *out.MaxKeys != 1000 {
		t.Fatalf("max keys %d", *out.MaxKeys)
	}

	for _, in := range []gen.ListObjectsV2Request{{EncodingType: "base64"}, {MaxKeys: ptr(int32(-1))}, {ContinuationToken: "!"}} {
		in.Bucket = "photos"
		_, err := e.s.ListObjectsV2(e.ctx, &in)
		wantCode(t, err, "InvalidArgument", 400)
	}
	_, err := e.s.ListObjectsV2(e.ctx, &gen.ListObjectsV2Request{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestListObjectsV2PagesLargeBuckets(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "big", nil)
	e.put(t, e.ctx, "big", "z", "")
	// Uploading this many objects is slow, so the rest are copies of z's row.
	e.sabotage(t, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < `+itoa(listBatch+4)+`)
		INSERT INTO objects (`+objectColumns+`) SELECT bucket, printf('dir/%04d', i), version, blob, size, etag, modified, content_type,
		headers, metadata, storage_class, checksum_algorithm, checksum, sse, kms_key, acl, tags, checksum_type, parts, seq, delete_marker FROM objects, n WHERE key = 'z'`)
	// Each query reads a batch, so a long run of keys under one prefix takes several.
	out, err := e.s.ListObjectsV2(e.ctx, &gen.ListObjectsV2Request{Bucket: "big", Delimiter: "/"})
	if err != nil || page(out.Contents, out.CommonPrefixes) != "z | dir/" {
		t.Fatalf("%+v %v", out, err)
	}
	out, err = e.s.ListObjectsV2(e.ctx, &gen.ListObjectsV2Request{Bucket: "big"})
	if err != nil || len(out.Contents) != 1000 || !*out.IsTruncated {
		t.Fatalf("%d %v", len(out.Contents), err)
	}
	out, err = e.s.ListObjectsV2(e.ctx, &gen.ListObjectsV2Request{Bucket: "big", ContinuationToken: out.NextContinuationToken})
	if err != nil || len(out.Contents) != 6 || *out.IsTruncated {
		t.Fatalf("%d %v", len(out.Contents), err)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

func TestListObjects(t *testing.T) {
	e := newEnv(t)
	e.bucketWith(t, "photos", "a", "b/1", "b/2", "c")
	out, err := e.s.ListObjects(e.ctx, &gen.ListObjectsRequest{Bucket: "photos", MaxKeys: ptr(int32(2))})
	// Without a delimiter there's no NextMarker. Clients continue from the last key.
	if err != nil || page(out.Contents, out.CommonPrefixes) != "a b/1 | " || !*out.IsTruncated || out.NextMarker != "" ||
		out.Contents[0].Owner.ID != canonicalID(account) || *out.MaxKeys != 2 {
		t.Fatalf("%+v %v", out, err)
	}
	out, err = e.s.ListObjects(e.ctx, &gen.ListObjectsRequest{Bucket: "photos", Marker: "b/1"})
	if err != nil || page(out.Contents, out.CommonPrefixes) != "b/2 c | " || *out.IsTruncated || out.Marker != "b/1" {
		t.Fatalf("%+v %v", out, err)
	}
	out, err = e.s.ListObjects(e.ctx, &gen.ListObjectsRequest{Bucket: "photos", Delimiter: "/", MaxKeys: ptr(int32(2))})
	if err != nil || page(out.Contents, out.CommonPrefixes) != "a | b/" || out.NextMarker != "b/" {
		t.Fatalf("%+v %v", out, err)
	}
	// A marker that names a common prefix skips the keys under it.
	out, err = e.s.ListObjects(e.ctx, &gen.ListObjectsRequest{Bucket: "photos", Delimiter: "/", Marker: out.NextMarker, EncodingType: "url"})
	if err != nil || page(out.Contents, out.CommonPrefixes) != "c | " || out.NextMarker != "" || out.EncodingType != "url" {
		t.Fatalf("%+v %v", out, err)
	}

	for _, in := range []gen.ListObjectsRequest{{EncodingType: "x"}, {MaxKeys: ptr(int32(-1))}} {
		in.Bucket = "photos"
		_, err := e.s.ListObjects(e.ctx, &in)
		wantCode(t, err, "InvalidArgument", 400)
	}
	_, err = e.s.ListObjects(e.ctx, &gen.ListObjectsRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)

	e.sabotage(t, `UPDATE objects SET headers = 'not json' WHERE key = 'a'`)
	_, err = e.s.ListObjects(e.ctx, &gen.ListObjectsRequest{Bucket: "photos"})
	wantInternal(t, err)
	_, err = e.s.ListObjectsV2(e.ctx, &gen.ListObjectsV2Request{Bucket: "photos"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE objects`)
	_, err = e.s.ListObjects(e.ctx, &gen.ListObjectsRequest{Bucket: "photos"})
	wantInternal(t, err)
	_, err = e.s.ListObjectsV2(e.ctx, &gen.ListObjectsV2Request{Bucket: "photos"})
	wantInternal(t, err)
}
