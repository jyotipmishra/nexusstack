package s3

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/blob"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const (
	maxKeyLength    = 1024
	maxMetadataSize = 2 << 10
	maxObjectTags   = 10
	maxCopySize     = 5 << 30
	defaultClass    = "STANDARD"
	defaultSSE      = "AES256"
	defaultType     = "binary/octet-stream"
	nullVersion     = "null"
	checksumFull    = "FULL_OBJECT"
	maxParts        = 10000
)

var (
	storageClasses = []string{"STANDARD", "REDUCED_REDUNDANCY", "STANDARD_IA", "ONEZONE_IA", "INTELLIGENT_TIERING", "GLACIER", "DEEP_ARCHIVE", "GLACIER_IR", "SNOW"}
	// archived classes can't be read until they're restored.
	archived   = []string{"GLACIER", "DEEP_ARCHIVE"}
	objectACLs = []string{"private", "public-read", "public-read-write", "authenticated-read", "aws-exec-read", "bucket-owner-read", "bucket-owner-full-control"}
)

// objectHeaders are the stored HTTP headers an object is served with.
type objectHeaders struct {
	CacheControl            string `json:",omitempty"`
	ContentDisposition      string `json:",omitempty"`
	ContentEncoding         string `json:",omitempty"`
	ContentLanguage         string `json:",omitempty"`
	Expires                 string `json:",omitempty"`
	WebsiteRedirectLocation string `json:",omitempty"`
}

type object struct {
	bucket, key, version string
	blob                 string
	size                 int64
	etag                 string // The MD5 in hex, without quotes.
	modified             int64
	contentType          string
	headers              objectHeaders
	metadata             map[string]string
	storageClass         string
	checksumAlgorithm    string
	checksum             string
	sse, kmsKey          string
	acl                  string
	tags                 []gen.Tag
	checksumType         string
	partCount            int32
	// parts are a multipart object's parts, in order. They're loaded when a read needs them.
	parts []part
	// seq orders a key's versions: the highest is the latest.
	seq          int64
	deleteMarker bool
	// reported is the version ID responses about this object carry, if any.
	reported string
	// lock is the version's Object Lock state, kept apart from the object's row. Writes
	// save it, and reads that need it load it.
	lock objectLock
	// replication is the version's replication status, kept apart like its lock.
	replication string
	// restore is the version's restored copy, if it's archived and being restored.
	restore objectRestore
}

// part is one part of a multipart object or upload, stored as its own blob.
type part struct {
	number   int32
	blob     string
	size     int64
	etag     string
	checksum string
	modified int64
}

const objectColumns = `bucket, key, version, blob, size, etag, modified, content_type, headers, metadata, storage_class, checksum_algorithm, checksum, sse, kms_key, acl, tags, checksum_type, parts, seq, delete_marker`

type scanner interface{ Scan(dest ...any) error }

func scanObject(row scanner) (object, error) {
	var o object
	var headers, metadata, tags string
	err := row.Scan(&o.bucket, &o.key, &o.version, &o.blob, &o.size, &o.etag, &o.modified, &o.contentType, &headers, &metadata,
		&o.storageClass, &o.checksumAlgorithm, &o.checksum, &o.sse, &o.kmsKey, &o.acl, &tags, &o.checksumType, &o.partCount, &o.seq, &o.deleteMarker)
	if err != nil {
		return o, err
	}
	return o, errors.Join(json.Unmarshal([]byte(headers), &o.headers), json.Unmarshal([]byte(metadata), &o.metadata), json.Unmarshal([]byte(tags), &o.tags))
}

func (o object) quotedETag() string { return `"` + o.etag + `"` }

func (o object) lastModified() *time.Time {
	t := time.UnixMilli(o.modified).UTC()
	return &t
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// loadParts reads a multipart object's parts.
func loadParts(ctx context.Context, q querier, o *object) error {
	if o.partCount == 0 {
		return nil
	}
	rows, err := q.QueryContext(ctx, `SELECT number, blob, size, etag, checksum FROM object_parts
		WHERE bucket = ? AND key = ? AND version = ? ORDER BY number`, o.bucket, o.key, o.version)
	if err != nil {
		return err
	}
	defer rows.Close()
	o.parts = nil
	for rows.Next() {
		var p part
		if err := rows.Scan(&p.number, &p.blob, &p.size, &p.etag, &p.checksum); err != nil {
			return err
		}
		o.parts = append(o.parts, p)
	}
	return rows.Err()
}

// currentObject returns the latest version of a key, unless there's none or it's a delete
// marker.
func currentObject(ctx context.Context, q querier, bucket, key string) (object, bool, error) {
	o, found, err := findVersion(ctx, q, bucket, key, "")
	return o, found && !o.deleteMarker, err
}

func noSuchKey(key string) error {
	e := gen.NewNoSuchKeyError("The specified key does not exist.")
	e.Fields = map[string]any{"Key": key}
	return e
}

func preconditionFailed(condition string) error {
	e := s3Error("PreconditionFailed", http.StatusPreconditionFailed, "At least one of the pre-conditions you specified did not hold")
	e.Fields = map[string]any{"Condition": condition}
	return e
}

func invalidRequest(message string) error {
	return s3Error("InvalidRequest", http.StatusBadRequest, message)
}

func checkKey(key string) error {
	if len(key) > maxKeyLength {
		return s3Error("KeyTooLongError", http.StatusBadRequest, "Your key is too long")
	}
	return nil
}

// etagMatches reports whether an If-Match or If-None-Match list names an ETag.
func etagMatches(list, etag string) bool {
	for item := range strings.SplitSeq(list, ",") {
		item = strings.Trim(strings.TrimPrefix(strings.TrimSpace(item), "W/"), `"`)
		if item == "*" || item == etag {
			return true
		}
	}
	return false
}

// readConditions are the conditional request headers of a read.
type readConditions struct {
	ifMatch, ifNoneMatch               string
	ifModifiedSince, ifUnmodifiedSince *time.Time
}

// check applies conditions as HTTP specifies: a failed If-Match is 412 and a matched
// If-None-Match is 304, and each date check applies only without its ETag check.
func (c readConditions) check(o object) error {
	modified := time.UnixMilli(o.modified).Truncate(time.Second)
	switch {
	case c.ifMatch != "" && !etagMatches(c.ifMatch, o.etag):
		return preconditionFailed("If-Match")
	case c.ifMatch == "" && c.ifUnmodifiedSince != nil && modified.After(*c.ifUnmodifiedSince):
		return preconditionFailed("If-Unmodified-Since")
	case c.ifNoneMatch != "" && etagMatches(c.ifNoneMatch, o.etag):
		return notModified()
	case c.ifNoneMatch == "" && c.ifModifiedSince != nil && !modified.After(*c.ifModifiedSince):
		return notModified()
	}
	return nil
}

func notModified() error {
	return s3Error("NotModified", http.StatusNotModified, "Not Modified")
}

// settings are the stored attributes of a new object, other than its contents.
type settings struct {
	contentType, storageClass, sse, kmsKey, acl string
	headers                                     objectHeaders
	metadata                                    map[string]string
	tags                                        []gen.Tag
	lock                                        objectLock
}

// writeOptions are the request members that decide an object's settings, shared by the
// operations that create objects.
type writeOptions struct {
	acl, grants, storageClass, sse, kmsKey, sseCustomer, tagging string
	lockMode, lockHold                                           string
	lockUntil                                                    *time.Time
	metadata                                                     map[string]string
	now                                                          time.Time // When the write happens, which retention dates must follow.
}

// checkWrite validates the options of a write to a bucket.
func checkWrite(b bucket, o writeOptions) error {
	if o.storageClass != "" && !slices.Contains(storageClasses, o.storageClass) {
		return s3Error("InvalidStorageClass", http.StatusBadRequest, "The storage class you specified is not valid")
	}
	if o.acl != "" && !slices.Contains(objectACLs, o.acl) {
		return invalidArgument("The x-amz-acl header value " + o.acl + " isn't valid")
	}
	// Without ACLs, only those that give the bucket owner full control are accepted.
	if b.ownership == defaultOwnership && (o.grants != "" || o.acl != "" && o.acl != "private" && o.acl != "bucket-owner-full-control") {
		return s3Error("AccessControlListNotSupported", http.StatusBadRequest, "The bucket does not allow ACLs")
	}
	if slices.Contains(publicACLs, o.acl) && b.blocks(blockPublicACLs) {
		return publicACLsBlocked()
	}
	switch {
	case o.grants != "":
		return awserr.Unsupported("Grant headers")
	case o.sseCustomer != "":
		return awserr.Unsupported("Server-side encryption with customer keys")
	case o.sse != "" && o.sse != defaultSSE && o.sse != "aws:kms" && o.sse != "aws:kms:dsse":
		return invalidArgument("The encryption method specified is not supported")
	case o.kmsKey != "" && !strings.HasPrefix(o.sse, "aws:kms"):
		return invalidArgument("Server Side Encryption with AWS KMS managed key requires HTTP header x-amz-server-side-encryption : aws:kms")
	}
	if _, err := lockFor(b, o.lockMode, o.lockHold, o.lockUntil, o.now); err != nil {
		return err
	}
	size := 0
	for k, v := range o.metadata {
		size += len(k) + len(v)
	}
	if size > maxMetadataSize {
		return s3Error("MetadataTooLarge", http.StatusBadRequest, "Your metadata headers exceed the maximum allowed metadata size")
	}
	_, err := parseTagging(o.tagging)
	return err
}

// parseTagging reads tags sent as a query string, as x-amz-tagging sends them.
func parseTagging(text string) ([]gen.Tag, error) {
	if text == "" {
		return nil, nil
	}
	values, err := url.ParseQuery(text)
	if err != nil {
		return nil, s3Error("InvalidArgument", http.StatusBadRequest, "The header 'x-amz-tagging' shall be encoded as UTF-8 then URLEncoded URL query parameters without tag name duplicates.")
	}
	var tags []gen.Tag
	for key, list := range values {
		if len(list) > 1 {
			return nil, s3Error("InvalidTag", http.StatusBadRequest, "Cannot provide multiple Tags with the same key")
		}
		tags = append(tags, gen.Tag{Key: key, Value: list[0]})
	}
	return tags, checkObjectTags(tags)
}

// settingsOf turns validated write options into an object's settings. Without encryption
// headers, an object gets the bucket's default encryption.
func settingsOf(b bucket, o writeOptions, contentType string, headers objectHeaders) settings {
	tags, _ := parseTagging(o.tagging)                                // checkWrite has validated them.
	lock, _ := lockFor(b, o.lockMode, o.lockHold, o.lockUntil, o.now) // checkWrite has validated it.
	s := settings{contentType: contentType, storageClass: o.storageClass, sse: o.sse, kmsKey: o.kmsKey, acl: o.acl, headers: headers, metadata: o.metadata, tags: tags,
		lock: lock}
	if s.contentType == "" {
		s.contentType = defaultType
	}
	if s.storageClass == "" {
		s.storageClass = defaultClass
	}
	if s.sse == "" {
		s.sse, s.kmsKey = b.sse, b.kmsKey
	}
	if s.acl == "" {
		s.acl = defaultACL
	}
	if s.metadata == nil {
		s.metadata = map[string]string{}
	}
	return s
}

// upload is an object's contents as a request delivers them.
type upload struct {
	body              io.Reader
	contentMD5        string
	declaredAlgorithm string
	checksums         checksumValues
	contentEncoding   string
	// fallback is the algorithm used when the request names none.
	fallback string
	// limit, if set, is the most bytes the decoded contents may hold.
	limit int64
	// copy, if set, receives the decoded contents as they're stored, for checks on small
	// uploads that need to see them.
	copy io.Writer
}

// received is an upload once it's stored and checked.
type received struct {
	ref               blob.Ref
	checksumAlgorithm string
	checksum          string
}

// receive stores an upload's contents in the blob store, decoding aws-chunked bodies, and
// checks it against the digests and checksums the request declared.
func (s *Service) receive(ctx context.Context, u upload) (received, error) {
	headers := requestHeaders(ctx)
	md5Header, err := checkContentMD5(u.contentMD5)
	if err != nil {
		return received{}, err
	}
	chunked := isChunked(headers, u.contentEncoding)
	trailer := ""
	if chunked {
		trailer = headers.Get("X-Amz-Trailer")
	}
	fallback := u.fallback
	if fallback == "" {
		fallback = defaultChecksum
	}
	expect, err := chooseChecksum(u.declaredAlgorithm, u.checksums, trailer, fallback)
	if err == nil && u.fallback != "" && expect.algorithm != u.fallback {
		err = invalidChecksum("Checksum Type mismatch occurred, expected checksum Type: " + strings.ToLower(u.fallback) + ", actual checksum Type: " + strings.ToLower(expect.algorithm))
	}
	if err != nil {
		return received{}, err
	}
	body := u.body
	if body == nil {
		body = http.NoBody
	}
	var chunks *chunkedReader
	if chunked {
		chunks = newChunkedReader(body)
		body = chunks
	}
	if u.limit > 0 {
		// One byte more than the limit is enough to tell that the contents are too large.
		body = io.LimitReader(body, u.limit+1)
	}
	if u.copy != nil {
		body = io.TeeReader(body, u.copy)
	}
	h := checksums[expect.algorithm]()
	ref, err := s.blobs.Put(io.TeeReader(body, h))
	if err != nil {
		var tooLarge *http.MaxBytesError
		var e *awserr.Error
		switch {
		case errors.As(err, &tooLarge):
			return received{}, entityTooLarge()
		case errors.As(err, &e):
			return received{}, e
		}
		return received{}, err
	}
	if u.limit > 0 && ref.Size > u.limit {
		return received{}, entityTooLarge()
	}
	if chunked {
		if declared := headers.Get("X-Amz-Decoded-Content-Length"); declared != "" && declared != strconv.FormatInt(ref.Size, 10) {
			return received{}, incompleteBody()
		}
		if expect.trailer {
			if expect.value = chunks.trailer[checksumHeader(expect.algorithm)]; expect.value == "" {
				return received{}, invalidChecksum("The x-amz-trailer header named a checksum the trailer didn't contain")
			}
		}
	}
	got := encodeSum(h)
	if expect.value != "" && expect.value != got {
		return received{}, badDigest(expect.algorithm)
	}
	sum, _ := hex.DecodeString(ref.MD5) // The blob store always returns valid hex.
	if md5Header != "" && md5Header != base64.StdEncoding.EncodeToString(sum) {
		return received{}, s3Error("BadDigest", http.StatusBadRequest, "The Content-MD5 you specified did not match what we received.")
	}
	return received{ref: ref, checksumAlgorithm: expect.algorithm, checksum: got}, nil
}

func entityTooLarge() error {
	return s3Error("EntityTooLarge", http.StatusBadRequest, "Your proposed upload exceeds the maximum allowed size")
}

// writeConditions are the conditional headers of a write.
type writeConditions struct {
	ifMatch, ifNoneMatch string
}

func (c writeConditions) check(existing object, found bool) error {
	switch {
	case c.ifNoneMatch == "*" && found:
		return preconditionFailed("If-None-Match")
	case c.ifMatch != "" && !found:
		return noSuchKey(existing.key)
	case c.ifMatch != "" && !etagMatches(c.ifMatch, existing.etag):
		return preconditionFailed("If-Match")
	}
	return nil
}

func checkWriteConditions(c writeConditions) error {
	if c.ifNoneMatch != "" && c.ifNoneMatch != "*" {
		return s3Error("NotImplemented", http.StatusNotImplemented, "A header you provided implies functionality that is not implemented")
	}
	return nil
}

// save stores a new version of an object, once the bucket and the conditions are confirmed
// in the same transaction. It returns the object as saved, with its version.
func (s *Service) save(ctx context.Context, o object, c writeConditions, event string) (object, error) {
	var saved object
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		saved, err = s.saveTx(ctx, tx, o, c, event)
		return err
	})
	return saved, err
}

// saveTx is save within a transaction the caller manages. Without versioning, the new
// object replaces the null version. With it, the new one is added. The bucket's
// notifications hear of it as the event named.
func (s *Service) saveTx(ctx context.Context, tx *sql.Tx, o object, c writeConditions, event string) (object, error) {
	versioning, replication, err := bucketVersioning(ctx, tx, o.bucket)
	if err != nil {
		return o, err
	}
	existing, found, err := currentObject(ctx, tx, o.bucket, o.key)
	if err != nil {
		return o, err
	}
	existing.key = o.key
	if err := c.check(existing, found); err != nil {
		return o, err
	}
	o.version, o.deleteMarker = versionFor(versioning), false
	o, err = insertObject(ctx, tx, o)
	o.reported = reportedVersion(versioning, o.version)
	if err == nil {
		err = firstError(s.notify(ctx, tx, event, o), s.queueReplication(ctx, tx, replication, o))
	}
	return o, err
}

func deleteParts(ctx context.Context, tx *sql.Tx, bucket, key, version string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM object_parts WHERE bucket = ? AND key = ? AND version = ?`, bucket, key, version)
	return err
}

func newObject(bucket, key string, r received, st settings, now int64) object {
	return object{
		bucket: bucket, key: key, version: nullVersion, blob: r.ref.SHA256, size: r.ref.Size, etag: r.ref.MD5, modified: now,
		contentType: st.contentType, headers: st.headers, metadata: st.metadata, storageClass: st.storageClass,
		checksumAlgorithm: r.checksumAlgorithm, checksum: r.checksum, sse: st.sse, kmsKey: st.kmsKey, acl: st.acl, tags: st.tags,
		checksumType: checksumFull, lock: st.lock,
	}
}

// PutObject stores an object.
func (s *Service) PutObject(ctx context.Context, in *gen.PutObjectRequest) (*gen.PutObjectOutput, error) {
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
	conditions := writeConditions{ifMatch: in.IfMatch, ifNoneMatch: in.IfNoneMatch}
	switch {
	case in.WriteOffsetBytes != nil:
		return nil, awserr.Unsupported("Appending to objects")
	case in.ContentLength != nil && *in.ContentLength > maxObjectSize:
		return nil, entityTooLarge()
	}
	if err := firstError(checkKey(in.Key), checkWrite(b, opts), checkWriteConditions(conditions)); err != nil {
		return nil, err
	}
	// S3 requires an integrity check on uploads that set Object Lock.
	if in.ObjectLockMode != "" || in.ObjectLockLegalHoldStatus != "" || in.ObjectLockRetainUntilDate != nil {
		if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
			return nil, err
		}
	}
	r, err := s.receive(ctx, upload{body: in.Body, contentMD5: in.ContentMD5, declaredAlgorithm: in.ChecksumAlgorithm, contentEncoding: in.ContentEncoding,
		checksums: checksumValues{"CRC32": in.ChecksumCRC32, "CRC32C": in.ChecksumCRC32C, "CRC64NVME": in.ChecksumCRC64NVME, "SHA1": in.ChecksumSHA1,
			"SHA256": in.ChecksumSHA256, "MD5": in.ChecksumMD5, "SHA512": in.ChecksumSHA512, "XXHASH64": in.ChecksumXXHASH64,
			"XXHASH3": in.ChecksumXXHASH3, "XXHASH128": in.ChecksumXXHASH128}})
	if err != nil {
		return nil, err
	}
	headers := objectHeaders{CacheControl: in.CacheControl, ContentDisposition: in.ContentDisposition, ContentEncoding: withoutChunked(in.ContentEncoding),
		ContentLanguage: in.ContentLanguage, Expires: in.Expires, WebsiteRedirectLocation: in.WebsiteRedirectLocation}
	o, err := s.save(ctx, newObject(in.Bucket, in.Key, r, settingsOf(b, opts, in.ContentType, headers), s.nowMillis()), conditions, "ObjectCreated:Put")
	if err != nil {
		return nil, err
	}
	out := &gen.PutObjectOutput{ETag: o.quotedETag(), ServerSideEncryption: o.sse, SSEKMSKeyId: o.kmsKey, ChecksumType: o.checksumType, VersionId: o.reported}
	setChecksum(&out.ChecksumCRC32, &out.ChecksumCRC32C, &out.ChecksumCRC64NVME, &out.ChecksumSHA1, &out.ChecksumSHA256, &out.ChecksumMD5, &out.ChecksumSHA512, o)
	return out, nil
}

// firstError returns the first error, so a client sees one clear problem.
func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// setChecksum fills the output member for an object's checksum algorithm.
func setChecksum(crc32, crc32c, crc64nvme, sha1, sha256, md5, sha512 *string, o object) {
	targets := map[string]*string{"CRC32": crc32, "CRC32C": crc32c, "CRC64NVME": crc64nvme, "SHA1": sha1, "SHA256": sha256, "MD5": md5, "SHA512": sha512}
	if target, ok := targets[o.checksumAlgorithm]; ok {
		*target = o.checksum
	}
}

// readable finds an object for reading.
func (s *Service) readable(ctx context.Context, bucketName, key, version, expectedOwner, sseCustomer string) (object, error) {
	b, err := s.findBucket(ctx, bucketName, expectedOwner, false)
	if err != nil {
		return object{}, err
	}
	if sseCustomer != "" {
		return object{}, awserr.Unsupported("Server-side encryption with customer keys")
	}
	o, err := readVersion(ctx, s.db, b, key, version)
	o.reported = reportedVersion(b.versioning, o.version)
	return o, err
}

// byteRange is the part of an object a read returns. end is inclusive.
type byteRange struct {
	start, end int64
	partial    bool
}

func (r byteRange) length() int64 { return r.end - r.start + 1 }

func invalidRange(header string, size int64) error {
	e := s3Error("InvalidRange", http.StatusRequestedRangeNotSatisfiable, "The requested range is not satisfiable")
	e.Fields = map[string]any{"RangeRequested": header, "ActualObjectSize": size}
	return e
}

// chooseRange interprets a Range header or part number. As on S3, a range it can't parse,
// or one with several parts, is ignored and the whole object is returned.
func chooseRange(o object, header string, number *int32) (byteRange, error) {
	size := o.size
	whole := byteRange{start: 0, end: size - 1}
	if number != nil {
		// An object uploaded in one go has a single part: all of it.
		sizes := []int64{size}
		if len(o.parts) > 0 {
			sizes = nil
			for _, p := range o.parts {
				sizes = append(sizes, p.size)
			}
		}
		switch {
		case header != "":
			return whole, invalidRequest("Cannot specify both Range header and partNumber query parameter")
		case *number < 1 || *number > maxParts:
			return whole, invalidArgument("Part number must be an integer between 1 and 10000, inclusive")
		case int(*number) > len(sizes):
			return whole, s3Error("InvalidPartNumber", http.StatusRequestedRangeNotSatisfiable, "The requested partnumber is not satisfiable")
		}
		var start int64
		for _, n := range sizes[:*number-1] {
			start += n
		}
		return byteRange{start: start, end: start + sizes[*number-1] - 1, partial: size > 0}, nil
	}
	spec, ok := strings.CutPrefix(header, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return whole, nil
	}
	first, last, ok := strings.Cut(spec, "-")
	if !ok {
		return whole, nil
	}
	var r byteRange
	if first == "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n < 0 {
			return whole, nil
		}
		if n == 0 {
			return whole, invalidRange(header, size)
		}
		r = byteRange{start: max(0, size-n), end: size - 1}
	} else {
		start, err := strconv.ParseInt(first, 10, 64)
		if err != nil || start < 0 {
			return whole, nil
		}
		end := size - 1
		if last != "" {
			if end, err = strconv.ParseInt(last, 10, 64); err != nil || end < start {
				return whole, nil
			}
		}
		r = byteRange{start: start, end: min(end, size-1)}
	}
	if r.start >= size {
		return whole, invalidRange(header, size)
	}
	r.partial = true
	return r, nil
}

func expiresOverride(t *time.Time, stored string) string {
	if t == nil {
		return stored
	}
	return t.UTC().Format(http.TimeFormat)
}

func override(requested, stored string) string {
	if requested != "" {
		return requested
	}
	return stored
}

// open returns the part of an object's contents a read asked for. A multipart object's
// contents span its parts' blobs.
func (s *Service) open(o object, r byteRange) (io.ReadCloser, error) {
	pieces := o.parts
	if len(pieces) == 0 {
		pieces = []part{{blob: o.blob, size: o.size}}
	}
	var readers []io.Reader
	var files closers
	var offset int64
	for _, p := range pieces {
		from, to := max(r.start, offset), min(r.end, offset+p.size-1)
		offset += p.size
		if from > to {
			continue
		}
		f, err := s.blobs.Open(p.blob)
		if err != nil {
			_ = files.Close()
			return nil, err
		}
		files = append(files, f)
		readers = append(readers, io.NewSectionReader(f, from-(offset-p.size), to-from+1))
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(readers...), files}, nil
}

// closers closes several files as one.
type closers []io.Closer

func (c closers) Close() error {
	var errs []error
	for _, f := range c {
		errs = append(errs, f.Close())
	}
	return errors.Join(errs...)
}

// readObject finds and checks an object for GetObject and HeadObject.
func (s *Service) readObject(ctx context.Context, bucketName, key, version, expectedOwner, sseCustomer, rangeHeader string, part *int32, c readConditions) (object, byteRange, error) {
	o, err := s.readable(ctx, bucketName, key, version, expectedOwner, sseCustomer)
	if err != nil {
		return o, byteRange{}, err
	}
	if err := c.check(o); err != nil {
		return o, byteRange{}, err
	}
	if err := firstError(loadParts(ctx, s.db, &o), loadLock(ctx, s.db, &o), loadReplication(ctx, s.db, &o), loadRestore(ctx, s.db, &o)); err != nil {
		return o, byteRange{}, err
	}
	r, err := chooseRange(o, rangeHeader, part)
	return o, r, err
}

func contentRange(r byteRange, size int64) string {
	if !r.partial {
		return ""
	}
	return "bytes " + strconv.FormatInt(r.start, 10) + "-" + strconv.FormatInt(r.end, 10) + "/" + strconv.FormatInt(size, 10)
}

// partsCount is how many parts an object has: one, unless it was uploaded in parts.
func partsCount(o object) *int32 {
	n := max(int32(1), int32(len(o.parts)))
	return &n
}

func storageClassHeader(class string) string {
	if class == defaultClass {
		return "" // S3 leaves the header out for STANDARD.
	}
	return class
}

func tagCount(tags []gen.Tag) *int32 {
	if len(tags) == 0 {
		return nil
	}
	n := int32(len(tags))
	return &n
}

// GetObject returns an object's contents, or the range of them asked for.
func (s *Service) GetObject(ctx context.Context, in *gen.GetObjectRequest) (*gen.GetObjectOutput, error) {
	o, r, err := s.readObject(ctx, in.Bucket, in.Key, in.VersionId, in.ExpectedBucketOwner, in.SSECustomerAlgorithm+in.SSECustomerKey, in.Range, in.PartNumber,
		readConditions{ifMatch: in.IfMatch, ifNoneMatch: in.IfNoneMatch, ifModifiedSince: in.IfModifiedSince, ifUnmodifiedSince: in.IfUnmodifiedSince})
	if err != nil {
		return nil, err
	}
	if o.frozen(s.clock.Now()) {
		return nil, gen.NewInvalidObjectStateError("The operation is not valid for the object's storage class")
	}
	body, err := s.open(o, r)
	if err != nil {
		return nil, err
	}
	length := r.length()
	out := &gen.GetObjectOutput{
		AcceptRanges: "bytes", Body: body, ContentLength: &length, VersionId: o.reported, ContentRange: contentRange(r, o.size), ETag: o.quotedETag(),
		LastModified: o.lastModified(), Metadata: o.metadata, ServerSideEncryption: o.sse, SSEKMSKeyId: o.kmsKey,
		StorageClass: storageClassHeader(o.storageClass), TagCount: tagCount(o.tags), WebsiteRedirectLocation: o.headers.WebsiteRedirectLocation,
		ContentType:        override(in.ResponseContentType, o.contentType),
		CacheControl:       override(in.ResponseCacheControl, o.headers.CacheControl),
		ContentDisposition: override(in.ResponseContentDisposition, o.headers.ContentDisposition),
		ContentEncoding:    override(in.ResponseContentEncoding, o.headers.ContentEncoding),
		ContentLanguage:    override(in.ResponseContentLanguage, o.headers.ContentLanguage),
		Expires:            expiresOverride(in.ResponseExpires, o.headers.Expires),
	}
	out.ObjectLockMode, out.ObjectLockRetainUntilDate, out.ObjectLockLegalHoldStatus = o.lock.headers()
	out.ReplicationStatus, out.Restore = o.replication, o.restore.header()
	if in.PartNumber != nil {
		out.PartsCount = partsCount(o)
	}
	// A checksum covers the whole object, so a range read doesn't report it.
	if strings.EqualFold(in.ChecksumMode, "ENABLED") && !r.partial {
		out.ChecksumType = o.checksumType
		setChecksum(&out.ChecksumCRC32, &out.ChecksumCRC32C, &out.ChecksumCRC64NVME, &out.ChecksumSHA1, &out.ChecksumSHA256, &out.ChecksumMD5, &out.ChecksumSHA512, o)
	}
	return out, nil
}

// HeadObject reports an object's metadata without its contents.
func (s *Service) HeadObject(ctx context.Context, in *gen.HeadObjectRequest) (*gen.HeadObjectOutput, error) {
	o, r, err := s.readObject(ctx, in.Bucket, in.Key, in.VersionId, in.ExpectedBucketOwner, in.SSECustomerAlgorithm+in.SSECustomerKey, in.Range, in.PartNumber,
		readConditions{ifMatch: in.IfMatch, ifNoneMatch: in.IfNoneMatch, ifModifiedSince: in.IfModifiedSince, ifUnmodifiedSince: in.IfUnmodifiedSince})
	if err != nil {
		return nil, err
	}
	length := r.length()
	out := &gen.HeadObjectOutput{
		AcceptRanges: "bytes", ContentLength: &length, VersionId: o.reported, ContentRange: contentRange(r, o.size), ETag: o.quotedETag(),
		LastModified: o.lastModified(), Metadata: o.metadata, ServerSideEncryption: o.sse, SSEKMSKeyId: o.kmsKey,
		StorageClass: storageClassHeader(o.storageClass), TagCount: tagCount(o.tags), WebsiteRedirectLocation: o.headers.WebsiteRedirectLocation,
		ContentType:        override(in.ResponseContentType, o.contentType),
		CacheControl:       override(in.ResponseCacheControl, o.headers.CacheControl),
		ContentDisposition: override(in.ResponseContentDisposition, o.headers.ContentDisposition),
		ContentEncoding:    override(in.ResponseContentEncoding, o.headers.ContentEncoding),
		ContentLanguage:    override(in.ResponseContentLanguage, o.headers.ContentLanguage),
		Expires:            expiresOverride(in.ResponseExpires, o.headers.Expires),
	}
	out.ObjectLockMode, out.ObjectLockRetainUntilDate, out.ObjectLockLegalHoldStatus = o.lock.headers()
	out.ReplicationStatus, out.Restore = o.replication, o.restore.header()
	if in.PartNumber != nil {
		out.PartsCount = partsCount(o)
	}
	if strings.EqualFold(in.ChecksumMode, "ENABLED") && !r.partial {
		out.ChecksumType = o.checksumType
		setChecksum(&out.ChecksumCRC32, &out.ChecksumCRC32C, &out.ChecksumCRC64NVME, &out.ChecksumSHA1, &out.ChecksumSHA256, &out.ChecksumMD5, &out.ChecksumSHA512, o)
	}
	return out, nil
}

// deleteConditions are the conditional headers of a delete.
type deleteConditions struct {
	ifMatch  string
	modified *time.Time
	size     *int64
	// bypass lets a deletion through governance-mode retention, as
	// x-amz-bypass-governance-retention asks.
	bypass bool
	// expiry marks a deletion by a lifecycle rule, which notifications report as such.
	expiry bool
}

func (c deleteConditions) any() bool { return c.ifMatch != "" || c.modified != nil || c.size != nil }

func (c deleteConditions) check(o object, found bool) error {
	switch {
	case !c.any():
		return nil
	case !found:
		return noSuchKey(o.key)
	case c.ifMatch != "" && !etagMatches(c.ifMatch, o.etag):
		return preconditionFailed("If-Match")
	case c.modified != nil && !time.UnixMilli(o.modified).Truncate(time.Second).Equal(c.modified.Truncate(time.Second)):
		return preconditionFailed("x-amz-if-match-last-modified-time")
	case c.size != nil && *c.size != o.size:
		return preconditionFailed("x-amz-if-match-size")
	}
	return nil
}

// deletion is what a delete did: the version it removed or the delete marker it added.
type deletion struct {
	version string
	marker  bool
}

// deleteObject deletes a key or one of its versions. Naming a version removes it for good.
// Otherwise, without versioning the object is removed, and with it a delete marker becomes
// the latest version, replacing the null version when versioning is suspended.
func (s *Service) deleteObject(ctx context.Context, tx *sql.Tx, bucket, key, version string, c deleteConditions) (deletion, error) {
	versioning, replication, err := bucketVersioning(ctx, tx, bucket)
	if err != nil {
		return deletion{}, err
	}
	var o object
	var found bool
	if version != "" {
		o, found, err = findVersion(ctx, tx, bucket, key, version)
	} else {
		o, found, err = currentObject(ctx, tx, bucket, key)
	}
	if err != nil {
		return deletion{}, err
	}
	o.key = key
	if version != "" && !found && versioning == "" && version != nullVersion {
		return deletion{}, invalidArgument("Invalid version id specified")
	}
	if err := c.check(o, found); err != nil {
		return deletion{}, err
	}
	// A locked version can't be removed. A delete marker on top of it can be added.
	if version != "" && found {
		if err := loadLock(ctx, tx, &o); err != nil {
			return deletion{}, err
		}
		if o.lock.protects(s.clock.Now(), c.bypass) {
			return deletion{}, lockedError()
		}
	}
	event := "ObjectRemoved:"
	if c.expiry {
		event = "LifecycleExpiration:"
	}
	switch {
	case version != "":
		o.bucket, o.version = bucket, version
		d := deletion{version: reportedVersion(versioning, version), marker: found && o.deleteMarker}
		return d, firstError(removeVersion(ctx, tx, bucket, key, version), s.notify(ctx, tx, event+"Delete", o))
	case versioning == "":
		o.bucket, o.version = bucket, nullVersion
		return deletion{}, firstError(removeVersion(ctx, tx, bucket, key, nullVersion), s.notify(ctx, tx, event+"Delete", o))
	}
	marker, err := insertObject(ctx, tx, object{bucket: bucket, key: key, version: versionFor(versioning), deleteMarker: true, modified: s.nowMillis(),
		headers: objectHeaders{}, metadata: map[string]string{}})
	if err == nil {
		err = firstError(s.notify(ctx, tx, event+"DeleteMarkerCreated", marker), s.queueReplication(ctx, tx, replication, marker))
	}
	return deletion{version: marker.version, marker: true}, err
}

// DeleteObject deletes an object or one of its versions. Deleting a key that holds nothing
// succeeds, as on S3.
func (s *Service) DeleteObject(ctx context.Context, in *gen.DeleteObjectRequest) (*gen.DeleteObjectOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := checkVersionID(in.VersionId); err != nil {
		return nil, err
	}
	c := deleteConditions{ifMatch: in.IfMatch, modified: in.IfMatchLastModifiedTime, size: in.IfMatchSize,
		bypass: in.BypassGovernanceRetention != nil && *in.BypassGovernanceRetention}
	var d deletion
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		d, err = s.deleteObject(ctx, tx, in.Bucket, in.Key, in.VersionId, c)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := &gen.DeleteObjectOutput{VersionId: d.version}
	if d.marker {
		out.DeleteMarker = &d.marker
	}
	return out, nil
}

const maxDeleteObjects = 1000

// DeleteObjects deletes up to 1000 objects, reporting each one's outcome.
func (s *Service) DeleteObjects(ctx context.Context, in *gen.DeleteObjectsRequest) (*gen.DeleteObjectsOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if len(in.Delete.Objects) == 0 || len(in.Delete.Objects) > maxDeleteObjects {
		return nil, malformedXML()
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	out := &gen.DeleteObjectsOutput{}
	quiet := in.Delete.Quiet != nil && *in.Delete.Quiet
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, id := range in.Delete.Objects {
			c := deleteConditions{ifMatch: id.ETag, modified: id.LastModifiedTime, size: id.Size,
				bypass: in.BypassGovernanceRetention != nil && *in.BypassGovernanceRetention}
			err := checkVersionID(id.VersionId)
			var d deletion
			if err == nil {
				d, err = s.deleteObject(ctx, tx, in.Bucket, id.Key, id.VersionId, c)
			}
			var e *awserr.Error
			switch {
			case errors.As(err, &e):
				out.Errors = append(out.Errors, gen.Error{Key: id.Key, VersionId: id.VersionId, Code: e.Code(), Message: e.Message})
			case err != nil:
				return err
			case quiet:
			case d.marker && id.VersionId != "":
				out.Deleted = append(out.Deleted, gen.DeletedObject{Key: id.Key, VersionId: id.VersionId, DeleteMarker: &d.marker, DeleteMarkerVersionId: id.VersionId})
			case d.marker:
				out.Deleted = append(out.Deleted, gen.DeletedObject{Key: id.Key, DeleteMarker: &d.marker, DeleteMarkerVersionId: d.version})
			default:
				out.Deleted = append(out.Deleted, gen.DeletedObject{Key: id.Key, VersionId: id.VersionId})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// parseCopySource reads x-amz-copy-source: a URL-encoded bucket and key, with an
// optional versionId.
func parseCopySource(source string) (bucketName, key, version string, err error) {
	path, query, _ := strings.Cut(source, "?")
	decoded, decodeErr := url.PathUnescape(strings.TrimPrefix(path, "/"))
	bucketName, key, _ = strings.Cut(decoded, "/")
	values, queryErr := url.ParseQuery(query)
	if decodeErr != nil || queryErr != nil || bucketName == "" || key == "" {
		return "", "", "", invalidArgument("Invalid copy source object key")
	}
	if strings.HasPrefix(bucketName, "arn:") {
		return "", "", "", awserr.Unsupported("Copying through access points")
	}
	return bucketName, key, values.Get("versionId"), nil
}

// CopyObject copies an object, which needs no copy of its contents, because blobs are
// immutable and shared.
func (s *Service) CopyObject(ctx context.Context, in *gen.CopyObjectRequest) (*gen.CopyObjectOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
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
	opts := writeOptions{
		acl: in.ACL, grants: in.GrantFullControl + in.GrantRead + in.GrantReadACP + in.GrantWriteACP, storageClass: in.StorageClass,
		sse: in.ServerSideEncryption, kmsKey: in.SSEKMSKeyId, sseCustomer: in.SSECustomerAlgorithm + in.SSECustomerKey + in.CopySourceSSECustomerAlgorithm,
		tagging: in.Tagging, lockMode: in.ObjectLockMode, lockHold: in.ObjectLockLegalHoldStatus, lockUntil: in.ObjectLockRetainUntilDate, metadata: in.Metadata,
		now: s.clock.Now(),
	}
	conditions := writeConditions{ifMatch: in.IfMatch, ifNoneMatch: in.IfNoneMatch}
	directives := []string{"", "COPY", "REPLACE"}
	switch {
	case !slices.Contains(directives, in.MetadataDirective):
		return nil, invalidArgument("Unknown metadata directive.")
	case !slices.Contains(directives, in.TaggingDirective):
		return nil, invalidArgument("Unknown tagging directive.")
	case in.ChecksumAlgorithm != "" && checksums[strings.ToUpper(in.ChecksumAlgorithm)] == nil:
		return nil, invalidChecksum("Checksum algorithm provided is unsupported. Please try again with any of the valid types: [CRC32, CRC32C, CRC64NVME, SHA1, SHA256]")
	}
	if err := firstError(checkKey(in.Key), checkWrite(b, opts), checkWriteConditions(conditions)); err != nil {
		return nil, err
	}
	src, err := copySource(ctx, s.db, srcB, srcKey, srcVersion)
	switch {
	case err != nil:
		return nil, err
	case src.frozen(s.clock.Now()):
		return nil, gen.NewInvalidObjectStateError("Operation is not valid for the source object's storage class")
	case src.size > maxCopySize:
		return nil, invalidRequest("The specified copy source is larger than the maximum allowable size for a copy source: 5368709120")
	}
	if err := (readConditions{ifMatch: in.CopySourceIfMatch, ifNoneMatch: in.CopySourceIfNoneMatch, ifModifiedSince: in.CopySourceIfModifiedSince,
		ifUnmodifiedSince: in.CopySourceIfUnmodifiedSince}).check(src); err != nil {
		// A copy reports every failed condition as 412, even those a read reports as 304.
		return nil, preconditionFailed("x-amz-copy-source-If-Match")
	}
	if err := loadParts(ctx, s.db, &src); err != nil {
		return nil, err
	}
	dst, err := s.copied(b, src, in, opts)
	if err != nil {
		return nil, err
	}
	// Copying an older version over the key restores it, so only the latest can't be copied
	// onto itself unchanged.
	if dst.bucket == src.bucket && dst.key == src.key && srcVersion == "" && in.MetadataDirective != "REPLACE" && in.StorageClass == "" &&
		in.ServerSideEncryption == "" && in.WebsiteRedirectLocation == "" && in.ChecksumAlgorithm == "" {
		return nil, invalidRequest("This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata, storage class, website redirect location or encryption attributes.")
	}
	if dst, err = s.save(ctx, dst, conditions, "ObjectCreated:Copy"); err != nil {
		return nil, err
	}
	result := &gen.CopyObjectResult{ETag: dst.quotedETag(), LastModified: dst.lastModified(), ChecksumType: dst.checksumType}
	setChecksum(&result.ChecksumCRC32, &result.ChecksumCRC32C, &result.ChecksumCRC64NVME, &result.ChecksumSHA1, &result.ChecksumSHA256, &result.ChecksumMD5, &result.ChecksumSHA512, dst)
	return &gen.CopyObjectOutput{CopyObjectResult: result, ServerSideEncryption: dst.sse, SSEKMSKeyId: dst.kmsKey, VersionId: dst.reported,
		CopySourceVersionId: reportedVersion(srcB.versioning, src.version)}, nil
}

// copySource finds the version a copy reads: the latest, or the one named. Naming a delete
// marker is a bad request, not a method error as it is for a read.
func copySource(ctx context.Context, q querier, b bucket, key, version string) (object, error) {
	src, err := readVersion(ctx, q, b, key, version)
	if err == nil {
		err = loadRestore(ctx, q, &src)
	}
	var e *awserr.Error
	if errors.As(err, &e) && e.Code() == "MethodNotAllowed" {
		return src, invalidRequest("The source of a copy request may not specifically refer to a delete marker by version id.")
	}
	return src, err
}

// copied builds the destination of a copy: the source's contents, with its settings or the
// request's, as the directives say.
func (s *Service) copied(b bucket, src object, in *gen.CopyObjectRequest, opts writeOptions) (object, error) {
	dst := src
	dst.bucket, dst.key, dst.version, dst.modified = in.Bucket, in.Key, nullVersion, s.nowMillis()
	st := settingsOf(b, opts, in.ContentType, objectHeaders{CacheControl: in.CacheControl, ContentDisposition: in.ContentDisposition,
		ContentEncoding: in.ContentEncoding, ContentLanguage: in.ContentLanguage, Expires: in.Expires, WebsiteRedirectLocation: in.WebsiteRedirectLocation})
	if in.MetadataDirective == "REPLACE" {
		dst.contentType, dst.headers, dst.metadata = st.contentType, st.headers, st.metadata
	}
	// A redirect belongs to the object it was set on, so a copy keeps only one it's given.
	dst.headers.WebsiteRedirectLocation = in.WebsiteRedirectLocation
	if in.TaggingDirective == "REPLACE" {
		dst.tags = st.tags
	}
	// A copy gets the lock the request or the bucket's default retention gives it, not the source's.
	dst.storageClass, dst.sse, dst.kmsKey, dst.acl, dst.lock = st.storageClass, st.sse, st.kmsKey, st.acl, st.lock
	algorithm := strings.ToUpper(in.ChecksumAlgorithm)
	if algorithm == "" || algorithm == src.checksumAlgorithm {
		return dst, nil
	}
	sum, err := s.checksumOf(src, algorithm)
	if err != nil {
		return dst, err
	}
	dst.checksumAlgorithm, dst.checksum, dst.checksumType = algorithm, sum, checksumFull
	return dst, nil
}

// checksumOf calculates a checksum of an object's whole contents.
func (s *Service) checksumOf(o object, algorithm string) (string, error) {
	r, err := s.open(o, byteRange{start: 0, end: o.size - 1})
	if err != nil {
		return "", err
	}
	defer r.Close()
	h := checksums[algorithm]()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return encodeSum(h), nil
}
