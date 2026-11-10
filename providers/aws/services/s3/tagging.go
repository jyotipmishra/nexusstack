package s3

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// checkObjectTags validates an object's tags, which are sorted by key, as S3 returns them.
func checkObjectTags(tags []gen.Tag) error {
	slices.SortFunc(tags, func(a, b gen.Tag) int { return strings.Compare(a.Key, b.Key) })
	if len(tags) > maxObjectTags {
		return s3Error("BadRequest", http.StatusBadRequest, "Object tags cannot be greater than 10")
	}
	return checkTags(tags)
}

// GetBucketTagging returns a bucket's tags. A bucket without tags has no tag set.
func (s *Service) GetBucketTagging(ctx context.Context, in *gen.GetBucketTaggingRequest) (*gen.GetBucketTaggingOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	var text string
	if err := s.db.QueryRowContext(ctx, `SELECT tags FROM buckets WHERE name = ?`, in.Bucket).Scan(&text); err != nil {
		return nil, err
	}
	var tags []gen.Tag
	if err := json.Unmarshal([]byte(text), &tags); err != nil {
		return nil, err
	}
	if len(tags) == 0 {
		e := s3Error("NoSuchTagSet", http.StatusNotFound, "The TagSet does not exist")
		e.Fields = map[string]any{"BucketName": in.Bucket}
		return nil, e
	}
	return &gen.GetBucketTaggingOutput{TagSet: tags}, nil
}

// PutBucketTagging replaces a bucket's tags.
func (s *Service) PutBucketTagging(ctx context.Context, in *gen.PutBucketTaggingRequest) (*gen.Unit, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := abacTagged(b); err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	if err := checkTags(in.Tagging.TagSet); err != nil {
		return nil, err
	}
	return &gen.Unit{}, s.setBucketTags(ctx, in.Bucket, in.Tagging.TagSet)
}

// DeleteBucketTagging removes a bucket's tags.
func (s *Service) DeleteBucketTagging(ctx context.Context, in *gen.DeleteBucketTaggingRequest) (*gen.Unit, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := abacTagged(b); err != nil {
		return nil, err
	}
	return &gen.Unit{}, s.setBucketTags(ctx, in.Bucket, nil)
}

func (s *Service) setBucketTags(ctx context.Context, bucket string, tags []gen.Tag) error {
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET tags = ? WHERE name = ?`, tagsJSON(tags), bucket)
	return err
}

// GetObjectTagging returns the tags of an object's latest version, or of the one named.
func (s *Service) GetObjectTagging(ctx context.Context, in *gen.GetObjectTaggingRequest) (*gen.GetObjectTaggingOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	o, err := readVersion(ctx, s.db, b, in.Key, in.VersionId)
	if err != nil {
		return nil, err
	}
	return &gen.GetObjectTaggingOutput{TagSet: o.tags, VersionId: reportedVersion(b.versioning, o.version)}, nil
}

// PutObjectTagging replaces the tags of an object's latest version, or of the one named.
// Changing tags doesn't change the object's other attributes, such as its Last-Modified.
func (s *Service) PutObjectTagging(ctx context.Context, in *gen.PutObjectTaggingRequest) (*gen.PutObjectTaggingOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	tags := slices.Clone(in.Tagging.TagSet)
	if err := checkObjectTags(tags); err != nil {
		return nil, err
	}
	version, err := s.setObjectTags(ctx, b, in.Key, in.VersionId, tags)
	if err != nil {
		return nil, err
	}
	return &gen.PutObjectTaggingOutput{VersionId: version}, nil
}

// DeleteObjectTagging removes the tags of an object's latest version, or of the one named.
func (s *Service) DeleteObjectTagging(ctx context.Context, in *gen.DeleteObjectTaggingRequest) (*gen.DeleteObjectTaggingOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	version, err := s.setObjectTags(ctx, b, in.Key, in.VersionId, nil)
	if err != nil {
		return nil, err
	}
	return &gen.DeleteObjectTaggingOutput{VersionId: version}, nil
}

// setObjectTags replaces one version's tags, returning the version ID to report.
func (s *Service) setObjectTags(ctx context.Context, b bucket, key, version string, tags []gen.Tag) (string, error) {
	var reported string
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		o, err := readVersion(ctx, tx, b, key, version)
		if err != nil {
			return err
		}
		reported = reportedVersion(b.versioning, o.version)
		if _, err := tx.ExecContext(ctx, `UPDATE objects SET tags = ? WHERE bucket = ? AND key = ? AND version = ?`, tagsJSON(tags), b.name, key, o.version); err != nil {
			return err
		}
		event := "ObjectTagging:Put"
		if tags == nil {
			event = "ObjectTagging:Delete"
		}
		return s.notify(ctx, tx, event, o)
	})
	return reported, err
}

// tagsJSON is how tags are stored: a JSON array, empty when there are none.
func tagsJSON(tags []gen.Tag) string {
	if len(tags) == 0 {
		return "[]"
	}
	text, _ := json.Marshal(tags) // Tags hold only strings.
	return string(text)
}
