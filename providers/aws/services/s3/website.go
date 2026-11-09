package s3

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const maxRoutingRules = 50

var redirectProtocols = []string{"http", "https"}

// checkWebsite validates a website configuration as S3 does: either a redirect of every
// request, or an index document with an optional error document and routing rules.
func checkWebsite(c *gen.WebsiteConfiguration) error {
	if all := c.RedirectAllRequestsTo; all != nil {
		switch {
		case c.IndexDocument != nil || c.ErrorDocument != nil || len(c.RoutingRules) > 0:
			return invalidArgument("RedirectAllRequestsTo cannot be provided in conjunction with other Routing Rules.")
		case all.HostName == "":
			return invalidArgument("A value for HostName must be provided in RedirectAllRequestsTo")
		case all.Protocol != "" && !slices.Contains(redirectProtocols, all.Protocol):
			return invalidArgument("Invalid protocol, protocol can be http or https. If not defined the protocol will be selected automatically.")
		}
		return nil
	}
	switch {
	case c.IndexDocument == nil:
		return invalidArgument("A value for IndexDocument Suffix must be provided if RedirectAllRequestsTo is empty")
	case c.IndexDocument.Suffix == "" || strings.Contains(c.IndexDocument.Suffix, "/"):
		return invalidArgument("The IndexDocument Suffix is not well formed")
	case c.ErrorDocument != nil && c.ErrorDocument.Key == "":
		return invalidArgument("The ErrorDocument Key is not well formed")
	case len(c.RoutingRules) > maxRoutingRules:
		return invalidArgument("The number of routing rules must not exceed 50")
	}
	for _, r := range c.RoutingRules {
		if err := checkRoutingRule(r); err != nil {
			return err
		}
	}
	return nil
}

func checkRoutingRule(r gen.RoutingRule) error {
	if c := r.Condition; c != nil {
		code, _ := strconv.Atoi(c.HttpErrorCodeReturnedEquals)
		switch {
		case c.HttpErrorCodeReturnedEquals == "" && c.KeyPrefixEquals == "":
			return invalidArgument("Condition cannot be empty. To redirect all requests without a condition, the condition element shouldn't be present.")
		case c.HttpErrorCodeReturnedEquals != "" && (code < 400 || code > 599):
			return invalidArgument("The provided HTTP error code (" + c.HttpErrorCodeReturnedEquals + ") is not valid. Valid codes are 4XX or 5XX.")
		}
	}
	d := r.Redirect
	code, _ := strconv.Atoi(d.HttpRedirectCode)
	switch {
	case d.HostName == "" && d.HttpRedirectCode == "" && d.Protocol == "" && d.ReplaceKeyPrefixWith == "" && d.ReplaceKeyWith == "":
		return invalidArgument("Redirect must contain at least one of the following: HostName, Protocol, ReplaceKeyPrefixWith, ReplaceKeyWith or HttpRedirectCode.")
	case d.ReplaceKeyPrefixWith != "" && d.ReplaceKeyWith != "":
		return invalidArgument("You can only define ReplaceKeyPrefix or ReplaceKey but not both.")
	case d.HttpRedirectCode != "" && (code < 301 || code > 399):
		return invalidArgument("The provided HTTP redirect code (" + d.HttpRedirectCode + ") is not valid. Valid codes are 3XX except 300.")
	case d.Protocol != "" && !slices.Contains(redirectProtocols, d.Protocol):
		return invalidArgument("Invalid protocol, protocol can be http or https. If not defined the protocol will be selected automatically.")
	}
	return nil
}

func noSuchWebsite(bucket string) error {
	e := s3Error("NoSuchWebsiteConfiguration", http.StatusNotFound, "The specified bucket does not have a website configuration")
	e.Fields = map[string]any{"BucketName": bucket}
	return e
}

// bucketWebsite returns a bucket's website configuration, or nil if it has none.
func (s *Service) bucketWebsite(ctx context.Context, bucket string) (*gen.WebsiteConfiguration, error) {
	var text string
	if err := s.db.QueryRowContext(ctx, `SELECT website FROM buckets WHERE name = ?`, bucket).Scan(&text); err != nil || text == "" {
		return nil, err
	}
	var c gen.WebsiteConfiguration
	return &c, json.Unmarshal([]byte(text), &c)
}

// PutBucketWebsite sets a bucket's website configuration.
func (s *Service) PutBucketWebsite(ctx context.Context, in *gen.PutBucketWebsiteRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	if err := checkWebsite(in.WebsiteConfiguration); err != nil {
		return nil, err
	}
	text, _ := json.Marshal(in.WebsiteConfiguration) // It holds only strings.
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET website = ? WHERE name = ?`, string(text), in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketWebsite returns a bucket's website configuration.
func (s *Service) GetBucketWebsite(ctx context.Context, in *gen.GetBucketWebsiteRequest) (*gen.GetBucketWebsiteOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	c, err := s.bucketWebsite(ctx, in.Bucket)
	switch {
	case err != nil:
		return nil, err
	case c == nil:
		return nil, noSuchWebsite(in.Bucket)
	}
	return &gen.GetBucketWebsiteOutput{IndexDocument: c.IndexDocument, ErrorDocument: c.ErrorDocument, RedirectAllRequestsTo: c.RedirectAllRequestsTo,
		RoutingRules: c.RoutingRules}, nil
}

// DeleteBucketWebsite removes a bucket's website configuration, if it has one.
func (s *Service) DeleteBucketWebsite(ctx context.Context, in *gen.DeleteBucketWebsiteRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET website = '' WHERE name = ?`, in.Bucket)
	return &gen.Unit{}, err
}
