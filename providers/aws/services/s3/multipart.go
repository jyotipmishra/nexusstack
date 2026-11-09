package s3

import (
	"context"
	"crypto/md5" //nolint:gosec // S3 multipart ETags are MD5s of the parts' MD5s.
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const (
	// minPartSize is the smallest every part but the last may be.
	minPartSize       = 5 << 20
	maxPartSize       = 5 << 30
	defaultMaxParts   = 1000
	defaultMaxUploads = 1000
	checksumComposite = "COMPOSITE"
)

// multipartChecksums are the algorithms a multipart upload can use.
var multipartChecksums = []string{"CRC32", "CRC32C", "CRC64NVME", "SHA1", "SHA256"}

// storedSettings is settings as JSON, for uploads in progress.
type storedSettings struct {
	ContentType, StorageClass, SSE, KMSKey, ACL string
	Headers                                     objectHeaders
	Metadata                                    map[string]string
	Tags                                        []gen.Tag
	LockMode, LegalHold                         string    `json:",omitempty"`
	LockUntil                                   time.Time `json:",omitzero"`
}

type multipartUpload struct {
	id, bucket, key         string
	initiated               int64
	settings                settings
	algorithm, checksumType string
}

func noSuchUpload(id string) error {
	e := gen.NewNoSuchUploadError("The specified upload does not exist. The upload ID may be invalid, or the upload may have been aborted or completed.")
	e.Fields = map[string]any{"UploadId": id}
	return e
}

// findUpload looks up an upload in progress for a key.
func findUpload(ctx context.Context, q querier, bucket, key, id string) (multipartUpload, error) {
	u := multipartUpload{id: id, bucket: bucket, key: key}
	var stored string
	err := q.QueryRowContext(ctx, `SELECT initiated, settings, checksum_algorithm, checksum_type FROM uploads WHERE id = ? AND bucket = ? AND key = ?`,
		id, bucket, key).Scan(&u.initiated, &stored, &u.algorithm, &u.checksumType)
	if errors.Is(err, sql.ErrNoRows) {
		return u, noSuchUpload(id)
	}
	if err != nil {
		return u, err
	}
	var st storedSettings
	if err := json.Unmarshal([]byte(stored), &st); err != nil {
		return u, err
	}
	u.settings = settings{contentType: st.ContentType, storageClass: st.StorageClass, sse: st.SSE, kmsKey: st.KMSKey, acl: st.ACL,
		headers: st.Headers, metadata: st.Metadata, tags: st.Tags, lock: objectLock{mode: st.LockMode, until: st.LockUntil, legalHold: st.LegalHold}}
	return u, nil
}

// multipartChecksum decides an upload's checksum algorithm and type. Without one, S3 uses
// CRC64NVME over the whole object. CRCs can cover the whole object or be composites of the
// parts' checksums, SHAs only composites.
func multipartChecksum(algorithm, checksumType string) (string, string, error) {
	algorithm = strings.ToUpper(algorithm)
	switch {
	case checksumType != "" && checksumType != checksumComposite && checksumType != checksumFull:
		return "", "", invalidChecksum("Value for x-amz-checksum-type header is invalid.")
	case algorithm == "" && checksumType != "":
		return "", "", invalidChecksum("The x-amz-checksum-type header can only be used with the x-amz-checksum-algorithm header.")
	case algorithm == "":
		return defaultChecksum, checksumFull, nil
	case !slices.Contains(multipartChecksums, algorithm):
		return "", "", invalidChecksum("Checksum algorithm provided is unsupported. Please try again with any of the valid types: [CRC32, CRC32C, CRC64NVME, SHA1, SHA256]")
	case checksumType == checksumFull && strings.HasPrefix(algorithm, "SHA"):
		return "", "", invalidChecksum("The FULL_OBJECT checksum type cannot be used with the " + strings.ToLower(algorithm) + " checksum algorithm.")
	case checksumType == checksumComposite && algorithm == "CRC64NVME":
		return "", "", invalidChecksum("The COMPOSITE checksum type cannot be used with the crc64nvme checksum algorithm.")
	case checksumType == "" && algorithm == "CRC64NVME":
		checksumType = checksumFull
	case checksumType == "":
		checksumType = checksumComposite
	}
	return algorithm, checksumType, nil
}

// CreateMultipartUpload starts an upload in parts.
func (s *Service) CreateMultipartUpload(ctx context.Context, in *gen.CreateMultipartUploadRequest) (*gen.CreateMultipartUploadOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	opts := writeOptions{
		acl: in.ACL, grants: in.GrantFullControl + in.GrantRead + in.GrantReadACP + in.GrantWriteACP, storageClass: in.StorageClass,
		sse: in.ServerSideEncryption, kmsKey: in.SSEKMSKeyId, sseCustomer: in.SSECustomerAlgorithm + in.SSECustomerKey, tagging: in.Tagging,
		lockMode: in.ObjectLockMode, lockHold: in.ObjectLockLegalHoldStatus, lockUntil: in.ObjectLockRetainUntilDate, metadata: in.Metadata,
		now: s.clock.Now(),
	}
	if err := firstError(checkKey(in.Key), checkWrite(b, opts)); err != nil {
		return nil, err
	}
	algorithm, checksumType, err := multipartChecksum(in.ChecksumAlgorithm, in.ChecksumType)
	if err != nil {
		return nil, err
	}
	st := settingsOf(b, opts, in.ContentType, objectHeaders{CacheControl: in.CacheControl, ContentDisposition: in.ContentDisposition,
		ContentEncoding: in.ContentEncoding, ContentLanguage: in.ContentLanguage, Expires: in.Expires, WebsiteRedirectLocation: in.WebsiteRedirectLocation})
	stored, _ := json.Marshal(storedSettings{ContentType: st.contentType, StorageClass: st.storageClass, SSE: st.sse, KMSKey: st.kmsKey, ACL: st.acl,
		Headers: st.headers, Metadata: st.metadata, Tags: st.tags, LockMode: st.lock.mode, LockUntil: st.lock.until, LegalHold: st.lock.legalHold}) // Settings hold only strings and a time.
	id := rand.Text() + rand.Text()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO uploads (id, bucket, key, initiated, settings, checksum_algorithm, checksum_type) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, in.Bucket, in.Key, s.nowMillis(), string(stored), algorithm, checksumType); err != nil {
		return nil, err
	}
	return &gen.CreateMultipartUploadOutput{Bucket: in.Bucket, Key: in.Key, UploadId: id, ChecksumAlgorithm: algorithm, ChecksumType: checksumType,
		ServerSideEncryption: st.sse, SSEKMSKeyId: st.kmsKey}, nil
}

func checkPartNumber(n *int32) error {
	if n == nil || *n < 1 || *n > maxParts {
		return invalidArgument("Part number must be an integer between 1 and 10000, inclusive")
	}
	return nil
}

// savePart stores a part, replacing one with the same number, if the upload is still in
// progress when its contents have arrived.
func (s *Service) savePart(ctx context.Context, u multipartUpload, p part) error {
	return store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := findUpload(ctx, tx, u.bucket, u.key, u.id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO upload_parts (upload, number, blob, size, etag, checksum, modified) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			u.id, p.number, p.blob, p.size, p.etag, p.checksum, p.modified)
		return err
	})
}

// fillChecksum sets the output member for an algorithm.
func fillChecksum(algorithm, value string, crc32, crc32c, crc64nvme, sha1, sha256 *string) {
	targets := map[string]*string{"CRC32": crc32, "CRC32C": crc32c, "CRC64NVME": crc64nvme, "SHA1": sha1, "SHA256": sha256}
	*targets[algorithm] = value
}

// UploadPart stores one part of a multipart upload.
func (s *Service) UploadPart(ctx context.Context, in *gen.UploadPartRequest) (*gen.UploadPartOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	switch {
	case in.SSECustomerAlgorithm+in.SSECustomerKey != "":
		return nil, awserr.Unsupported("Server-side encryption with customer keys")
	case in.ContentLength != nil && *in.ContentLength > maxPartSize:
		return nil, s3Error("EntityTooLarge", http.StatusBadRequest, "Your proposed upload exceeds the maximum allowed size")
	}
	if err := checkPartNumber(in.PartNumber); err != nil {
		return nil, err
	}
	u, err := findUpload(ctx, s.db, in.Bucket, in.Key, in.UploadId)
	if err != nil {
		return nil, err
	}
	r, err := s.receive(ctx, upload{body: in.Body, contentMD5: in.ContentMD5, declaredAlgorithm: in.ChecksumAlgorithm, fallback: u.algorithm,
		checksums: checksumValues{"CRC32": in.ChecksumCRC32, "CRC32C": in.ChecksumCRC32C, "CRC64NVME": in.ChecksumCRC64NVME,
			"SHA1": in.ChecksumSHA1, "SHA256": in.ChecksumSHA256}})
	if err != nil {
		return nil, err
	}
	p := part{number: *in.PartNumber, blob: r.ref.SHA256, size: r.ref.Size, etag: r.ref.MD5, checksum: r.checksum, modified: s.nowMillis()}
	if err := s.savePart(ctx, u, p); err != nil {
		return nil, err
	}
	out := &gen.UploadPartOutput{ETag: `"` + p.etag + `"`, ServerSideEncryption: u.settings.sse, SSEKMSKeyId: u.settings.kmsKey}
	fillChecksum(u.algorithm, p.checksum, &out.ChecksumCRC32, &out.ChecksumCRC32C, &out.ChecksumCRC64NVME, &out.ChecksumSHA1, &out.ChecksumSHA256)
	return out, nil
}

// copyRange reads x-amz-copy-source-range, which must name bytes inside the source.
func copyRange(header string, size int64) (byteRange, error) {
	if header == "" {
		return byteRange{start: 0, end: size - 1}, nil
	}
	first, last, ok := strings.Cut(strings.TrimPrefix(header, "bytes="), "-")
	start, err1 := strconv.ParseInt(first, 10, 64)
	end, err2 := strconv.ParseInt(last, 10, 64)
	switch {
	case !strings.HasPrefix(header, "bytes=") || !ok || err1 != nil || err2 != nil || start < 0 || end < start:
		return byteRange{}, invalidArgument("The x-amz-copy-source-range value must be of the form bytes=first-last where first and last are the zero-based offsets of the first and last bytes to copy")
	case end >= size:
		return byteRange{}, invalidRange(header, size)
	}
	return byteRange{start: start, end: end}, nil
}

// UploadPartCopy stores a part copied from all or part of an existing object.
func (s *Service) UploadPartCopy(ctx context.Context, in *gen.UploadPartCopyRequest) (*gen.UploadPartCopyOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := checkPartNumber(in.PartNumber); err != nil {
		return nil, err
	}
	u, err := findUpload(ctx, s.db, in.Bucket, in.Key, in.UploadId)
	if err != nil {
		return nil, err
	}
	srcBucket, srcKey, srcVersion, err := parseCopySource(in.CopySource)
	if err != nil {
		return nil, err
	}
	srcB, err := s.findBucket(ctx, srcBucket, in.ExpectedSourceBucketOwner, true)
	if err != nil {
		return nil, err
	}
	src, err := copySource(ctx, s.db, srcB, srcKey, srcVersion)
	switch {
	case err != nil:
		return nil, err
	case slices.Contains(archived, src.storageClass):
		return nil, gen.NewInvalidObjectStateError("Operation is not valid for the source object's storage class")
	}
	if err := (readConditions{ifMatch: in.CopySourceIfMatch, ifNoneMatch: in.CopySourceIfNoneMatch, ifModifiedSince: in.CopySourceIfModifiedSince,
		ifUnmodifiedSince: in.CopySourceIfUnmodifiedSince}).check(src); err != nil {
		return nil, preconditionFailed("x-amz-copy-source-If-Match")
	}
	rng, err := copyRange(in.CopySourceRange, src.size)
	switch {
	case err != nil:
		return nil, err
	case rng.length() > maxPartSize:
		return nil, invalidRequest("The specified copy source is larger than the maximum allowable size for a copy source: 5368709120")
	}
	if err := loadParts(ctx, s.db, &src); err != nil {
		return nil, err
	}
	body, err := s.open(src, rng)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	h := checksums[u.algorithm]()
	ref, err := s.blobs.Put(io.TeeReader(body, h))
	if err != nil {
		return nil, err
	}
	p := part{number: *in.PartNumber, blob: ref.SHA256, size: ref.Size, etag: ref.MD5, checksum: encodeSum(h), modified: s.nowMillis()}
	if err := s.savePart(ctx, u, p); err != nil {
		return nil, err
	}
	modified := time.UnixMilli(p.modified).UTC()
	result := &gen.CopyPartResult{ETag: `"` + p.etag + `"`, LastModified: &modified}
	fillChecksum(u.algorithm, p.checksum, &result.ChecksumCRC32, &result.ChecksumCRC32C, &result.ChecksumCRC64NVME, &result.ChecksumSHA1, &result.ChecksumSHA256)
	return &gen.UploadPartCopyOutput{CopyPartResult: result, ServerSideEncryption: u.settings.sse, SSEKMSKeyId: u.settings.kmsKey,
		CopySourceVersionId: reportedVersion(srcB.versioning, src.version)}, nil
}

// uploadParts reads an upload's parts, in order.
func uploadParts(ctx context.Context, q querier, id string, after int32, limit int) ([]part, error) {
	rows, err := q.QueryContext(ctx, `SELECT number, blob, size, etag, checksum, modified FROM upload_parts
		WHERE upload = ? AND number > ? ORDER BY number LIMIT ?`, id, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parts []part
	for rows.Next() {
		var p part
		if err := rows.Scan(&p.number, &p.blob, &p.size, &p.etag, &p.checksum, &p.modified); err != nil {
			return nil, err
		}
		parts = append(parts, p)
	}
	return parts, rows.Err()
}

func invalidPart(id string, number int32, message string) error {
	e := s3Error("InvalidPart", http.StatusBadRequest, message)
	e.Fields = map[string]any{"UploadId": id, "PartNumber": number}
	return e
}

// chooseParts matches the parts a completion lists against those uploaded.
func chooseParts(u multipartUpload, listed []gen.CompletedPart, uploaded []part) ([]part, error) {
	if len(listed) == 0 {
		return nil, invalidRequest("You must specify at least one part")
	}
	byNumber := map[int32]part{}
	for _, p := range uploaded {
		byNumber[p.number] = p
	}
	var chosen []part
	for i, c := range listed {
		if c.PartNumber == nil {
			return nil, malformedXML()
		}
		number := *c.PartNumber
		if i > 0 && number <= chosen[i-1].number {
			return nil, s3Error("InvalidPartOrder", http.StatusBadRequest, "The list of parts was not in ascending order. Parts must be ordered by part number.")
		}
		p, ok := byNumber[number]
		if !ok || strings.Trim(c.ETag, `"`) != p.etag {
			return nil, invalidPart(u.id, number, "One or more of the specified parts could not be found. The part may not have been uploaded, or the specified entity tag may not match the part's entity tag.")
		}
		listedChecksums := map[string]string{"CRC32": c.ChecksumCRC32, "CRC32C": c.ChecksumCRC32C, "CRC64NVME": c.ChecksumCRC64NVME, "SHA1": c.ChecksumSHA1, "SHA256": c.ChecksumSHA256}
		if given := listedChecksums[u.algorithm]; given != "" && given != p.checksum {
			return nil, invalidPart(u.id, number, "The upload was created using a "+strings.ToLower(u.algorithm)+" checksum. The complete request specified a checksum that doesn't match the part.")
		}
		chosen = append(chosen, p)
	}
	for _, p := range chosen[:len(chosen)-1] {
		if p.size < minPartSize {
			e := s3Error("EntityTooSmall", http.StatusBadRequest, "Your proposed upload is smaller than the minimum allowed object size.")
			e.Fields = map[string]any{"ProposedSize": p.size, "MinSizeAllowed": minPartSize, "PartNumber": p.number, "ETag": p.etag}
			return nil, e
		}
	}
	return chosen, nil
}

// multipartETag is S3's ETag for an object made of parts: the MD5 of the parts' MD5s,
// then the number of parts.
func multipartETag(parts []part) string {
	h := md5.New() //nolint:gosec // See the import.
	for _, p := range parts {
		sum, _ := hex.DecodeString(p.etag) // Part ETags are always hex MD5s.
		h.Write(sum)
	}
	return hex.EncodeToString(h.Sum(nil)) + "-" + strconv.Itoa(len(parts))
}

// CompleteMultipartUpload assembles an object from uploaded parts. The parts' contents
// aren't copied: the object refers to them.
func (s *Service) CompleteMultipartUpload(ctx context.Context, in *gen.CompleteMultipartUploadRequest) (*gen.CompleteMultipartUploadOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	conditions := writeConditions{ifMatch: in.IfMatch, ifNoneMatch: in.IfNoneMatch}
	if err := checkWriteConditions(conditions); err != nil {
		return nil, err
	}
	u, err := findUpload(ctx, s.db, in.Bucket, in.Key, in.UploadId)
	if err != nil {
		return nil, err
	}
	if in.ChecksumType != "" && in.ChecksumType != u.checksumType {
		return nil, invalidChecksum("The upload was created using the " + u.checksumType + " checksum mode. The complete request must use the same checksum mode.")
	}
	uploaded, err := uploadParts(ctx, s.db, u.id, 0, maxParts)
	if err != nil {
		return nil, err
	}
	var listed []gen.CompletedPart
	if in.MultipartUpload != nil {
		listed = in.MultipartUpload.Parts
	}
	parts, err := chooseParts(u, listed, uploaded)
	if err != nil {
		return nil, err
	}
	o := object{bucket: in.Bucket, key: in.Key, version: nullVersion, etag: multipartETag(parts), modified: s.nowMillis(), parts: parts,
		partCount: int32(len(parts)), contentType: u.settings.contentType, headers: u.settings.headers, metadata: u.settings.metadata,
		storageClass: u.settings.storageClass, sse: u.settings.sse, kmsKey: u.settings.kmsKey, acl: u.settings.acl, tags: u.settings.tags, lock: u.settings.lock,
		checksumAlgorithm: u.algorithm, checksumType: u.checksumType}
	for _, p := range parts {
		o.size += p.size
	}
	if in.MpuObjectSize != nil && *in.MpuObjectSize != o.size {
		return nil, invalidRequest("The provided 'x-amz-mp-object-size' header value does not match what was computed.")
	}
	if o.checksum, err = s.multipartChecksumValue(o); err != nil {
		return nil, err
	}
	given := map[string]string{"CRC32": in.ChecksumCRC32, "CRC32C": in.ChecksumCRC32C, "CRC64NVME": in.ChecksumCRC64NVME, "SHA1": in.ChecksumSHA1, "SHA256": in.ChecksumSHA256}
	if value := given[u.algorithm]; value != "" && value != o.checksum {
		return nil, badDigest(u.algorithm)
	}
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		if o, err = s.saveTx(ctx, tx, o, conditions, "ObjectCreated:CompleteMultipartUpload"); err != nil {
			return err
		}
		removed, err := deleteUpload(ctx, tx, u.id)
		if err == nil && !removed {
			err = noSuchUpload(u.id) // Completed or aborted by another request meanwhile.
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	out := &gen.CompleteMultipartUploadOutput{Bucket: o.bucket, Key: o.key, ETag: o.quotedETag(), Location: "/" + o.bucket + "/" + o.key,
		ChecksumType: o.checksumType, ServerSideEncryption: o.sse, SSEKMSKeyId: o.kmsKey, VersionId: o.reported}
	fillChecksum(o.checksumAlgorithm, o.checksum, &out.ChecksumCRC32, &out.ChecksumCRC32C, &out.ChecksumCRC64NVME, &out.ChecksumSHA1, &out.ChecksumSHA256)
	return out, nil
}

// multipartChecksumValue is a completed object's checksum. A composite checksum is the
// checksum of the parts' checksums, then the number of parts. A full one covers the
// contents, so they're read again.
func (s *Service) multipartChecksumValue(o object) (string, error) {
	if o.checksumType == checksumFull {
		return s.checksumOf(o, o.checksumAlgorithm)
	}
	h := checksums[o.checksumAlgorithm]()
	for _, p := range o.parts {
		sum, _ := base64.StdEncoding.DecodeString(p.checksum) // Part checksums are always valid base64.
		h.Write(sum)
	}
	return encodeSum(h) + "-" + strconv.Itoa(len(o.parts)), nil
}

// deleteUpload removes an upload and its parts, reporting whether it was there.
func deleteUpload(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	if _, err := tx.ExecContext(ctx, `DELETE FROM upload_parts WHERE upload = ?`, id); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM uploads WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// AbortMultipartUpload discards an upload and its parts.
func (s *Service) AbortMultipartUpload(ctx context.Context, in *gen.AbortMultipartUploadRequest) (*gen.AbortMultipartUploadOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		u, err := findUpload(ctx, tx, in.Bucket, in.Key, in.UploadId)
		if err != nil {
			return err
		}
		if t := in.IfMatchInitiatedTime; t != nil && !time.UnixMilli(u.initiated).Truncate(time.Second).Equal(t.Truncate(time.Second)) {
			return preconditionFailed("x-amz-if-match-initiated-time")
		}
		_, err = deleteUpload(ctx, tx, u.id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.AbortMultipartUploadOutput{}, nil
}

func pageSize(n *int32, what string, limit int) (int, error) {
	switch {
	case n == nil:
		return limit, nil
	case *n < 0:
		return 0, invalidArgument(what + " cannot be negative")
	}
	return min(int(*n), limit), nil
}

// ListParts lists an upload's parts.
func (s *Service) ListParts(ctx context.Context, in *gen.ListPartsRequest) (*gen.ListPartsOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	limit, err := pageSize(in.MaxParts, "max-parts", defaultMaxParts)
	if err != nil {
		return nil, err
	}
	var after int64
	if in.PartNumberMarker != "" {
		if after, err = strconv.ParseInt(in.PartNumberMarker, 10, 32); err != nil || after < 0 {
			return nil, invalidArgument("Unable to parse PartNumberMarker parameter")
		}
	}
	u, err := findUpload(ctx, s.db, in.Bucket, in.Key, in.UploadId)
	if err != nil {
		return nil, err
	}
	parts, err := uploadParts(ctx, s.db, u.id, int32(after), limit+1)
	if err != nil {
		return nil, err
	}
	truncated := len(parts) > limit
	parts = parts[:min(len(parts), limit)]
	owner := canonicalID(b.account)
	n := int32(limit)
	out := &gen.ListPartsOutput{Bucket: in.Bucket, Key: in.Key, UploadId: u.id, MaxParts: &n, IsTruncated: &truncated, PartNumberMarker: in.PartNumberMarker,
		Initiator: &gen.Initiator{ID: owner}, Owner: &gen.Owner{ID: owner}, StorageClass: u.settings.storageClass,
		ChecksumAlgorithm: u.algorithm, ChecksumType: u.checksumType}
	for _, p := range parts {
		modified := time.UnixMilli(p.modified).UTC()
		entry := gen.Part{PartNumber: &p.number, ETag: `"` + p.etag + `"`, Size: &p.size, LastModified: &modified}
		fillChecksum(u.algorithm, p.checksum, &entry.ChecksumCRC32, &entry.ChecksumCRC32C, &entry.ChecksumCRC64NVME, &entry.ChecksumSHA1, &entry.ChecksumSHA256)
		out.Parts = append(out.Parts, entry)
	}
	if truncated {
		out.NextPartNumberMarker = strconv.Itoa(int(parts[len(parts)-1].number))
	}
	return out, nil
}

// ListMultipartUploads lists a bucket's uploads in progress, by key and then by when they
// started.
func (s *Service) ListMultipartUploads(ctx context.Context, in *gen.ListMultipartUploadsRequest) (*gen.ListMultipartUploadsOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	enc, err := newEncoder(in.EncodingType)
	if err != nil {
		return nil, err
	}
	limit, err := pageSize(in.MaxUploads, "max-uploads", defaultMaxUploads)
	if err != nil {
		return nil, err
	}
	// The upload marker applies only with a key marker. Without one that matches, the
	// listing starts after the key marker's uploads.
	var markerInitiated int64 = 1<<63 - 1
	markerID := ""
	if in.KeyMarker != "" && in.UploadIdMarker != "" {
		if u, err := findUpload(ctx, s.db, in.Bucket, in.KeyMarker, in.UploadIdMarker); err == nil {
			markerInitiated, markerID = u.initiated, u.id
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, key, initiated, settings, checksum_algorithm, checksum_type FROM uploads
		WHERE bucket = ? AND substr(key, 1, length(?)) = ?
		AND (key > ? OR key = ? AND (initiated > ? OR initiated = ? AND id > ?))
		ORDER BY key, initiated, id`, in.Bucket, in.Prefix, in.Prefix, in.KeyMarker, in.KeyMarker, markerInitiated, markerInitiated, markerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owner := canonicalID(b.account)
	n := int32(limit)
	out := &gen.ListMultipartUploadsOutput{Bucket: in.Bucket, Prefix: enc.encode(in.Prefix), Delimiter: enc.encode(in.Delimiter), KeyMarker: enc.encode(in.KeyMarker),
		UploadIdMarker: in.UploadIdMarker, MaxUploads: &n, EncodingType: in.EncodingType}
	truncated := false
	count := 0
	lastPrefix := ""
	for rows.Next() {
		var id, key, stored, algorithm, checksumType string
		var initiated int64
		if err := rows.Scan(&id, &key, &initiated, &stored, &algorithm, &checksumType); err != nil {
			return nil, err
		}
		prefix := ""
		if i := strings.Index(key[len(in.Prefix):], in.Delimiter); in.Delimiter != "" && i >= 0 {
			prefix = key[:len(in.Prefix)+i+len(in.Delimiter)]
		}
		if prefix != "" && (prefix == lastPrefix || prefix <= in.KeyMarker) {
			continue // Rolled up into a common prefix already listed.
		}
		if count == limit {
			truncated = true
			break
		}
		count++
		if prefix != "" {
			lastPrefix = prefix
			out.CommonPrefixes = append(out.CommonPrefixes, gen.CommonPrefix{Prefix: enc.encode(prefix)})
			out.NextKeyMarker, out.NextUploadIdMarker = enc.encode(prefix), ""
			continue
		}
		var st storedSettings
		if err := json.Unmarshal([]byte(stored), &st); err != nil {
			return nil, err
		}
		when := time.UnixMilli(initiated).UTC()
		out.Uploads = append(out.Uploads, gen.MultipartUpload{Key: enc.encode(key), UploadId: id, Initiated: &when, StorageClass: st.StorageClass,
			Initiator: &gen.Initiator{ID: owner}, Owner: &gen.Owner{ID: owner}, ChecksumAlgorithm: algorithm, ChecksumType: checksumType})
		out.NextKeyMarker, out.NextUploadIdMarker = enc.encode(key), id
	}
	out.IsTruncated = &truncated
	if !truncated {
		out.NextKeyMarker, out.NextUploadIdMarker = "", ""
	}
	return out, rows.Err()
}
