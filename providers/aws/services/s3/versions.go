package s3

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// Versioning states. A bucket that has never had versioning has none, and can't return to
// that once it's enabled.
const (
	versioningEnabled   = "Enabled"
	versioningSuspended = "Suspended"
)

var validVersionID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// newVersionID returns a version ID like S3's: 32 characters, safe in URLs.
func newVersionID() string { return (rand.Text() + rand.Text())[:32] }

// checkVersionID rejects a version ID S3 couldn't have issued.
func checkVersionID(version string) error {
	if version != "" && !validVersionID.MatchString(version) {
		return invalidArgument("Invalid version id specified")
	}
	return nil
}

func noSuchVersion(key, version string) error {
	e := s3Error("NoSuchVersion", http.StatusNotFound, "The specified version does not exist.")
	e.Fields = map[string]any{"Key": key, "VersionId": version}
	return e
}

// findVersion returns a key's latest version, or the one named, including delete markers.
func findVersion(ctx context.Context, q querier, bucket, key, version string) (object, bool, error) {
	query, args := `SELECT `+objectColumns+` FROM objects WHERE bucket = ? AND key = ? ORDER BY seq DESC LIMIT 1`, []any{bucket, key}
	if version != "" {
		query, args = `SELECT `+objectColumns+` FROM objects WHERE bucket = ? AND key = ? AND version = ?`, []any{bucket, key, version}
	}
	o, err := scanObject(q.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return o, false, nil
	}
	return o, err == nil, err
}

// reportedVersion is the x-amz-version-id a response carries: none for a bucket that has
// never been versioned.
func reportedVersion(versioning, version string) string {
	if versioning == "" {
		return ""
	}
	return version
}

// deleteMarkerHeaders are the headers a response about a delete marker carries.
func deleteMarkerHeaders(versioning, version string) map[string]string {
	h := map[string]string{"x-amz-delete-marker": "true"}
	if v := reportedVersion(versioning, version); v != "" {
		h["x-amz-version-id"] = v
	}
	return h
}

// readVersion finds the version a read asks for. Without a version ID, a key whose latest
// version is a delete marker reads as missing. Naming a delete marker isn't allowed.
func readVersion(ctx context.Context, q querier, b bucket, key, version string) (object, error) {
	if err := checkVersionID(version); err != nil {
		return object{}, err
	}
	o, found, err := findVersion(ctx, q, b.name, key, version)
	switch {
	case err != nil:
		return o, err
	case !found && version != "" && b.versioning == "" && version != nullVersion:
		return o, invalidArgument("Invalid version id specified")
	case !found && version != "":
		return o, noSuchVersion(key, version)
	case !found:
		return o, noSuchKey(key)
	case o.deleteMarker && version != "":
		e := s3Error("MethodNotAllowed", http.StatusMethodNotAllowed, "The specified method is not allowed against this resource.")
		e.Headers = deleteMarkerHeaders(b.versioning, o.version)
		return o, e
	case o.deleteMarker:
		e := noSuchKey(key).(*awserr.Error)
		e.Headers = deleteMarkerHeaders(b.versioning, o.version)
		return o, e
	}
	return o, nil
}

// insertObject writes a version, replacing one with the same ID, as a write to an
// unversioned or suspended bucket replaces the null version. It becomes the latest.
func insertObject(ctx context.Context, tx *sql.Tx, o object) (object, error) {
	if err := removeVersion(ctx, tx, o.bucket, o.key, o.version); err != nil {
		return o, err
	}
	headers, _ := json.Marshal(o.headers) // These hold only strings.
	metadata, _ := json.Marshal(o.metadata)
	tags, _ := json.Marshal(o.tags)
	_, err := tx.ExecContext(ctx, `INSERT INTO objects (`+objectColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
		(SELECT coalesce(max(seq), 0) + 1 FROM objects WHERE bucket = ? AND key = ?), ?)`,
		o.bucket, o.key, o.version, o.blob, o.size, o.etag, o.modified, o.contentType, string(headers), string(metadata),
		o.storageClass, o.checksumAlgorithm, o.checksum, o.sse, o.kmsKey, o.acl, string(tags), o.checksumType, len(o.parts), o.bucket, o.key, o.deleteMarker)
	if err != nil {
		return o, err
	}
	if !o.lock.isZero() {
		if err := saveLock(ctx, tx, o); err != nil {
			return o, err
		}
	}
	for _, p := range o.parts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO object_parts (bucket, key, version, number, blob, size, etag, checksum) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			o.bucket, o.key, o.version, p.number, p.blob, p.size, p.etag, p.checksum); err != nil {
			return o, err
		}
	}
	return o, nil
}

// removeVersion deletes one version with its parts and the state kept beside it.
func removeVersion(ctx context.Context, tx *sql.Tx, bucket, key, version string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM objects WHERE bucket = ? AND key = ? AND version = ?`, bucket, key, version); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM object_locks WHERE bucket = ? AND key = ? AND version = ?`, bucket, key, version); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM object_replication WHERE bucket = ? AND key = ? AND version = ?`, bucket, key, version); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM object_restores WHERE bucket = ? AND key = ? AND version = ?`, bucket, key, version); err != nil {
		return err
	}
	// Annotations belong to the version, so they go with it.
	if _, err := tx.ExecContext(ctx, `DELETE FROM object_annotations WHERE bucket = ? AND key = ? AND version = ?`, bucket, key, version); err != nil {
		return err
	}
	return deleteParts(ctx, tx, bucket, key, version)
}

// bucketVersioning reads a bucket's versioning state and replication configuration within
// a transaction, failing if the bucket has gone, as it can while an upload's contents arrive.
func bucketVersioning(ctx context.Context, tx *sql.Tx, name string) (versioning, replication string, err error) {
	err = tx.QueryRowContext(ctx, `SELECT versioning, replication FROM buckets WHERE name = ?`, name).Scan(&versioning, &replication)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", noSuchBucket(name)
	}
	return versioning, replication, err
}

// versionFor is the version ID a new write gets: a new one when versioning is on, and the
// null version otherwise.
func versionFor(versioning string) string {
	if versioning == versioningEnabled {
		return newVersionID()
	}
	return nullVersion
}

// PutBucketVersioning turns versioning on or suspends it.
func (s *Service) PutBucketVersioning(ctx context.Context, in *gen.PutBucketVersioningRequest) (*gen.Unit, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	cfg := in.VersioningConfiguration
	switch {
	case b.objectLock != "" && cfg.Status == versioningSuspended:
		return nil, s3Error("InvalidBucketState", http.StatusConflict, "An Object Lock configuration is present on this bucket, so the versioning state cannot be changed.")
	case cfg.Status == versioningSuspended && b.replication != "":
		return nil, s3Error("InvalidBucketState", http.StatusConflict, "A replication configuration is present on this bucket, so the versioning state cannot be changed.")
	case cfg.Status != versioningEnabled && cfg.Status != versioningSuspended:
		return nil, malformedXML()
	case cfg.MFADelete == "Enabled" || in.MFA != "":
		return nil, awserr.Unsupported("MFA delete")
	case cfg.MFADelete != "" && cfg.MFADelete != "Disabled":
		return nil, malformedXML()
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE buckets SET versioning = ? WHERE name = ?`, cfg.Status, in.Bucket); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// GetBucketVersioning reports a bucket's versioning state, which is empty if it has never
// been set.
func (s *Service) GetBucketVersioning(ctx context.Context, in *gen.GetBucketVersioningRequest) (*gen.GetBucketVersioningOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	return &gen.GetBucketVersioningOutput{Status: b.versioning}, nil
}

// ListObjectVersions lists every version and delete marker, by key and then newest first.
func (s *Service) ListObjectVersions(ctx context.Context, in *gen.ListObjectVersionsRequest) (*gen.ListObjectVersionsOutput, error) {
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
	if in.VersionIdMarker != "" && in.KeyMarker == "" {
		return nil, invalidArgument("A version-id marker cannot be specified without a key marker.")
	}
	// The listing continues after the marked version: older versions of the marker's key,
	// then later keys. An unknown version marker starts after the whole key.
	var markerSeq int64
	if in.VersionIdMarker != "" {
		marker, found, err := findVersion(ctx, s.db, in.Bucket, in.KeyMarker, in.VersionIdMarker)
		switch {
		case err != nil:
			return nil, err
		case !found:
			return nil, invalidArgument("Invalid version id specified")
		}
		markerSeq = marker.seq
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+objectColumns+`, seq = (SELECT max(seq) FROM objects l WHERE l.bucket = o.bucket AND l.key = o.key)
		FROM objects o WHERE bucket = ? AND substr(key, 1, length(?)) = ? AND (key > ? OR key = ? AND seq < ?)
		ORDER BY key, seq DESC`, in.Bucket, in.Prefix, in.Prefix, in.KeyMarker, in.KeyMarker, markerSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owner := &gen.Owner{ID: canonicalID(b.account)}
	n := int32(limit)
	out := &gen.ListObjectVersionsOutput{Name: in.Bucket, Prefix: enc.encode(in.Prefix), Delimiter: enc.encode(in.Delimiter), KeyMarker: enc.encode(in.KeyMarker),
		VersionIdMarker: in.VersionIdMarker, MaxKeys: &n, EncodingType: in.EncodingType}
	truncated, count, lastPrefix := false, 0, ""
	for rows.Next() {
		var o object
		var latest bool
		var headers, metadata, tags string
		if err := rows.Scan(&o.bucket, &o.key, &o.version, &o.blob, &o.size, &o.etag, &o.modified, &o.contentType, &headers, &metadata,
			&o.storageClass, &o.checksumAlgorithm, &o.checksum, &o.sse, &o.kmsKey, &o.acl, &tags, &o.checksumType, &o.partCount, &o.seq, &o.deleteMarker, &latest); err != nil {
			return nil, err
		}
		prefix := ""
		if i := strings.Index(o.key[len(in.Prefix):], in.Delimiter); in.Delimiter != "" && i >= 0 {
			prefix = o.key[:len(in.Prefix)+i+len(in.Delimiter)]
		}
		if prefix != "" && (prefix == lastPrefix || prefix <= in.KeyMarker) {
			continue
		}
		if count == limit {
			truncated = true
			break
		}
		count++
		if prefix != "" {
			lastPrefix = prefix
			out.CommonPrefixes = append(out.CommonPrefixes, gen.CommonPrefix{Prefix: enc.encode(prefix)})
			out.NextKeyMarker, out.NextVersionIdMarker = enc.encode(prefix), ""
			continue
		}
		isLatest := latest
		if o.deleteMarker {
			out.DeleteMarkers = append(out.DeleteMarkers, gen.DeleteMarkerEntry{Key: enc.encode(o.key), VersionId: o.version, IsLatest: &isLatest,
				LastModified: o.lastModified(), Owner: owner})
		} else {
			size := o.size
			out.Versions = append(out.Versions, gen.ObjectVersion{Key: enc.encode(o.key), VersionId: o.version, IsLatest: &isLatest, LastModified: o.lastModified(),
				ETag: o.quotedETag(), Size: &size, StorageClass: o.storageClass, Owner: owner, ChecksumAlgorithm: []string{o.checksumAlgorithm}, ChecksumType: o.checksumType})
		}
		out.NextKeyMarker, out.NextVersionIdMarker = enc.encode(o.key), o.version
	}
	out.IsTruncated = &truncated
	if !truncated {
		out.NextKeyMarker, out.NextVersionIdMarker = "", ""
	}
	return out, rows.Err()
}
