package s3

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// A bucket can have up to 1,000 named configurations of each kind, and lists show 100 a page.
const (
	maxBucketConfigs = 1000
	configPageSize   = 100
)

// The kinds of named configuration a bucket keeps.
const (
	analyticsKind = "analytics"
	inventoryKind = "inventory"
	metricsKind   = "metrics"
	tieringKind   = "intelligent-tiering"
)

var (
	validConfigID     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	inventoryFormats  = []string{"CSV", "ORC", "Parquet"}
	inventoryVersions = []string{"All", "Current"}
	inventoryFreqs    = []string{"Daily", "Weekly"}
	inventoryFields   = []string{"Size", "LastModifiedDate", "StorageClass", "ETag", "IsMultipartUploaded", "ReplicationStatus", "EncryptionStatus",
		"ObjectLockRetainUntilDate", "ObjectLockMode", "ObjectLockLegalHoldStatus", "ObjectLockEventHoldStatus", "ObjectLockEventHoldDuration",
		"IntelligentTieringAccessTier", "BucketKeyStatus", "ChecksumAlgorithm", "ObjectAccessControlList", "ObjectOwner", "LifecycleExpirationDate",
		"IntelligentTieringReferenceDate"}
	// tieringDays are the days after which each Intelligent-Tiering archive tier may start.
	tieringDays = map[string][2]int32{"ARCHIVE_ACCESS": {90, 730}, "DEEP_ARCHIVE_ACCESS": {180, 730}}
)

func noSuchConfiguration() error {
	return s3Error("NoSuchConfiguration", http.StatusNotFound, "The specified configuration does not exist.")
}

// checkConfigID validates a configuration's ID, which the query names and the body repeats.
func checkConfigID(query, body string) error {
	switch {
	case !validConfigID.MatchString(query):
		return s3Error("InvalidConfigurationId", http.StatusBadRequest, "The specified configuration id is not valid.")
	case body != query:
		return invalidArgument("The Id in the configuration does not match the id in the request.")
	}
	return nil
}

// bucketArn checks a destination given as a bucket ARN.
func bucketArn(arn string) error {
	if name, ok := strings.CutPrefix(arn, "arn:aws:s3:::"); !ok || name == "" || strings.Contains(name, "/") {
		return invalidArgument("Invalid bucket ARN: " + arn)
	}
	return nil
}

// filterConditions counts how many of a filter's conditions are set. S3 takes at most
// one, combining several with And.
func filterConditions(set ...bool) int {
	n := 0
	for _, s := range set {
		if s {
			n++
		}
	}
	return n
}

func checkAnalytics(c *gen.AnalyticsConfiguration) error {
	if f := c.Filter; f != nil && filterConditions(f.Prefix != nil, f.Tag != nil, f.And != nil) > 1 {
		return malformedXML()
	}
	if c.StorageClassAnalysis == nil {
		return malformedXML()
	}
	if e := c.StorageClassAnalysis.DataExport; e != nil {
		d := e.Destination
		switch {
		case e.OutputSchemaVersion != "V_1", d == nil || d.S3BucketDestination == nil, d.S3BucketDestination.Format != "CSV":
			return malformedXML()
		}
		return bucketArn(d.S3BucketDestination.Bucket)
	}
	return nil
}

func checkInventory(c *gen.InventoryConfiguration) error {
	switch {
	case c.Destination == nil || c.Destination.S3BucketDestination == nil, c.IsEnabled == nil, c.Schedule == nil:
		return malformedXML()
	case !slices.Contains(inventoryFormats, c.Destination.S3BucketDestination.Format), !slices.Contains(inventoryVersions, c.IncludedObjectVersions),
		!slices.Contains(inventoryFreqs, c.Schedule.Frequency):
		return malformedXML()
	case slices.ContainsFunc(c.OptionalFields, func(f string) bool { return !slices.Contains(inventoryFields, f) }):
		return malformedXML()
	}
	if e := c.Destination.S3BucketDestination.Encryption; e != nil && (e.SSEKMS == nil) == (e.SSES3 == nil) {
		return malformedXML()
	}
	return bucketArn(c.Destination.S3BucketDestination.Bucket)
}

func checkMetrics(c *gen.MetricsConfiguration) error {
	if f := c.Filter; f != nil && filterConditions(f.Prefix != nil, f.Tag != nil, f.And != nil, f.AccessPointArn != nil) > 1 {
		return malformedXML()
	}
	return nil
}

func checkTiering(c *gen.IntelligentTieringConfiguration) error {
	switch {
	case c.Status != "Enabled" && c.Status != "Disabled", len(c.Tierings) == 0 || len(c.Tierings) > 2:
		return malformedXML()
	case c.Filter != nil && filterConditions(c.Filter.Prefix != "", c.Filter.Tag != nil, c.Filter.And != nil) > 1:
		return malformedXML()
	}
	seen := map[string]bool{}
	for _, t := range c.Tierings {
		bounds, ok := tieringDays[t.AccessTier]
		switch {
		case !ok || t.Days == nil || seen[t.AccessTier]:
			return malformedXML()
		case *t.Days < bounds[0] || *t.Days > bounds[1]:
			return invalidArgument("The number of days for " + t.AccessTier + " must be between " + strconv.Itoa(int(bounds[0])) + " and " + strconv.Itoa(int(bounds[1])) + ".")
		}
		seen[t.AccessTier] = true
	}
	return nil
}

// putConfig stores a named configuration, unless the bucket already has as many of its
// kind as it can.
func (s *Service) putConfig(ctx context.Context, bucket, kind, id string, value any) error {
	text, _ := json.Marshal(value) // Configurations hold only strings, numbers and booleans.
	var count int
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(id = ?), 0) > 0 FROM bucket_configs WHERE bucket = ? AND kind = ?`, id, bucket, kind).
		Scan(&count, &exists); err != nil {
		return err
	}
	if !exists && count >= maxBucketConfigs {
		return s3Error("TooManyConfigurations", http.StatusBadRequest, "You are attempting to create a new configuration but have already reached the 1,000-configuration limit.")
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO bucket_configs (bucket, kind, id, config) VALUES (?, ?, ?, ?)`, bucket, kind, id, string(text))
	return err
}

// getConfig reads a named configuration.
func getConfig[T any](ctx context.Context, s *Service, bucket, kind, id string) (*T, error) {
	var text string
	err := s.db.QueryRowContext(ctx, `SELECT config FROM bucket_configs WHERE bucket = ? AND kind = ? AND id = ?`, bucket, kind, id).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noSuchConfiguration()
	}
	if err != nil {
		return nil, err
	}
	var c T
	return &c, json.Unmarshal([]byte(text), &c)
}

// deleteConfig removes a named configuration, which must exist.
func (s *Service) deleteConfig(ctx context.Context, bucket, kind, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM bucket_configs WHERE bucket = ? AND kind = ? AND id = ?`, bucket, kind, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
		return noSuchConfiguration()
	}
	return nil
}

// configPage is one page of a bucket's configurations of a kind, by ID.
type configPage[T any] struct {
	items     []T
	next      string
	truncated bool
}

// listConfigs lists a bucket's configurations of a kind, after the continuation token.
func listConfigs[T any](ctx context.Context, s *Service, bucket, kind, token string) (configPage[T], error) {
	var page configPage[T]
	after, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return page, invalidArgument("The continuation token provided is incorrect")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, config FROM bucket_configs WHERE bucket = ? AND kind = ? AND id > ? ORDER BY id LIMIT ?`,
		bucket, kind, string(after), configPageSize+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.items) == configPageSize {
			page.truncated = true
			break
		}
		var id, text string
		var c T
		err := rows.Scan(&id, &text)
		if err == nil {
			err = json.Unmarshal([]byte(text), &c)
		}
		if err != nil {
			return page, err
		}
		page.items, page.next = append(page.items, c), base64.RawURLEncoding.EncodeToString([]byte(id))
	}
	if !page.truncated {
		page.next = ""
	}
	return page, rows.Err()
}

// PutBucketAnalyticsConfiguration sets a storage class analysis configuration.
func (s *Service) PutBucketAnalyticsConfiguration(ctx context.Context, in *gen.PutBucketAnalyticsConfigurationRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := firstError(checkConfigID(in.Id, in.AnalyticsConfiguration.Id), checkAnalytics(in.AnalyticsConfiguration)); err != nil {
		return nil, err
	}
	return &gen.Unit{}, s.putConfig(ctx, in.Bucket, analyticsKind, in.Id, in.AnalyticsConfiguration)
}

// GetBucketAnalyticsConfiguration returns a storage class analysis configuration.
func (s *Service) GetBucketAnalyticsConfiguration(ctx context.Context, in *gen.GetBucketAnalyticsConfigurationRequest) (*gen.GetBucketAnalyticsConfigurationOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	c, err := getConfig[gen.AnalyticsConfiguration](ctx, s, in.Bucket, analyticsKind, in.Id)
	if err != nil {
		return nil, err
	}
	return &gen.GetBucketAnalyticsConfigurationOutput{AnalyticsConfiguration: c}, nil
}

// DeleteBucketAnalyticsConfiguration removes a storage class analysis configuration.
func (s *Service) DeleteBucketAnalyticsConfiguration(ctx context.Context, in *gen.DeleteBucketAnalyticsConfigurationRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	return &gen.Unit{}, s.deleteConfig(ctx, in.Bucket, analyticsKind, in.Id)
}

// ListBucketAnalyticsConfigurations lists a bucket's storage class analysis configurations.
func (s *Service) ListBucketAnalyticsConfigurations(ctx context.Context, in *gen.ListBucketAnalyticsConfigurationsRequest) (*gen.ListBucketAnalyticsConfigurationsOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	page, err := listConfigs[gen.AnalyticsConfiguration](ctx, s, in.Bucket, analyticsKind, in.ContinuationToken)
	if err != nil {
		return nil, err
	}
	return &gen.ListBucketAnalyticsConfigurationsOutput{AnalyticsConfigurationList: page.items, IsTruncated: &page.truncated,
		ContinuationToken: in.ContinuationToken, NextContinuationToken: page.next}, nil
}

// PutBucketInventoryConfiguration sets an inventory configuration.
func (s *Service) PutBucketInventoryConfiguration(ctx context.Context, in *gen.PutBucketInventoryConfigurationRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := firstError(checkConfigID(in.Id, in.InventoryConfiguration.Id), checkInventory(in.InventoryConfiguration)); err != nil {
		return nil, err
	}
	return &gen.Unit{}, s.putConfig(ctx, in.Bucket, inventoryKind, in.Id, in.InventoryConfiguration)
}

// GetBucketInventoryConfiguration returns an inventory configuration.
func (s *Service) GetBucketInventoryConfiguration(ctx context.Context, in *gen.GetBucketInventoryConfigurationRequest) (*gen.GetBucketInventoryConfigurationOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	c, err := getConfig[gen.InventoryConfiguration](ctx, s, in.Bucket, inventoryKind, in.Id)
	if err != nil {
		return nil, err
	}
	return &gen.GetBucketInventoryConfigurationOutput{InventoryConfiguration: c}, nil
}

// DeleteBucketInventoryConfiguration removes an inventory configuration.
func (s *Service) DeleteBucketInventoryConfiguration(ctx context.Context, in *gen.DeleteBucketInventoryConfigurationRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	return &gen.Unit{}, s.deleteConfig(ctx, in.Bucket, inventoryKind, in.Id)
}

// ListBucketInventoryConfigurations lists a bucket's inventory configurations.
func (s *Service) ListBucketInventoryConfigurations(ctx context.Context, in *gen.ListBucketInventoryConfigurationsRequest) (*gen.ListBucketInventoryConfigurationsOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	page, err := listConfigs[gen.InventoryConfiguration](ctx, s, in.Bucket, inventoryKind, in.ContinuationToken)
	if err != nil {
		return nil, err
	}
	return &gen.ListBucketInventoryConfigurationsOutput{InventoryConfigurationList: page.items, IsTruncated: &page.truncated,
		ContinuationToken: in.ContinuationToken, NextContinuationToken: page.next}, nil
}

// PutBucketMetricsConfiguration sets a request metrics configuration.
func (s *Service) PutBucketMetricsConfiguration(ctx context.Context, in *gen.PutBucketMetricsConfigurationRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := firstError(checkConfigID(in.Id, in.MetricsConfiguration.Id), checkMetrics(in.MetricsConfiguration)); err != nil {
		return nil, err
	}
	return &gen.Unit{}, s.putConfig(ctx, in.Bucket, metricsKind, in.Id, in.MetricsConfiguration)
}

// GetBucketMetricsConfiguration returns a request metrics configuration.
func (s *Service) GetBucketMetricsConfiguration(ctx context.Context, in *gen.GetBucketMetricsConfigurationRequest) (*gen.GetBucketMetricsConfigurationOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	c, err := getConfig[gen.MetricsConfiguration](ctx, s, in.Bucket, metricsKind, in.Id)
	if err != nil {
		return nil, err
	}
	return &gen.GetBucketMetricsConfigurationOutput{MetricsConfiguration: c}, nil
}

// DeleteBucketMetricsConfiguration removes a request metrics configuration.
func (s *Service) DeleteBucketMetricsConfiguration(ctx context.Context, in *gen.DeleteBucketMetricsConfigurationRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	return &gen.Unit{}, s.deleteConfig(ctx, in.Bucket, metricsKind, in.Id)
}

// ListBucketMetricsConfigurations lists a bucket's request metrics configurations.
func (s *Service) ListBucketMetricsConfigurations(ctx context.Context, in *gen.ListBucketMetricsConfigurationsRequest) (*gen.ListBucketMetricsConfigurationsOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	page, err := listConfigs[gen.MetricsConfiguration](ctx, s, in.Bucket, metricsKind, in.ContinuationToken)
	if err != nil {
		return nil, err
	}
	return &gen.ListBucketMetricsConfigurationsOutput{MetricsConfigurationList: page.items, IsTruncated: &page.truncated,
		ContinuationToken: in.ContinuationToken, NextContinuationToken: page.next}, nil
}

// PutBucketIntelligentTieringConfiguration sets an Intelligent-Tiering archive configuration.
func (s *Service) PutBucketIntelligentTieringConfiguration(ctx context.Context, in *gen.PutBucketIntelligentTieringConfigurationRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := firstError(checkConfigID(in.Id, in.IntelligentTieringConfiguration.Id), checkTiering(in.IntelligentTieringConfiguration)); err != nil {
		return nil, err
	}
	return &gen.Unit{}, s.putConfig(ctx, in.Bucket, tieringKind, in.Id, in.IntelligentTieringConfiguration)
}

// GetBucketIntelligentTieringConfiguration returns an Intelligent-Tiering archive configuration.
func (s *Service) GetBucketIntelligentTieringConfiguration(ctx context.Context, in *gen.GetBucketIntelligentTieringConfigurationRequest) (*gen.GetBucketIntelligentTieringConfigurationOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	c, err := getConfig[gen.IntelligentTieringConfiguration](ctx, s, in.Bucket, tieringKind, in.Id)
	if err != nil {
		return nil, err
	}
	return &gen.GetBucketIntelligentTieringConfigurationOutput{IntelligentTieringConfiguration: c}, nil
}

// DeleteBucketIntelligentTieringConfiguration removes an Intelligent-Tiering archive configuration.
func (s *Service) DeleteBucketIntelligentTieringConfiguration(ctx context.Context, in *gen.DeleteBucketIntelligentTieringConfigurationRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	return &gen.Unit{}, s.deleteConfig(ctx, in.Bucket, tieringKind, in.Id)
}

// ListBucketIntelligentTieringConfigurations lists a bucket's Intelligent-Tiering archive configurations.
func (s *Service) ListBucketIntelligentTieringConfigurations(ctx context.Context, in *gen.ListBucketIntelligentTieringConfigurationsRequest) (*gen.ListBucketIntelligentTieringConfigurationsOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	page, err := listConfigs[gen.IntelligentTieringConfiguration](ctx, s, in.Bucket, tieringKind, in.ContinuationToken)
	if err != nil {
		return nil, err
	}
	return &gen.ListBucketIntelligentTieringConfigurationsOutput{IntelligentTieringConfigurationList: page.items, IsTruncated: &page.truncated,
		ContinuationToken: in.ContinuationToken, NextContinuationToken: page.next}, nil
}
