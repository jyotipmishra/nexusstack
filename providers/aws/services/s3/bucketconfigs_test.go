package s3

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// configFamily drives one kind of named configuration through its four operations.
type configFamily struct {
	kind   string
	valid  func(id string) any
	put    func(e *env, bucket, id string, c any) error
	get    func(e *env, bucket, id string) (string, error)
	del    func(e *env, bucket, id string) error
	list   func(e *env, bucket, token string) (ids []string, next string, truncated bool, err error)
	broken []any // Configurations S3 refuses, for the ID "x".
}

func ptrTo(s string) *string { return &s }

var families = []configFamily{
	{
		kind: analyticsKind,
		valid: func(id string) any {
			return &gen.AnalyticsConfiguration{Id: id, Filter: &gen.AnalyticsFilter{Prefix: ptrTo("logs/")}, StorageClassAnalysis: &gen.StorageClassAnalysis{
				DataExport: &gen.StorageClassAnalysisDataExport{OutputSchemaVersion: "V_1", Destination: &gen.AnalyticsExportDestination{
					S3BucketDestination: &gen.AnalyticsS3BucketDestination{Bucket: "arn:aws:s3:::reports", Format: "CSV"}}}}}
		},
		put: func(e *env, bucket, id string, c any) error {
			_, err := e.s.PutBucketAnalyticsConfiguration(e.ctx, &gen.PutBucketAnalyticsConfigurationRequest{Bucket: bucket, Id: id, AnalyticsConfiguration: c.(*gen.AnalyticsConfiguration)})
			return err
		},
		get: func(e *env, bucket, id string) (string, error) {
			out, err := e.s.GetBucketAnalyticsConfiguration(e.ctx, &gen.GetBucketAnalyticsConfigurationRequest{Bucket: bucket, Id: id})
			if err != nil {
				return "", err
			}
			return out.AnalyticsConfiguration.Id, nil
		},
		del: func(e *env, bucket, id string) error {
			_, err := e.s.DeleteBucketAnalyticsConfiguration(e.ctx, &gen.DeleteBucketAnalyticsConfigurationRequest{Bucket: bucket, Id: id})
			return err
		},
		list: func(e *env, bucket, token string) ([]string, string, bool, error) {
			out, err := e.s.ListBucketAnalyticsConfigurations(e.ctx, &gen.ListBucketAnalyticsConfigurationsRequest{Bucket: bucket, ContinuationToken: token})
			if err != nil {
				return nil, "", false, err
			}
			var ids []string
			for _, c := range out.AnalyticsConfigurationList {
				ids = append(ids, c.Id)
			}
			return ids, out.NextContinuationToken, *out.IsTruncated, nil
		},
		broken: []any{
			&gen.AnalyticsConfiguration{Id: "x"},
			&gen.AnalyticsConfiguration{Id: "x", StorageClassAnalysis: &gen.StorageClassAnalysis{}, Filter: &gen.AnalyticsFilter{Prefix: ptrTo("a"), Tag: &gen.Tag{Key: "k"}}},
			&gen.AnalyticsConfiguration{Id: "x", StorageClassAnalysis: &gen.StorageClassAnalysis{DataExport: &gen.StorageClassAnalysisDataExport{OutputSchemaVersion: "V_2"}}},
			&gen.AnalyticsConfiguration{Id: "x", StorageClassAnalysis: &gen.StorageClassAnalysis{DataExport: &gen.StorageClassAnalysisDataExport{OutputSchemaVersion: "V_1",
				Destination: &gen.AnalyticsExportDestination{S3BucketDestination: &gen.AnalyticsS3BucketDestination{Bucket: "reports", Format: "CSV"}}}}},
		},
	},
	{
		kind: inventoryKind,
		valid: func(id string) any {
			return &gen.InventoryConfiguration{Id: id, IsEnabled: ptr(true), IncludedObjectVersions: "Current", Schedule: &gen.InventorySchedule{Frequency: "Daily"},
				OptionalFields: []string{"Size", "ETag"}, Destination: &gen.InventoryDestination{S3BucketDestination: &gen.InventoryS3BucketDestination{
					Bucket: "arn:aws:s3:::reports", Format: "CSV", Encryption: &gen.InventoryEncryption{SSES3: &gen.SSES3{}}}}}
		},
		put: func(e *env, bucket, id string, c any) error {
			_, err := e.s.PutBucketInventoryConfiguration(e.ctx, &gen.PutBucketInventoryConfigurationRequest{Bucket: bucket, Id: id, InventoryConfiguration: c.(*gen.InventoryConfiguration)})
			return err
		},
		get: func(e *env, bucket, id string) (string, error) {
			out, err := e.s.GetBucketInventoryConfiguration(e.ctx, &gen.GetBucketInventoryConfigurationRequest{Bucket: bucket, Id: id})
			if err != nil {
				return "", err
			}
			return out.InventoryConfiguration.Id, nil
		},
		del: func(e *env, bucket, id string) error {
			_, err := e.s.DeleteBucketInventoryConfiguration(e.ctx, &gen.DeleteBucketInventoryConfigurationRequest{Bucket: bucket, Id: id})
			return err
		},
		list: func(e *env, bucket, token string) ([]string, string, bool, error) {
			out, err := e.s.ListBucketInventoryConfigurations(e.ctx, &gen.ListBucketInventoryConfigurationsRequest{Bucket: bucket, ContinuationToken: token})
			if err != nil {
				return nil, "", false, err
			}
			var ids []string
			for _, c := range out.InventoryConfigurationList {
				ids = append(ids, c.Id)
			}
			return ids, out.NextContinuationToken, *out.IsTruncated, nil
		},
		broken: func() []any {
			valid := func() *gen.InventoryConfiguration {
				return &gen.InventoryConfiguration{Id: "x", IsEnabled: ptr(true), IncludedObjectVersions: "All", Schedule: &gen.InventorySchedule{Frequency: "Weekly"},
					Destination: &gen.InventoryDestination{S3BucketDestination: &gen.InventoryS3BucketDestination{Bucket: "arn:aws:s3:::r", Format: "ORC"}}}
			}
			var out []any
			for _, f := range []func(*gen.InventoryConfiguration){
				func(c *gen.InventoryConfiguration) { c.Destination = nil },
				func(c *gen.InventoryConfiguration) { c.Destination.S3BucketDestination.Format = "XML" },
				func(c *gen.InventoryConfiguration) { c.OptionalFields = []string{"Colour"} },
				func(c *gen.InventoryConfiguration) {
					c.Destination.S3BucketDestination.Encryption = &gen.InventoryEncryption{SSES3: &gen.SSES3{}, SSEKMS: &gen.SSEKMS{KeyId: "k"}}
				},
				func(c *gen.InventoryConfiguration) { c.Destination.S3BucketDestination.Bucket = "arn:aws:s3:::r/x" },
			} {
				c := valid()
				f(c)
				out = append(out, c)
			}
			return out
		}(),
	},
	{
		kind: metricsKind,
		valid: func(id string) any {
			return &gen.MetricsConfiguration{Id: id, Filter: &gen.MetricsFilter{Tag: &gen.Tag{Key: "team", Value: "a"}}}
		},
		put: func(e *env, bucket, id string, c any) error {
			_, err := e.s.PutBucketMetricsConfiguration(e.ctx, &gen.PutBucketMetricsConfigurationRequest{Bucket: bucket, Id: id, MetricsConfiguration: c.(*gen.MetricsConfiguration)})
			return err
		},
		get: func(e *env, bucket, id string) (string, error) {
			out, err := e.s.GetBucketMetricsConfiguration(e.ctx, &gen.GetBucketMetricsConfigurationRequest{Bucket: bucket, Id: id})
			if err != nil {
				return "", err
			}
			return out.MetricsConfiguration.Id, nil
		},
		del: func(e *env, bucket, id string) error {
			_, err := e.s.DeleteBucketMetricsConfiguration(e.ctx, &gen.DeleteBucketMetricsConfigurationRequest{Bucket: bucket, Id: id})
			return err
		},
		list: func(e *env, bucket, token string) ([]string, string, bool, error) {
			out, err := e.s.ListBucketMetricsConfigurations(e.ctx, &gen.ListBucketMetricsConfigurationsRequest{Bucket: bucket, ContinuationToken: token})
			if err != nil {
				return nil, "", false, err
			}
			var ids []string
			for _, c := range out.MetricsConfigurationList {
				ids = append(ids, c.Id)
			}
			return ids, out.NextContinuationToken, *out.IsTruncated, nil
		},
		broken: []any{&gen.MetricsConfiguration{Id: "x", Filter: &gen.MetricsFilter{Prefix: ptrTo("a"), AccessPointArn: ptrTo("arn")}}},
	},
	{
		kind: tieringKind,
		valid: func(id string) any {
			return &gen.IntelligentTieringConfiguration{Id: id, Status: "Enabled", Filter: &gen.IntelligentTieringFilter{Prefix: "data/"},
				Tierings: []gen.Tiering{{AccessTier: "ARCHIVE_ACCESS", Days: ptr(int32(90))}, {AccessTier: "DEEP_ARCHIVE_ACCESS", Days: ptr(int32(180))}}}
		},
		put: func(e *env, bucket, id string, c any) error {
			_, err := e.s.PutBucketIntelligentTieringConfiguration(e.ctx, &gen.PutBucketIntelligentTieringConfigurationRequest{Bucket: bucket, Id: id,
				IntelligentTieringConfiguration: c.(*gen.IntelligentTieringConfiguration)})
			return err
		},
		get: func(e *env, bucket, id string) (string, error) {
			out, err := e.s.GetBucketIntelligentTieringConfiguration(e.ctx, &gen.GetBucketIntelligentTieringConfigurationRequest{Bucket: bucket, Id: id})
			if err != nil {
				return "", err
			}
			return out.IntelligentTieringConfiguration.Id, nil
		},
		del: func(e *env, bucket, id string) error {
			_, err := e.s.DeleteBucketIntelligentTieringConfiguration(e.ctx, &gen.DeleteBucketIntelligentTieringConfigurationRequest{Bucket: bucket, Id: id})
			return err
		},
		list: func(e *env, bucket, token string) ([]string, string, bool, error) {
			out, err := e.s.ListBucketIntelligentTieringConfigurations(e.ctx, &gen.ListBucketIntelligentTieringConfigurationsRequest{Bucket: bucket, ContinuationToken: token})
			if err != nil {
				return nil, "", false, err
			}
			var ids []string
			for _, c := range out.IntelligentTieringConfigurationList {
				ids = append(ids, c.Id)
			}
			return ids, out.NextContinuationToken, *out.IsTruncated, nil
		},
		broken: []any{
			&gen.IntelligentTieringConfiguration{Id: "x", Status: "On", Tierings: []gen.Tiering{{AccessTier: "ARCHIVE_ACCESS", Days: ptr(int32(90))}}},
			&gen.IntelligentTieringConfiguration{Id: "x", Status: "Enabled"},
			&gen.IntelligentTieringConfiguration{Id: "x", Status: "Enabled", Filter: &gen.IntelligentTieringFilter{Prefix: "a", Tag: &gen.Tag{Key: "k"}},
				Tierings: []gen.Tiering{{AccessTier: "ARCHIVE_ACCESS", Days: ptr(int32(90))}}},
			&gen.IntelligentTieringConfiguration{Id: "x", Status: "Enabled", Tierings: []gen.Tiering{{AccessTier: "COLD", Days: ptr(int32(90))}}},
			&gen.IntelligentTieringConfiguration{Id: "x", Status: "Enabled", Tierings: []gen.Tiering{{AccessTier: "ARCHIVE_ACCESS", Days: ptr(int32(90))},
				{AccessTier: "ARCHIVE_ACCESS", Days: ptr(int32(100))}}},
			&gen.IntelligentTieringConfiguration{Id: "x", Status: "Enabled", Tierings: []gen.Tiering{{AccessTier: "DEEP_ARCHIVE_ACCESS", Days: ptr(int32(90))}}},
		},
	},
}

func TestBucketConfigurations(t *testing.T) {
	for _, f := range families {
		t.Run(f.kind, func(t *testing.T) {
			e := newEnv(t)
			e.create(t, e.ctx, "bkt", nil)
			if ids, next, truncated, err := f.list(e, "bkt", ""); err != nil || ids != nil || next != "" || truncated {
				t.Fatalf("%v %q %v %v", ids, next, truncated, err)
			}
			if err := f.put(e, "bkt", "first", f.valid("first")); err != nil {
				t.Fatal(err)
			}
			if id, err := f.get(e, "bkt", "first"); err != nil || id != "first" {
				t.Fatal(id, err)
			}
			// Putting the same ID replaces it.
			if err := f.put(e, "bkt", "first", f.valid("first")); err != nil {
				t.Fatal(err)
			}
			// Lists come a page of 100 at a time, by ID.
			for i := range configPageSize {
				if err := f.put(e, "bkt", fmt.Sprintf("id-%03d", i), f.valid(fmt.Sprintf("id-%03d", i))); err != nil {
					t.Fatal(err)
				}
			}
			ids, next, truncated, err := f.list(e, "bkt", "")
			if err != nil || len(ids) != configPageSize || !truncated || ids[0] != "first" || ids[99] != "id-098" {
				t.Fatalf("%d %v %v %v", len(ids), truncated, ids[:2], err)
			}
			if ids, last, truncated, err := f.list(e, "bkt", next); err != nil || len(ids) != 1 || ids[0] != "id-099" || truncated || last != "" {
				t.Fatalf("%v %q %v %v", ids, last, truncated, err)
			}
			if err := f.del(e, "bkt", "first"); err != nil {
				t.Fatal(err)
			}
			_, err = f.get(e, "bkt", "first")
			wantCode(t, err, "NoSuchConfiguration", 404)
			wantCode(t, f.del(e, "bkt", "first"), "NoSuchConfiguration", 404)

			// A bucket can have 1,000 of each kind. One already there can still be replaced.
			e.sabotage(t, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 899)
				INSERT INTO bucket_configs SELECT 'bkt', '`+f.kind+`', 'zz-' || i, '{}' FROM n`)
			wantCode(t, f.put(e, "bkt", "one-more", f.valid("one-more")), "TooManyConfigurations", 400)
			if err := f.put(e, "bkt", "id-000", f.valid("id-000")); err != nil {
				t.Fatal(err)
			}
			// A deleted bucket takes its configurations with it.
			if _, err := e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "bkt"}); err != nil {
				t.Fatal(err)
			}
			e.create(t, e.ctx, "bkt", nil)
			if ids, _, _, err := f.list(e, "bkt", ""); err != nil || ids != nil {
				t.Fatal(ids, err)
			}
		})
	}
}

func TestBucketConfigurationErrors(t *testing.T) {
	for _, f := range families {
		t.Run(f.kind, func(t *testing.T) {
			e := newEnv(t)
			e.create(t, e.ctx, "bkt", nil)
			wantCode(t, f.put(e, "bkt", "bad id!", f.valid("bad id!")), "InvalidConfigurationId", 400)
			wantCode(t, f.put(e, "bkt", "a", f.valid("b")), "InvalidArgument", 400)
			for _, c := range f.broken {
				var refused *awserr.Error
				if err := f.put(e, "bkt", "x", c); !errors.As(err, &refused) || refused.Status != 400 {
					t.Errorf("%+v: %v", c, err)
				}
			}
			// An analytics configuration needn't export anything.
			if f.kind == analyticsKind {
				if err := f.put(e, "bkt", "plain", &gen.AnalyticsConfiguration{Id: "plain", StorageClassAnalysis: &gen.StorageClassAnalysis{}}); err != nil {
					t.Fatal(err)
				}
			}
			_, _, _, err := f.list(e, "bkt", "not base64!")
			wantCode(t, err, "InvalidArgument", 400)
		})
	}
}

// TestBucketConfigurationMissingBucket calls each operation directly: none works on a
// bucket that doesn't exist.
func TestBucketConfigurationMissingBucket(t *testing.T) {
	e := newEnv(t)
	b, id := "missing", "a"
	for _, call := range []func() error{
		func() error {
			_, err := e.s.PutBucketAnalyticsConfiguration(e.ctx, &gen.PutBucketAnalyticsConfigurationRequest{Bucket: b, Id: id, AnalyticsConfiguration: &gen.AnalyticsConfiguration{Id: id}})
			return err
		},
		func() error {
			_, err := e.s.GetBucketAnalyticsConfiguration(e.ctx, &gen.GetBucketAnalyticsConfigurationRequest{Bucket: b, Id: id})
			return err
		},
		func() error {
			_, err := e.s.DeleteBucketAnalyticsConfiguration(e.ctx, &gen.DeleteBucketAnalyticsConfigurationRequest{Bucket: b, Id: id})
			return err
		},
		func() error {
			_, err := e.s.ListBucketAnalyticsConfigurations(e.ctx, &gen.ListBucketAnalyticsConfigurationsRequest{Bucket: b})
			return err
		},
		func() error {
			_, err := e.s.PutBucketInventoryConfiguration(e.ctx, &gen.PutBucketInventoryConfigurationRequest{Bucket: b, Id: id, InventoryConfiguration: &gen.InventoryConfiguration{Id: id}})
			return err
		},
		func() error {
			_, err := e.s.GetBucketInventoryConfiguration(e.ctx, &gen.GetBucketInventoryConfigurationRequest{Bucket: b, Id: id})
			return err
		},
		func() error {
			_, err := e.s.DeleteBucketInventoryConfiguration(e.ctx, &gen.DeleteBucketInventoryConfigurationRequest{Bucket: b, Id: id})
			return err
		},
		func() error {
			_, err := e.s.ListBucketInventoryConfigurations(e.ctx, &gen.ListBucketInventoryConfigurationsRequest{Bucket: b})
			return err
		},
		func() error {
			_, err := e.s.PutBucketMetricsConfiguration(e.ctx, &gen.PutBucketMetricsConfigurationRequest{Bucket: b, Id: id, MetricsConfiguration: &gen.MetricsConfiguration{Id: id}})
			return err
		},
		func() error {
			_, err := e.s.GetBucketMetricsConfiguration(e.ctx, &gen.GetBucketMetricsConfigurationRequest{Bucket: b, Id: id})
			return err
		},
		func() error {
			_, err := e.s.DeleteBucketMetricsConfiguration(e.ctx, &gen.DeleteBucketMetricsConfigurationRequest{Bucket: b, Id: id})
			return err
		},
		func() error {
			_, err := e.s.ListBucketMetricsConfigurations(e.ctx, &gen.ListBucketMetricsConfigurationsRequest{Bucket: b})
			return err
		},
		func() error {
			_, err := e.s.PutBucketIntelligentTieringConfiguration(e.ctx, &gen.PutBucketIntelligentTieringConfigurationRequest{Bucket: b, Id: id,
				IntelligentTieringConfiguration: &gen.IntelligentTieringConfiguration{Id: id}})
			return err
		},
		func() error {
			_, err := e.s.GetBucketIntelligentTieringConfiguration(e.ctx, &gen.GetBucketIntelligentTieringConfigurationRequest{Bucket: b, Id: id})
			return err
		},
		func() error {
			_, err := e.s.DeleteBucketIntelligentTieringConfiguration(e.ctx, &gen.DeleteBucketIntelligentTieringConfigurationRequest{Bucket: b, Id: id})
			return err
		},
		func() error {
			_, err := e.s.ListBucketIntelligentTieringConfigurations(e.ctx, &gen.ListBucketIntelligentTieringConfigurationsRequest{Bucket: b})
			return err
		},
	} {
		wantCode(t, call(), "NoSuchBucket", 404)
	}
}

func TestBucketConfigurationDatabaseFailures(t *testing.T) {
	f := families[2]
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	if err := f.put(e, "bkt", "a", f.valid("a")); err != nil {
		t.Fatal(err)
	}
	e.sabotage(t, `CREATE TRIGGER t BEFORE INSERT ON bucket_configs BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER u BEFORE DELETE ON bucket_configs BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	wantInternal(t, f.put(e, "bkt", "b", f.valid("b")))
	wantInternal(t, f.del(e, "bkt", "a"))
	_, err := e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER t; DROP TRIGGER u; UPDATE bucket_configs SET config = 'not json'`)
	_, err = f.get(e, "bkt", "a")
	wantInternal(t, err)
	_, _, _, err = f.list(e, "bkt", "")
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE bucket_configs`)
	wantInternal(t, f.put(e, "bkt", "b", f.valid("b")))
	_, err = f.get(e, "bkt", "a")
	wantInternal(t, err)
	_, _, _, err = f.list(e, "bkt", "")
	wantInternal(t, err)
}
