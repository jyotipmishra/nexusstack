package s3

import (
	"context"
	"database/sql"
	"regexp"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// kmsKeyArn matches a KMS key's ARN, capturing the account that owns it.
var kmsKeyArn = regexp.MustCompile(`^arn:aws[a-z-]*:kms:[a-z0-9-]+:([0-9]{12}):key/[A-Za-z0-9-]+$`)

// UpdateObjectEncryption changes an encrypted version to SSE-KMS with the key named, without
// touching its contents or any other property. Only versions encrypted with SSE-S3 or SSE-KMS
// can change, and only to a key the bucket owner's account owns.
func (s *Service) UpdateObjectEncryption(ctx context.Context, in *gen.UpdateObjectEncryptionRequest) (*gen.UpdateObjectEncryptionResponse, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	if in.ObjectEncryption == nil || in.ObjectEncryption.SSEKMS == nil {
		return nil, malformedXML()
	}
	key := in.ObjectEncryption.SSEKMS.KMSKeyArn
	match := kmsKeyArn.FindStringSubmatch(key)
	switch {
	case match == nil:
		return nil, invalidRequest("The KMSKeyArn must be the ARN of a KMS key.")
	case match[1] != b.account:
		return nil, accessDenied()
	}
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		o, err := readVersion(ctx, tx, b, in.Key, in.VersionId)
		if err != nil {
			return err
		}
		if o.sse != defaultSSE && o.sse != "aws:kms" {
			return invalidRequest("Only objects encrypted with SSE-S3 or SSE-KMS can have their encryption updated.")
		}
		_, err = tx.ExecContext(ctx, `UPDATE objects SET sse = 'aws:kms', kms_key = ? WHERE bucket = ? AND key = ? AND version = ?`, key, o.bucket, o.key, o.version)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.UpdateObjectEncryptionResponse{}, nil
}
