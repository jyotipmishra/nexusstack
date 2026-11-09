package s3

import (
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func TestAccelerateConfiguration(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	got, err := e.s.GetBucketAccelerateConfiguration(e.ctx, &gen.GetBucketAccelerateConfigurationRequest{Bucket: "bkt"})
	if err != nil || got.Status != "" {
		t.Fatalf("%+v %v", got, err)
	}
	for _, status := range []string{"Enabled", "Suspended"} {
		if _, err := e.s.PutBucketAccelerateConfiguration(e.ctx, &gen.PutBucketAccelerateConfigurationRequest{Bucket: "bkt",
			AccelerateConfiguration: &gen.AccelerateConfiguration{Status: status}}); err != nil {
			t.Fatal(err)
		}
		if got, _ := e.s.GetBucketAccelerateConfiguration(e.ctx, &gen.GetBucketAccelerateConfigurationRequest{Bucket: "bkt"}); got.Status != status {
			t.Fatalf("%+v, want %s", got, status)
		}
	}
}

func TestAccelerateConfigurationErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.create(t, e.ctx, "my.bucket", nil)
	_, err := e.s.PutBucketAccelerateConfiguration(e.ctx, &gen.PutBucketAccelerateConfigurationRequest{Bucket: "bkt", AccelerateConfiguration: &gen.AccelerateConfiguration{Status: "On"}})
	wantCode(t, err, "MalformedXML", 400)
	_, err = e.s.PutBucketAccelerateConfiguration(e.ctx, &gen.PutBucketAccelerateConfigurationRequest{Bucket: "my.bucket", AccelerateConfiguration: &gen.AccelerateConfiguration{Status: "Enabled"}})
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.PutBucketAccelerateConfiguration(e.ctx, &gen.PutBucketAccelerateConfigurationRequest{Bucket: "missing", AccelerateConfiguration: &gen.AccelerateConfiguration{Status: "Enabled"}})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketAccelerateConfiguration(e.ctx, &gen.GetBucketAccelerateConfigurationRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestRequestPayment(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	if got, err := e.s.GetBucketRequestPayment(e.ctx, &gen.GetBucketRequestPaymentRequest{Bucket: "bkt"}); err != nil || got.Payer != "BucketOwner" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := e.s.PutBucketRequestPayment(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketRequestPaymentRequest{Bucket: "bkt",
		RequestPaymentConfiguration: &gen.RequestPaymentConfiguration{Payer: "Requester"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.s.GetBucketRequestPayment(e.ctx, &gen.GetBucketRequestPaymentRequest{Bucket: "bkt"}); got.Payer != "Requester" {
		t.Fatalf("%+v", got)
	}
}

func TestRequestPaymentErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	cfg := &gen.RequestPaymentConfiguration{Payer: "Requester"}
	_, err := e.s.PutBucketRequestPayment(e.ctx, &gen.PutBucketRequestPaymentRequest{Bucket: "bkt", RequestPaymentConfiguration: cfg})
	wantCode(t, err, "InvalidRequest", 400)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	_, err = e.s.PutBucketRequestPayment(ctx, &gen.PutBucketRequestPaymentRequest{Bucket: "bkt", RequestPaymentConfiguration: &gen.RequestPaymentConfiguration{Payer: "Anyone"}})
	wantCode(t, err, "MalformedXML", 400)
	_, err = e.s.PutBucketRequestPayment(ctx, &gen.PutBucketRequestPaymentRequest{Bucket: "missing", RequestPaymentConfiguration: cfg})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketRequestPayment(e.ctx, &gen.GetBucketRequestPaymentRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func (e *env) putLogging(t *testing.T, l *gen.LoggingEnabled) error {
	t.Helper()
	_, err := e.s.PutBucketLogging(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketLoggingRequest{Bucket: "bkt", BucketLoggingStatus: &gen.BucketLoggingStatus{LoggingEnabled: l}})
	return err
}

func TestBucketLogging(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.create(t, e.ctx, "logs", nil)
	got, err := e.s.GetBucketLogging(e.ctx, &gen.GetBucketLoggingRequest{Bucket: "bkt"})
	if err != nil || got.LoggingEnabled != nil {
		t.Fatalf("%+v %v", got, err)
	}
	if err := e.putLogging(t, &gen.LoggingEnabled{TargetBucket: "logs", TargetPrefix: "bkt/",
		TargetObjectKeyFormat: &gen.TargetObjectKeyFormat{PartitionedPrefix: &gen.PartitionedPrefix{PartitionDateSource: "EventTime"}}}); err != nil {
		t.Fatal(err)
	}
	got, err = e.s.GetBucketLogging(e.ctx, &gen.GetBucketLoggingRequest{Bucket: "bkt"})
	if l := got.LoggingEnabled; err != nil || l.TargetBucket != "logs" || l.TargetPrefix != "bkt/" || l.TargetObjectKeyFormat.PartitionedPrefix.PartitionDateSource != "EventTime" {
		t.Fatalf("%+v %v", got, err)
	}
	// A target bucket with ACLs can be given grants, kept as S3 keeps them.
	if _, err := e.s.PutBucketOwnershipControls(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketOwnershipControlsRequest{Bucket: "logs",
		OwnershipControls: ownershipRule("BucketOwnerPreferred")}); err != nil {
		t.Fatal(err)
	}
	if err := e.putLogging(t, &gen.LoggingEnabled{TargetBucket: "logs", TargetGrants: []gen.TargetGrant{
		{Grantee: &gen.Grantee{Type: "CanonicalUser", ID: otherID, DisplayName: "them"}, Permission: "READ"},
	}, TargetObjectKeyFormat: &gen.TargetObjectKeyFormat{SimplePrefix: &gen.SimplePrefix{}}}); err != nil {
		t.Fatal(err)
	}
	got, _ = e.s.GetBucketLogging(e.ctx, &gen.GetBucketLoggingRequest{Bucket: "bkt"})
	if g := got.LoggingEnabled.TargetGrants; len(g) != 1 || g[0].Grantee.ID != otherID || g[0].Grantee.DisplayName != "" {
		t.Fatalf("%+v", g)
	}
	// Without LoggingEnabled, logging is off.
	if err := e.putLogging(t, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.s.GetBucketLogging(e.ctx, &gen.GetBucketLoggingRequest{Bucket: "bkt"}); got.LoggingEnabled != nil {
		t.Fatalf("%+v", got)
	}
}

func TestBucketLoggingErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.create(t, e.ctx, "logs", nil)
	e.create(t, e.ctx, "eu-logs", &gen.CreateBucketConfiguration{LocationConstraint: "eu-west-1"})
	e.create(t, as(other, "us-east-1"), "their-logs", nil)
	_, err := e.s.PutBucketLogging(e.ctx, &gen.PutBucketLoggingRequest{Bucket: "bkt", BucketLoggingStatus: &gen.BucketLoggingStatus{}})
	wantCode(t, err, "InvalidRequest", 400)
	grant := func(g *gen.Grantee, permission string) []gen.TargetGrant {
		return []gen.TargetGrant{{Grantee: g, Permission: permission}}
	}
	for _, tc := range []struct {
		name   string
		l      gen.LoggingEnabled
		code   string
		status int
	}{
		{"missing target", gen.LoggingEnabled{TargetBucket: "missing"}, "InvalidTargetBucketForLogging", 400},
		{"another owner's target", gen.LoggingEnabled{TargetBucket: "their-logs"}, "InvalidTargetBucketForLogging", 400},
		{"another region", gen.LoggingEnabled{TargetBucket: "eu-logs"}, "CrossLocationLoggingProhibitted", 403},
		{"grants without ACLs", gen.LoggingEnabled{TargetBucket: "logs", TargetGrants: grant(&gen.Grantee{Type: "CanonicalUser", ID: otherID}, "READ")},
			"InvalidTargetBucketForLogging", 400},
		{"both key formats", gen.LoggingEnabled{TargetBucket: "logs", TargetObjectKeyFormat: &gen.TargetObjectKeyFormat{SimplePrefix: &gen.SimplePrefix{},
			PartitionedPrefix: &gen.PartitionedPrefix{PartitionDateSource: "EventTime"}}}, "MalformedXML", 400},
		{"date source", gen.LoggingEnabled{TargetBucket: "logs", TargetObjectKeyFormat: &gen.TargetObjectKeyFormat{PartitionedPrefix: &gen.PartitionedPrefix{}}}, "MalformedXML", 400},
	} {
		t.Run(tc.name, func(t *testing.T) { wantCode(t, e.putLogging(t, &tc.l), tc.code, tc.status) })
	}
	// With ACLs on the target, grants are checked.
	if _, err := e.s.PutBucketOwnershipControls(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketOwnershipControlsRequest{Bucket: "logs",
		OwnershipControls: ownershipRule("ObjectWriter")}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		grants []gen.TargetGrant
		code   string
	}{
		{grant(nil, "READ"), "MalformedXML"},
		{grant(&gen.Grantee{Type: "CanonicalUser", ID: otherID}, "READ_ACP"), "MalformedXML"},
		{grant(&gen.Grantee{Type: "CanonicalUser", ID: "short"}, "READ"), "InvalidArgument"},
	} {
		wantCode(t, e.putLogging(t, &gen.LoggingEnabled{TargetBucket: "logs", TargetGrants: tc.grants}), tc.code, 400)
	}
	_, err = e.s.PutBucketLogging(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketLoggingRequest{Bucket: "missing", BucketLoggingStatus: &gen.BucketLoggingStatus{}})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketLogging(e.ctx, &gen.GetBucketLoggingRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestConfigDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.create(t, e.ctx, "logs", nil)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	e.sabotage(t, `CREATE TRIGGER no_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.s.PutBucketAccelerateConfiguration(e.ctx, &gen.PutBucketAccelerateConfigurationRequest{Bucket: "bkt", AccelerateConfiguration: &gen.AccelerateConfiguration{Status: "Enabled"}})
	wantInternal(t, err)
	_, err = e.s.PutBucketRequestPayment(ctx, &gen.PutBucketRequestPaymentRequest{Bucket: "bkt", RequestPaymentConfiguration: &gen.RequestPaymentConfiguration{Payer: "Requester"}})
	wantInternal(t, err)
	wantInternal(t, e.putLogging(t, &gen.LoggingEnabled{TargetBucket: "logs"}))
	e.sabotage(t, `DROP TRIGGER no_update; UPDATE buckets SET logging = 'not json'`)
	_, err = e.s.GetBucketLogging(e.ctx, &gen.GetBucketLoggingRequest{Bucket: "bkt"})
	wantInternal(t, err)
	// A target that can't be read fails the request.
	e.sabotage(t, `UPDATE buckets SET public_access = 'x' WHERE name = 'logs'`)
	wantInternal(t, e.putLogging(t, &gen.LoggingEnabled{TargetBucket: "logs"}))
	e.sabotage(t, `ALTER TABLE buckets DROP COLUMN logging; ALTER TABLE buckets DROP COLUMN accelerate; ALTER TABLE buckets DROP COLUMN request_payer`)
	_, err = e.s.GetBucketLogging(e.ctx, &gen.GetBucketLoggingRequest{Bucket: "bkt"})
	wantInternal(t, err)
	_, err = e.s.GetBucketAccelerateConfiguration(e.ctx, &gen.GetBucketAccelerateConfigurationRequest{Bucket: "bkt"})
	wantInternal(t, err)
	_, err = e.s.GetBucketRequestPayment(e.ctx, &gen.GetBucketRequestPaymentRequest{Bucket: "bkt"})
	wantInternal(t, err)
}
