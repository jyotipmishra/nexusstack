package s3

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const defaultPayer = "BucketOwner"

var (
	accelerateStatuses   = []string{"Enabled", "Suspended"}
	payers               = []string{defaultPayer, "Requester"}
	logPermissions       = []string{"FULL_CONTROL", "READ", "WRITE"}
	partitionDateSources = []string{"EventTime", "DeliveryTime"}
)

// PutBucketAccelerateConfiguration turns Transfer Acceleration on or suspends it. Requests
// work the same either way here, because there's no accelerated endpoint locally.
func (s *Service) PutBucketAccelerateConfiguration(ctx context.Context, in *gen.PutBucketAccelerateConfigurationRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	switch {
	case !slices.Contains(accelerateStatuses, in.AccelerateConfiguration.Status):
		return nil, malformedXML()
	case strings.Contains(in.Bucket, "."):
		return nil, invalidRequest("S3 Transfer Acceleration is not supported for buckets with periods (.) in their names")
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET accelerate = ? WHERE name = ?`, in.AccelerateConfiguration.Status, in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketAccelerateConfiguration reports Transfer Acceleration's status, which is empty
// until it's been set.
func (s *Service) GetBucketAccelerateConfiguration(ctx context.Context, in *gen.GetBucketAccelerateConfigurationRequest) (*gen.GetBucketAccelerateConfigurationOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	var status string
	err := s.db.QueryRowContext(ctx, `SELECT accelerate FROM buckets WHERE name = ?`, in.Bucket).Scan(&status)
	return &gen.GetBucketAccelerateConfigurationOutput{Status: status}, err
}

// PutBucketRequestPayment sets who pays for requests to a bucket.
func (s *Service) PutBucketRequestPayment(ctx context.Context, in *gen.PutBucketRequestPaymentRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	if !slices.Contains(payers, in.RequestPaymentConfiguration.Payer) {
		return nil, malformedXML()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET request_payer = ? WHERE name = ?`, in.RequestPaymentConfiguration.Payer, in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketRequestPayment reports who pays for requests to a bucket.
func (s *Service) GetBucketRequestPayment(ctx context.Context, in *gen.GetBucketRequestPaymentRequest) (*gen.GetBucketRequestPaymentOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	var payer string
	err := s.db.QueryRowContext(ctx, `SELECT request_payer FROM buckets WHERE name = ?`, in.Bucket).Scan(&payer)
	return &gen.GetBucketRequestPaymentOutput{Payer: payer}, err
}

func invalidLogTarget(message string) error {
	return s3Error("InvalidTargetBucketForLogging", http.StatusBadRequest, message)
}

// checkLogging validates where a bucket's access logs go: a bucket of the same owner, in the
// same region, that allows any grants asked for.
func (s *Service) checkLogging(ctx context.Context, source bucket, l *gen.LoggingEnabled) (*gen.LoggingEnabled, error) {
	target, err := s.findBucket(ctx, l.TargetBucket, "", true)
	var e *awserr.Error
	switch {
	case errors.As(err, &e) && e.Code() == "NoSuchBucket":
		return nil, invalidLogTarget("The target bucket for logging does not exist")
	case errors.As(err, &e) && e.Code() == "AccessDenied":
		return nil, invalidLogTarget("The owner for the bucket to be logged and the target bucket must be the same.")
	case err != nil:
		return nil, err
	case target.region != source.region:
		return nil, s3Error("CrossLocationLoggingProhibitted", http.StatusForbidden, "Cross S3 location logging not allowed.")
	case len(l.TargetGrants) > 0 && target.ownership == defaultOwnership:
		return nil, invalidLogTarget("Target grants are not supported for a target bucket that uses the bucket owner enforced setting for Object Ownership.")
	}
	if f := l.TargetObjectKeyFormat; f != nil {
		p := f.PartitionedPrefix
		if f.SimplePrefix != nil && p != nil || p != nil && !slices.Contains(partitionDateSources, p.PartitionDateSource) {
			return nil, malformedXML()
		}
	}
	kept := *l
	kept.TargetGrants = make([]gen.TargetGrant, 0, len(l.TargetGrants))
	for _, g := range l.TargetGrants {
		if g.Grantee == nil || !slices.Contains(logPermissions, g.Permission) {
			return nil, malformedXML()
		}
		if err := checkGrantee(g.Grantee); err != nil {
			return nil, err
		}
		kept.TargetGrants = append(kept.TargetGrants, gen.TargetGrant{Grantee: &gen.Grantee{Type: g.Grantee.Type, ID: g.Grantee.ID, URI: g.Grantee.URI},
			Permission: g.Permission})
	}
	return &kept, nil
}

// PutBucketLogging turns access logging on, with where logs go, or off. Logs aren't
// delivered yet.
func (s *Service) PutBucketLogging(ctx context.Context, in *gen.PutBucketLoggingRequest) (*gen.Unit, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	stored := ""
	if l := in.BucketLoggingStatus.LoggingEnabled; l != nil {
		kept, err := s.checkLogging(ctx, b, l)
		if err != nil {
			return nil, err
		}
		text, _ := json.Marshal(kept) // It holds only strings.
		stored = string(text)
	}
	_, err = s.db.ExecContext(ctx, `UPDATE buckets SET logging = ? WHERE name = ?`, stored, in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketLogging returns where a bucket's access logs go, or nothing if logging is off.
func (s *Service) GetBucketLogging(ctx context.Context, in *gen.GetBucketLoggingRequest) (*gen.GetBucketLoggingOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	var text string
	if err := s.db.QueryRowContext(ctx, `SELECT logging FROM buckets WHERE name = ?`, in.Bucket).Scan(&text); err != nil {
		return nil, err
	}
	out := &gen.GetBucketLoggingOutput{}
	if text == "" {
		return out, nil
	}
	return out, json.Unmarshal([]byte(text), &out.LoggingEnabled)
}
