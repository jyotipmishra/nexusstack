package s3

import (
	"context"
	"net/http"
	"slices"
	"strings"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// Public access block flags, stored together as a bit set. A bucket created today has all
// four, as on AWS. noPublicAccessBlock marks a bucket whose configuration was deleted.
const (
	blockPublicACLs = 1 << iota
	ignorePublicACLs
	blockPublicPolicy
	restrictPublicBuckets

	allPublicAccessBlocks = blockPublicACLs | ignorePublicACLs | blockPublicPolicy | restrictPublicBuckets
	noPublicAccessBlock   = -1
)

var (
	// publicACLs are the canned ACLs that grant access beyond the owner's account.
	publicACLs      = []string{"public-read", "public-read-write", "authenticated-read"}
	sseAlgorithms   = []string{defaultSSE, "aws:kms", "aws:kms:dsse"}
	encryptionTypes = []string{"NONE", "SSE-C"}
)

// blocks reports whether a bucket's public access block has a flag.
func (b bucket) blocks(flag int) bool {
	return b.publicAccess != noPublicAccessBlock && b.publicAccess&flag != 0
}

func publicACLsBlocked() error {
	return s3Error("AccessDenied", http.StatusForbidden, "Access Denied because public ACLs are blocked by the BlockPublicAcls block public access setting.")
}

// PutBucketEncryption sets the encryption that new objects get when a request doesn't ask
// for one.
func (s *Service) PutBucketEncryption(ctx context.Context, in *gen.PutBucketEncryptionRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	rules := in.ServerSideEncryptionConfiguration.Rules
	if len(rules) != 1 || rules[0].ApplyServerSideEncryptionByDefault == nil {
		return nil, malformedXML()
	}
	rule, def := rules[0], rules[0].ApplyServerSideEncryptionByDefault
	var blocked []string
	if rule.BlockedEncryptionTypes != nil {
		blocked = rule.BlockedEncryptionTypes.EncryptionType
	}
	switch {
	case !slices.Contains(sseAlgorithms, def.SSEAlgorithm):
		return nil, malformedXML()
	case slices.ContainsFunc(blocked, func(t string) bool { return !slices.Contains(encryptionTypes, t) }):
		return nil, malformedXML()
	case def.KMSMasterKeyID != "" && !strings.HasPrefix(def.SSEAlgorithm, "aws:kms"):
		return nil, invalidArgument("a KMSMasterKeyID is not applicable if the default sse algorithm is not aws:kms or aws:kms:dsse")
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET sse = ?, sse_kms_key = ?, bucket_key = ?, blocked_encryption = ? WHERE name = ?`,
		def.SSEAlgorithm, def.KMSMasterKeyID, rule.BucketKeyEnabled != nil && *rule.BucketKeyEnabled, strings.Join(blocked, ","), in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketEncryption returns a bucket's default encryption, which every bucket has.
func (s *Service) GetBucketEncryption(ctx context.Context, in *gen.GetBucketEncryptionRequest) (*gen.GetBucketEncryptionOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	var algorithm, key, blocked string
	var bucketKey bool
	if err := s.db.QueryRowContext(ctx, `SELECT sse, sse_kms_key, bucket_key, blocked_encryption FROM buckets WHERE name = ?`, in.Bucket).
		Scan(&algorithm, &key, &bucketKey, &blocked); err != nil {
		return nil, err
	}
	rule := gen.ServerSideEncryptionRule{ApplyServerSideEncryptionByDefault: &gen.ServerSideEncryptionByDefault{SSEAlgorithm: algorithm, KMSMasterKeyID: key},
		BucketKeyEnabled: &bucketKey}
	if blocked != "" {
		rule.BlockedEncryptionTypes = &gen.BlockedEncryptionTypes{EncryptionType: strings.Split(blocked, ",")}
	}
	return &gen.GetBucketEncryptionOutput{ServerSideEncryptionConfiguration: &gen.ServerSideEncryptionConfiguration{Rules: []gen.ServerSideEncryptionRule{rule}}}, nil
}

// DeleteBucketEncryption returns a bucket to the default encryption, SSE-S3.
func (s *Service) DeleteBucketEncryption(ctx context.Context, in *gen.DeleteBucketEncryptionRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET sse = ?, sse_kms_key = '', bucket_key = 0, blocked_encryption = '' WHERE name = ?`, defaultSSE, in.Bucket)
	return &gen.Unit{}, err
}

// PutBucketOwnershipControls sets who owns the objects written to a bucket, which decides
// whether ACLs apply. ACLs can't be turned off while the bucket's own ACL grants others access.
func (s *Service) PutBucketOwnershipControls(ctx context.Context, in *gen.PutBucketOwnershipControlsRequest) (*gen.Unit, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	rules := in.OwnershipControls.Rules
	switch {
	case len(rules) != 1 || !slices.Contains(ownerships, rules[0].ObjectOwnership):
		return nil, malformedXML()
	case rules[0].ObjectOwnership == defaultOwnership && !ownerOnly(grantsOf(b.acl, canonicalID(b.account)), canonicalID(b.account)):
		return nil, s3Error("InvalidBucketAclWithObjectOwnership", http.StatusBadRequest, "Bucket cannot have ACLs set with ObjectOwnership's BucketOwnerEnforced setting")
	}
	_, err = s.db.ExecContext(ctx, `UPDATE buckets SET ownership = ? WHERE name = ?`, rules[0].ObjectOwnership, in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketOwnershipControls returns a bucket's object ownership setting.
func (s *Service) GetBucketOwnershipControls(ctx context.Context, in *gen.GetBucketOwnershipControlsRequest) (*gen.GetBucketOwnershipControlsOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if b.ownership == "" {
		e := s3Error("OwnershipControlsNotFoundError", http.StatusNotFound, "The bucket ownership controls were not found")
		e.Fields = map[string]any{"BucketName": in.Bucket}
		return nil, e
	}
	return &gen.GetBucketOwnershipControlsOutput{OwnershipControls: &gen.OwnershipControls{Rules: []gen.OwnershipControlsRule{{ObjectOwnership: b.ownership}}}}, nil
}

// DeleteBucketOwnershipControls removes a bucket's ownership setting. The bucket then
// behaves as ObjectWriter did before the setting existed: ACLs apply.
func (s *Service) DeleteBucketOwnershipControls(ctx context.Context, in *gen.DeleteBucketOwnershipControlsRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET ownership = '' WHERE name = ?`, in.Bucket)
	return &gen.Unit{}, err
}

// PutPublicAccessBlock sets a bucket's public access block. A flag left out is off.
func (s *Service) PutPublicAccessBlock(ctx context.Context, in *gen.PutPublicAccessBlockRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	cfg, flags := in.PublicAccessBlockConfiguration, 0
	for flag, on := range map[int]*bool{blockPublicACLs: cfg.BlockPublicAcls, ignorePublicACLs: cfg.IgnorePublicAcls,
		blockPublicPolicy: cfg.BlockPublicPolicy, restrictPublicBuckets: cfg.RestrictPublicBuckets} {
		if on != nil && *on {
			flags |= flag
		}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET public_access = ? WHERE name = ?`, flags, in.Bucket)
	return &gen.Unit{}, err
}

// GetPublicAccessBlock returns a bucket's public access block.
func (s *Service) GetPublicAccessBlock(ctx context.Context, in *gen.GetPublicAccessBlockRequest) (*gen.GetPublicAccessBlockOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if b.publicAccess == noPublicAccessBlock {
		e := s3Error("NoSuchPublicAccessBlockConfiguration", http.StatusNotFound, "The public access block configuration was not found")
		e.Fields = map[string]any{"BucketName": in.Bucket}
		return nil, e
	}
	flag := func(f int) *bool {
		on := b.blocks(f)
		return &on
	}
	return &gen.GetPublicAccessBlockOutput{PublicAccessBlockConfiguration: &gen.PublicAccessBlockConfiguration{BlockPublicAcls: flag(blockPublicACLs),
		IgnorePublicAcls: flag(ignorePublicACLs), BlockPublicPolicy: flag(blockPublicPolicy), RestrictPublicBuckets: flag(restrictPublicBuckets)}}, nil
}

// DeletePublicAccessBlock removes a bucket's public access block, so nothing is blocked.
func (s *Service) DeletePublicAccessBlock(ctx context.Context, in *gen.DeletePublicAccessBlockRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET public_access = ? WHERE name = ?`, noPublicAccessBlock, in.Bucket)
	return &gen.Unit{}, err
}
