package s3

import (
	"context"
	"net/url"
	"strings"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const (
	defaultMaxKeys = 1000
	listBatch      = 1000
	// afterAll sorts after every UTF-8 string that starts with what it's added to, because
	// UTF-8 never uses the byte 0xFF.
	afterAll = "\xff"
)

// listing is what a list request asks for.
type listing struct {
	prefix, delimiter, after string
	max                      int
}

// listed is one page of a listing: objects and common prefixes, in key order.
type listed struct {
	objects   []object
	prefixes  []string
	truncated bool
	last      string // The last key or prefix on the page, where the next page starts.
}

func (l listed) count() int { return len(l.objects) + len(l.prefixes) }

// list pages through a bucket's keys. Keys that share a prefix up to the delimiter roll up
// into one common prefix, which counts as one entry, as on S3.
func (s *Service) list(ctx context.Context, bucket string, l listing) (listed, error) {
	var out listed
	if l.max == 0 {
		return out, nil
	}
	cursor := l.after
	for {
		batch, err := s.listBatch(ctx, bucket, cursor, l.prefix)
		if err != nil || len(batch) == 0 {
			return out, err
		}
		for _, o := range batch {
			entry, isPrefix := o.key, false
			if i := strings.Index(o.key[len(l.prefix):], l.delimiter); l.delimiter != "" && i >= 0 {
				entry, isPrefix = o.key[:len(l.prefix)+i+len(l.delimiter)], true
			}
			if isPrefix && entry <= l.after {
				cursor = entry + afterAll // A page already covered this prefix.
				break
			}
			if out.count() == l.max {
				out.truncated = true
				return out, nil
			}
			out.last, cursor = entry, entry
			if isPrefix {
				out.prefixes = append(out.prefixes, entry)
				cursor = entry + afterAll // Skip the rest of the keys under it.
				break
			}
			out.objects = append(out.objects, o)
		}
	}
}

// listBatch reads the next keys after cursor that start with prefix.
func (s *Service) listBatch(ctx context.Context, bucket, cursor, prefix string) ([]object, error) {
	// Only each key's latest version is listed, and not if it's a delete marker.
	rows, err := s.db.QueryContext(ctx, `SELECT `+objectColumns+` FROM objects o
		WHERE bucket = ? AND key > ? AND substr(key, 1, length(?)) = ? AND delete_marker = 0
		AND seq = (SELECT max(seq) FROM objects l WHERE l.bucket = o.bucket AND l.key = o.key) ORDER BY key LIMIT ?`,
		bucket, cursor, prefix, prefix, listBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []object
	for rows.Next() {
		o, err := scanObject(rows)
		if err != nil {
			return nil, err
		}
		batch = append(batch, o)
	}
	return batch, rows.Err()
}

// encoder applies encoding-type=url, which lets a response carry keys XML can't.
type encoder bool

func newEncoder(encodingType string) (encoder, error) {
	switch encodingType {
	case "":
		return false, nil
	case "url":
		return true, nil
	}
	return false, invalidArgument("Invalid Encoding Method specified in Request")
}

func (e encoder) encode(s string) string {
	if !e {
		return s
	}
	return strings.ReplaceAll(url.QueryEscape(s), "%2F", "/")
}

func maxKeys(n *int32) (int, error) {
	switch {
	case n == nil:
		return defaultMaxKeys, nil
	case *n < 0:
		return 0, invalidArgument("max-keys cannot be negative")
	}
	return min(int(*n), defaultMaxKeys), nil
}

func (s *Service) listEntries(page listed, enc encoder, owner *gen.Owner) ([]gen.Object, []gen.CommonPrefix) {
	var contents []gen.Object
	for _, o := range page.objects {
		size := o.size
		contents = append(contents, gen.Object{
			Key: enc.encode(o.key), LastModified: o.lastModified(), ETag: o.quotedETag(), Size: &size, StorageClass: o.storageClass,
			Owner: owner, ChecksumAlgorithm: []string{o.checksumAlgorithm}, ChecksumType: o.checksumType,
		})
	}
	var prefixes []gen.CommonPrefix
	for _, p := range page.prefixes {
		prefixes = append(prefixes, gen.CommonPrefix{Prefix: enc.encode(p)})
	}
	return contents, prefixes
}

// ListObjects lists a bucket's objects, with the original paging by marker.
func (s *Service) ListObjects(ctx context.Context, in *gen.ListObjectsRequest) (*gen.ListObjectsOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	enc, err := newEncoder(in.EncodingType)
	if err != nil {
		return nil, err
	}
	limit, err := maxKeys(in.MaxKeys)
	if err != nil {
		return nil, err
	}
	page, err := s.list(ctx, in.Bucket, listing{prefix: in.Prefix, delimiter: in.Delimiter, after: in.Marker, max: limit})
	if err != nil {
		return nil, err
	}
	contents, prefixes := s.listEntries(page, enc, &gen.Owner{ID: canonicalID(b.account)})
	n := int32(limit)
	out := &gen.ListObjectsOutput{
		Name: in.Bucket, Prefix: enc.encode(in.Prefix), Delimiter: enc.encode(in.Delimiter), Marker: enc.encode(in.Marker), MaxKeys: &n,
		EncodingType: in.EncodingType, IsTruncated: &page.truncated, Contents: contents, CommonPrefixes: prefixes,
	}
	// NextMarker is only sent with a delimiter. Without one, clients use the last key.
	if page.truncated && in.Delimiter != "" {
		out.NextMarker = enc.encode(page.last)
	}
	return out, nil
}

// ListObjectsV2 lists a bucket's objects, paging by continuation token.
func (s *Service) ListObjectsV2(ctx context.Context, in *gen.ListObjectsV2Request) (*gen.ListObjectsV2Output, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	enc, err := newEncoder(in.EncodingType)
	if err != nil {
		return nil, err
	}
	limit, err := maxKeys(in.MaxKeys)
	if err != nil {
		return nil, err
	}
	after := in.StartAfter
	if in.ContinuationToken != "" {
		if after, err = decodeToken(in.ContinuationToken); err != nil {
			return nil, err
		}
	}
	page, err := s.list(ctx, in.Bucket, listing{prefix: in.Prefix, delimiter: in.Delimiter, after: after, max: limit})
	if err != nil {
		return nil, err
	}
	var owner *gen.Owner
	if in.FetchOwner != nil && *in.FetchOwner {
		owner = &gen.Owner{ID: canonicalID(b.account)}
	}
	contents, prefixes := s.listEntries(page, enc, owner)
	n, count := int32(limit), int32(page.count())
	out := &gen.ListObjectsV2Output{
		Name: in.Bucket, Prefix: enc.encode(in.Prefix), Delimiter: enc.encode(in.Delimiter), StartAfter: enc.encode(in.StartAfter), MaxKeys: &n,
		KeyCount: &count, EncodingType: in.EncodingType, IsTruncated: &page.truncated, ContinuationToken: in.ContinuationToken,
		Contents: contents, CommonPrefixes: prefixes,
	}
	if page.truncated {
		out.NextContinuationToken = encodeToken(page.last)
	}
	return out, nil
}
