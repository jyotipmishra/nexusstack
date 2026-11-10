package s3

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// An annotation is a named UTF-8 payload of 1 byte to 1 MiB attached to one version of an
// object, which can have up to 1,000 of them. Annotations aren't versioned themselves:
// writing one replaces it, and deleting one is final. They go when their version does.
const (
	maxAnnotations       = 1000
	maxAnnotationName    = 512
	maxAnnotationPayload = 1 << 20
)

// annotation is an annotation's row. Its payload is kept in the blob store.
type annotation struct {
	name                        string
	blob                        string
	size                        int64
	etag                        string
	checksumAlgorithm, checksum string
	modified                    int64
}

func (a annotation) quotedETag() string { return `"` + a.etag + `"` }

func (a annotation) lastModified() *time.Time {
	t := time.UnixMilli(a.modified).UTC()
	return &t
}

// sum is the annotation's checksum in the form setChecksum reads.
func (a annotation) sum() object {
	return object{checksumAlgorithm: a.checksumAlgorithm, checksum: a.checksum}
}

func noSuchAnnotation() error {
	return s3Error("NoSuchAnnotation", http.StatusNotFound, "The specified annotation does not exist.")
}

// checkAnnotationName applies S3's naming rules: up to 512 bytes of UTF-8, not starting with
// aws or s3 in any case, which are reserved.
func checkAnnotationName(name string) error {
	lower := strings.ToLower(name)
	switch {
	case len(name) > maxAnnotationName:
		return s3Error("AnnotationNameTooLong", http.StatusBadRequest, "Your annotation name is longer than the maximum allowed length of 512 bytes.")
	case name == "" || !utf8.ValidString(name) || strings.HasPrefix(lower, "aws") || strings.HasPrefix(lower, "s3"):
		return s3Error("InvalidAnnotationName", http.StatusBadRequest, "The specified annotation name is not valid.")
	}
	return nil
}

// annotationSSE is the encryption an object's annotations have: the object's own, or SSE-S3
// for an object without any.
func annotationSSE(o object) string {
	if o.sse == "" {
		return defaultSSE
	}
	return o.sse
}

// annotatedVersion finds the version an annotation request is about, within q, checking the
// ETag the request expects it to have.
func annotatedVersion(ctx context.Context, q querier, b bucket, key, version, ifMatch string) (object, error) {
	o, err := readVersion(ctx, q, b, key, version)
	if err != nil {
		return o, err
	}
	if ifMatch != "" && !etagMatches(ifMatch, o.etag) {
		return o, preconditionFailed("x-amz-object-if-match")
	}
	o.reported = reportedVersion(b.versioning, o.version)
	return o, nil
}

// readAnnotation reads one annotation of a version.
func readAnnotation(ctx context.Context, q querier, o object, name string) (annotation, error) {
	a := annotation{name: name}
	err := q.QueryRowContext(ctx, `SELECT blob, size, etag, checksum_algorithm, checksum, modified FROM object_annotations
		WHERE bucket = ? AND key = ? AND version = ? AND name = ?`, o.bucket, o.key, o.version, name).
		Scan(&a.blob, &a.size, &a.etag, &a.checksumAlgorithm, &a.checksum, &a.modified)
	if errors.Is(err, sql.ErrNoRows) {
		return a, noSuchAnnotation()
	}
	return a, err
}

// PutObjectAnnotation attaches an annotation to a version, replacing one with the same name.
func (s *Service) PutObjectAnnotation(ctx context.Context, in *gen.PutObjectAnnotationRequest) (*gen.PutObjectAnnotationOutput, error) {
	if err := checkAnnotationName(in.AnnotationName); err != nil {
		return nil, err
	}
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	// The version is checked before the payload is read, and again when it's saved.
	if _, err := annotatedVersion(ctx, s.db, b, in.Key, in.VersionId, in.ObjectIfMatch); err != nil {
		return nil, err
	}
	var payload bytes.Buffer
	r, err := s.receive(ctx, upload{body: in.AnnotationPayload, contentMD5: in.ContentMD5, declaredAlgorithm: in.ChecksumAlgorithm, limit: maxAnnotationPayload, copy: &payload,
		checksums: checksumValues{"CRC32": in.ChecksumCRC32, "CRC32C": in.ChecksumCRC32C, "CRC64NVME": in.ChecksumCRC64NVME, "SHA1": in.ChecksumSHA1,
			"SHA256": in.ChecksumSHA256, "MD5": in.ChecksumMD5, "SHA512": in.ChecksumSHA512, "XXHASH64": in.ChecksumXXHASH64,
			"XXHASH3": in.ChecksumXXHASH3, "XXHASH128": in.ChecksumXXHASH128}})
	if err != nil {
		return nil, err
	}
	switch {
	case r.ref.Size == 0:
		return nil, invalidRequest("The annotation payload must be between 1 byte and 1 MiB in size.")
	case !utf8.Valid(payload.Bytes()):
		return nil, s3Error("UnsupportedMediaType", http.StatusUnsupportedMediaType, "The annotation payload must be valid UTF-8 text.")
	}
	a := annotation{name: in.AnnotationName, blob: r.ref.SHA256, size: r.ref.Size, etag: r.ref.MD5, checksumAlgorithm: r.checksumAlgorithm, checksum: r.checksum,
		modified: s.nowMillis()}
	var o object
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		if o, err = annotatedVersion(ctx, tx, b, in.Key, in.VersionId, in.ObjectIfMatch); err != nil {
			return err
		}
		var count int
		var replacing bool
		if err := tx.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(name = ?), 0) > 0 FROM object_annotations WHERE bucket = ? AND key = ? AND version = ?`,
			a.name, o.bucket, o.key, o.version).Scan(&count, &replacing); err != nil {
			return err
		}
		if count >= maxAnnotations && !replacing {
			return s3Error("AnnotationLimitExceeded", http.StatusBadRequest, "An object can have at most 1,000 annotations.")
		}
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO object_annotations (bucket, key, version, name, blob, size, etag, checksum_algorithm, checksum, modified)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, o.bucket, o.key, o.version, a.name, a.blob, a.size, a.etag, a.checksumAlgorithm, a.checksum, a.modified)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := &gen.PutObjectAnnotationOutput{AnnotationName: a.name, Key: in.Key, ETag: a.quotedETag(), ObjectVersionId: o.reported, ServerSideEncryption: annotationSSE(o),
		ChecksumType: checksumFull}
	setChecksum(&out.ChecksumCRC32, &out.ChecksumCRC32C, &out.ChecksumCRC64NVME, &out.ChecksumSHA1, &out.ChecksumSHA256, &out.ChecksumMD5, &out.ChecksumSHA512, a.sum())
	return out, nil
}

// GetObjectAnnotation returns an annotation's payload.
func (s *Service) GetObjectAnnotation(ctx context.Context, in *gen.GetObjectAnnotationRequest) (*gen.GetObjectAnnotationOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	o, err := annotatedVersion(ctx, s.db, b, in.Key, in.VersionId, "")
	if err != nil {
		return nil, err
	}
	a, err := readAnnotation(ctx, s.db, o, in.AnnotationName)
	if err != nil {
		return nil, err
	}
	body, err := s.blobs.Open(a.blob)
	if err != nil {
		return nil, err
	}
	out := &gen.GetObjectAnnotationOutput{AnnotationPayload: body, ContentLength: &a.size, ETag: a.quotedETag(), LastModified: a.lastModified(),
		ObjectVersionId: o.reported, ServerSideEncryption: annotationSSE(o)}
	if strings.EqualFold(in.ChecksumMode, "ENABLED") {
		out.ChecksumType = checksumFull
		setChecksum(&out.ChecksumCRC32, &out.ChecksumCRC32C, &out.ChecksumCRC64NVME, &out.ChecksumSHA1, &out.ChecksumSHA256, &out.ChecksumMD5, &out.ChecksumSHA512, a.sum())
	}
	return out, nil
}

// DeleteObjectAnnotation removes an annotation for good. Removing one that doesn't exist
// succeeds, as other S3 deletes do.
func (s *Service) DeleteObjectAnnotation(ctx context.Context, in *gen.DeleteObjectAnnotationRequest) (*gen.DeleteObjectAnnotationOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	var o object
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		if o, err = annotatedVersion(ctx, tx, b, in.Key, in.VersionId, in.ObjectIfMatch); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM object_annotations WHERE bucket = ? AND key = ? AND version = ? AND name = ?`, o.bucket, o.key, o.version, in.AnnotationName)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.DeleteObjectAnnotationOutput{ObjectVersionId: o.reported}, nil
}

// ListObjectAnnotations lists a version's annotations in name order, optionally only those
// with a prefix, paging by continuation token.
func (s *Service) ListObjectAnnotations(ctx context.Context, in *gen.ListObjectAnnotationsRequest) (*gen.ListObjectAnnotationsOutput, error) {
	limit := int32(maxAnnotations)
	if in.MaxAnnotationResults != nil {
		limit = min(max(*in.MaxAnnotationResults, 0), maxAnnotations)
	}
	if len(in.AnnotationPrefix) > maxAnnotationName || !utf8.ValidString(in.AnnotationPrefix) {
		return nil, s3Error("InvalidPrefix", http.StatusBadRequest, "The specified annotation prefix is not valid.")
	}
	after := ""
	if in.ContinuationToken != "" {
		var err error
		if after, err = decodeToken(in.ContinuationToken); err != nil {
			return nil, invalidArgument("The continuation token provided is incorrect")
		}
	}
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	o, err := annotatedVersion(ctx, s.db, b, in.Key, in.VersionId, "")
	if err != nil {
		return nil, err
	}
	// A version has at most 1,000 annotations, so the prefix is applied here rather than
	// in SQL, whose text comparisons don't suit arbitrary prefixes.
	rows, err := s.db.QueryContext(ctx, `SELECT name, size, etag, checksum_algorithm, modified FROM object_annotations
		WHERE bucket = ? AND key = ? AND version = ? AND name > ? ORDER BY name`, o.bucket, o.key, o.version, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &gen.ListObjectAnnotationsOutput{Bucket: in.Bucket, Key: in.Key, AnnotationPrefix: in.AnnotationPrefix, ContinuationToken: in.ContinuationToken,
		MaxAnnotationResults: &limit, ObjectVersionId: o.reported}
	last := after
	for rows.Next() {
		var a annotation
		if err := rows.Scan(&a.name, &a.size, &a.etag, &a.checksumAlgorithm, &a.modified); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(a.name, in.AnnotationPrefix) {
			continue
		}
		if int32(len(out.Annotations)) == limit {
			out.NextContinuationToken = encodeToken(last)
			break
		}
		last = a.name
		size := a.size
		out.Annotations = append(out.Annotations, gen.AnnotationEntry{AnnotationName: a.name, ChecksumAlgorithm: []string{a.checksumAlgorithm}, ETag: a.quotedETag(),
			LastModified: a.lastModified(), Size: &size})
	}
	count := int32(len(out.Annotations))
	out.AnnotationCount = &count
	return out, rows.Err()
}
