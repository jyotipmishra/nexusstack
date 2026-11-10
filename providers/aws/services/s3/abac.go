package s3

import (
	"context"
	"slices"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// abacStatuses are the states of a bucket's attribute-based access control. A new bucket
// has it disabled.
var abacStatuses = []string{"Enabled", "Disabled"}

const abacEnabled = "Enabled"

// abacTagged refuses a change to a bucket's tags through the bucket tagging API while ABAC is
// on. Tags then control access, so S3 only takes them through TagResource and UntagResource.
func abacTagged(b bucket) error {
	if b.abac == abacEnabled {
		return invalidRequest("The bucket has attribute-based access control enabled, so its tags must be managed with TagResource and UntagResource.")
	}
	return nil
}

// PutBucketAbac turns a bucket's attribute-based access control on or off.
func (s *Service) PutBucketAbac(ctx context.Context, in *gen.PutBucketAbacRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if in.AbacStatus == nil || !slices.Contains(abacStatuses, in.AbacStatus.Status) {
		return nil, malformedXML()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET abac = ? WHERE name = ?`, in.AbacStatus.Status, in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketAbac returns whether a bucket's attribute-based access control is on.
func (s *Service) GetBucketAbac(ctx context.Context, in *gen.GetBucketAbacRequest) (*gen.GetBucketAbacOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	return &gen.GetBucketAbacOutput{AbacStatus: &gen.AbacStatus{Status: b.abac}}, nil
}
