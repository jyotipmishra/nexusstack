package s3

import (
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// lockedBucket creates a bucket with Object Lock, as CreateBucket can.
func lockedBucket(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	if _, err := e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "bkt", ObjectLockEnabledForBucket: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	return e
}

func lockRule(mode string, days, years *int32) *gen.ObjectLockConfiguration {
	return &gen.ObjectLockConfiguration{ObjectLockEnabled: "Enabled", Rule: &gen.ObjectLockRule{DefaultRetention: &gen.DefaultRetention{Mode: mode, Days: days, Years: years}}}
}

func (e *env) putLocked(t *testing.T, key, mode string, until time.Time) string {
	t.Helper()
	return e.put(t, withHeaders(e.ctx, "Content-MD5", "x"), "bkt", key, "x", func(in *gen.PutObjectRequest) {
		in.ObjectLockMode, in.ObjectLockRetainUntilDate = mode, &until
	}).VersionId
}

func (e *env) deleteVersion(key, version string, bypass bool) error {
	_, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: key, VersionId: version, BypassGovernanceRetention: &bypass})
	return err
}

func (e *env) setRetention(key, version, mode string, until *time.Time, bypass bool) error {
	_, err := e.s.PutObjectRetention(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutObjectRetentionRequest{Bucket: "bkt", Key: key, VersionId: version,
		Retention: &gen.ObjectLockRetention{Mode: mode, RetainUntilDate: until}, BypassGovernanceRetention: &bypass})
	return err
}

func (e *env) setLegalHold(key, version, status string) error {
	_, err := e.s.PutObjectLegalHold(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutObjectLegalHoldRequest{Bucket: "bkt", Key: key, VersionId: version,
		LegalHold: &gen.ObjectLockLegalHold{Status: status}})
	return err
}

func TestObjectLockConfiguration(t *testing.T) {
	e := lockedBucket(t)
	// A bucket created with Object Lock is versioned, and can't stop being so.
	if got, _ := e.s.GetBucketVersioning(e.ctx, &gen.GetBucketVersioningRequest{Bucket: "bkt"}); got.Status != "Enabled" {
		t.Fatalf("%+v", got)
	}
	_, err := e.s.PutBucketVersioning(e.ctx, &gen.PutBucketVersioningRequest{Bucket: "bkt", VersioningConfiguration: &gen.VersioningConfiguration{Status: "Suspended"}})
	wantCode(t, err, "InvalidBucketState", 409)
	got, err := e.s.GetObjectLockConfiguration(e.ctx, &gen.GetObjectLockConfigurationRequest{Bucket: "bkt"})
	if err != nil || got.ObjectLockConfiguration.ObjectLockEnabled != "Enabled" || got.ObjectLockConfiguration.Rule != nil {
		t.Fatalf("%+v %v", got, err)
	}
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	if _, err := e.s.PutObjectLockConfiguration(ctx, &gen.PutObjectLockConfigurationRequest{Bucket: "bkt", ObjectLockConfiguration: lockRule("GOVERNANCE", ptr(int32(5)), nil)}); err != nil {
		t.Fatal(err)
	}
	got, _ = e.s.GetObjectLockConfiguration(e.ctx, &gen.GetObjectLockConfigurationRequest{Bucket: "bkt"})
	if r := got.ObjectLockConfiguration.Rule.DefaultRetention; r.Mode != "GOVERNANCE" || *r.Days != 5 {
		t.Fatalf("%+v", r)
	}

	// An existing bucket can take Object Lock once it's versioned.
	e.create(t, e.ctx, "plain", nil)
	_, err = e.s.GetObjectLockConfiguration(e.ctx, &gen.GetObjectLockConfigurationRequest{Bucket: "plain"})
	if e := wantCode(t, err, "ObjectLockConfigurationNotFoundError", 404); e.Fields["BucketName"] != "plain" {
		t.Fatal(e.Fields)
	}
	enable := &gen.ObjectLockConfiguration{ObjectLockEnabled: "Enabled"}
	_, err = e.s.PutObjectLockConfiguration(ctx, &gen.PutObjectLockConfigurationRequest{Bucket: "plain", ObjectLockConfiguration: enable})
	wantCode(t, err, "InvalidBucketState", 409)
	e.setVersioning(t, "plain", "Enabled")
	if _, err := e.s.PutObjectLockConfiguration(ctx, &gen.PutObjectLockConfigurationRequest{Bucket: "plain", ObjectLockConfiguration: enable}); err != nil {
		t.Fatal(err)
	}
}

func TestObjectLockConfigurationErrors(t *testing.T) {
	e := lockedBucket(t)
	_, err := e.s.PutObjectLockConfiguration(e.ctx, &gen.PutObjectLockConfigurationRequest{Bucket: "bkt", ObjectLockConfiguration: lockRule("GOVERNANCE", ptr(int32(1)), nil)})
	wantCode(t, err, "InvalidRequest", 400)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	hold := lockRule("GOVERNANCE", ptr(int32(1)), nil)
	hold.Rule.DefaultRetention.DefaultEventHold = &gen.EventHoldDuration{}
	for _, tc := range []struct {
		name   string
		c      *gen.ObjectLockConfiguration
		code   string
		status int
	}{
		{"none", nil, "MalformedXML", 400},
		{"not enabled", &gen.ObjectLockConfiguration{ObjectLockEnabled: "Disabled"}, "MalformedXML", 400},
		{"rule without retention", &gen.ObjectLockConfiguration{ObjectLockEnabled: "Enabled", Rule: &gen.ObjectLockRule{}}, "MalformedXML", 400},
		{"mode", lockRule("STRICT", ptr(int32(1)), nil), "MalformedXML", 400},
		{"days and years", lockRule("GOVERNANCE", ptr(int32(1)), ptr(int32(1))), "MalformedXML", 400},
		{"neither", lockRule("GOVERNANCE", nil, nil), "MalformedXML", 400},
		{"zero", lockRule("GOVERNANCE", ptr(int32(0)), nil), "InvalidArgument", 400},
		{"event hold", hold, "NotImplemented", 501},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.s.PutObjectLockConfiguration(ctx, &gen.PutObjectLockConfigurationRequest{Bucket: "bkt", ObjectLockConfiguration: tc.c})
			wantCode(t, err, tc.code, tc.status)
		})
	}
	_, err = e.s.PutObjectLockConfiguration(ctx, &gen.PutObjectLockConfigurationRequest{Bucket: "missing", ObjectLockConfiguration: lockRule("GOVERNANCE", ptr(int32(1)), nil)})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetObjectLockConfiguration(e.ctx, &gen.GetObjectLockConfigurationRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestObjectRetention(t *testing.T) {
	e := lockedBucket(t)
	until := start.Add(48 * time.Hour)
	v := e.putLocked(t, "k", "GOVERNANCE", until)
	head, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k"})
	if err != nil || head.ObjectLockMode != "GOVERNANCE" || !head.ObjectLockRetainUntilDate.Equal(until) || head.ObjectLockLegalHoldStatus != "" {
		t.Fatalf("%+v %v", head, err)
	}
	got, err := e.s.GetObjectRetention(e.ctx, &gen.GetObjectRetentionRequest{Bucket: "bkt", Key: "k"})
	if err != nil || got.Retention.Mode != "GOVERNANCE" || !got.Retention.RetainUntilDate.Equal(until) {
		t.Fatalf("%+v %v", got, err)
	}
	// A retained version can't be deleted without a bypass, but a delete marker can go on top.
	wantCode(t, e.deleteVersion("k", v, false), "AccessDenied", 403)
	if err := e.deleteVersion("k", "", false); err != nil {
		t.Fatal(err)
	}
	// Retention can be extended, but shortening or removing it needs a bypass.
	later, earlier := until.Add(time.Hour), until.Add(-time.Hour)
	if err := e.setRetention("k", v, "GOVERNANCE", &later, false); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.setRetention("k", v, "GOVERNANCE", &earlier, false), "AccessDenied", 403)
	wantCode(t, e.setRetention("k", v, "", nil, false), "AccessDenied", 403)
	if err := e.setRetention("k", v, "GOVERNANCE", &earlier, true); err != nil {
		t.Fatal(err)
	}
	if err := e.deleteVersion("k", v, true); err != nil {
		t.Fatal(err)
	}

	// Compliance mode gives way to nothing until it ends.
	v = e.putLocked(t, "c", "COMPLIANCE", until)
	wantCode(t, e.deleteVersion("c", v, true), "AccessDenied", 403)
	wantCode(t, e.setRetention("c", v, "COMPLIANCE", &earlier, true), "AccessDenied", 403)
	wantCode(t, e.setRetention("c", v, "GOVERNANCE", &later, true), "AccessDenied", 403)
	if err := e.setRetention("c", v, "COMPLIANCE", &later, false); err != nil {
		t.Fatal(err)
	}
	e.setClock(later)
	if err := e.deleteVersion("c", v, false); err != nil {
		t.Fatal(err)
	}

	// Retention can be removed once it's over, and then there's none to read.
	v = e.putLocked(t, "g", "GOVERNANCE", later.Add(time.Hour))
	e.setClock(later.Add(2 * time.Hour))
	if err := e.setRetention("g", v, "", nil, false); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetObjectRetention(e.ctx, &gen.GetObjectRetentionRequest{Bucket: "bkt", Key: "g"})
	wantCode(t, err, "NoSuchObjectLockConfiguration", 404)
	// A version without retention can be given some.
	future := later.Add(24 * time.Hour)
	if err := e.setRetention("g", "", "GOVERNANCE", &future, false); err != nil {
		t.Fatal(err)
	}
}

func TestLegalHold(t *testing.T) {
	e := lockedBucket(t)
	v := e.put(t, withHeaders(e.ctx, "Content-MD5", "x"), "bkt", "k", "x", func(in *gen.PutObjectRequest) { in.ObjectLockLegalHoldStatus = "ON" }).VersionId
	got, err := e.s.GetObjectLegalHold(e.ctx, &gen.GetObjectLegalHoldRequest{Bucket: "bkt", Key: "k"})
	if err != nil || got.LegalHold.Status != "ON" {
		t.Fatalf("%+v %v", got, err)
	}
	if head, _ := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k"}); head.ObjectLockLegalHoldStatus != "ON" || head.ObjectLockMode != "" {
		t.Fatalf("%+v", head)
	}
	// A legal hold stops deletion, whatever the bypass, until it's lifted.
	wantCode(t, e.deleteVersion("k", v, true), "AccessDenied", 403)
	if err := e.setLegalHold("k", v, "OFF"); err != nil {
		t.Fatal(err)
	}
	if err := e.deleteVersion("k", v, false); err != nil {
		t.Fatal(err)
	}
	e.put(t, e.ctx, "bkt", "free", "x")
	_, err = e.s.GetObjectLegalHold(e.ctx, &gen.GetObjectLegalHoldRequest{Bucket: "bkt", Key: "free"})
	wantCode(t, err, "NoSuchObjectLockConfiguration", 404)
}

func TestDefaultRetention(t *testing.T) {
	e := lockedBucket(t)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	if _, err := e.s.PutObjectLockConfiguration(ctx, &gen.PutObjectLockConfigurationRequest{Bucket: "bkt", ObjectLockConfiguration: lockRule("COMPLIANCE", nil, ptr(int32(1)))}); err != nil {
		t.Fatal(err)
	}
	// Writes without their own retention get the default, however they're made.
	e.put(t, e.ctx, "bkt", "src", "x")
	if _, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "copy", CopySource: "bkt/src"}); err != nil {
		t.Fatal(err)
	}
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "big"})
	p := e.uploadPart(t, "big", id, 1, "part")
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p)}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"src", "copy", "big"} {
		got, err := e.s.GetObjectRetention(e.ctx, &gen.GetObjectRetentionRequest{Bucket: "bkt", Key: key})
		if err != nil || got.Retention.Mode != "COMPLIANCE" || !got.Retention.RetainUntilDate.Equal(start.AddDate(1, 0, 0)) {
			t.Fatalf("%s: %+v %v", key, got, err)
		}
	}
	// A request's own retention wins over the default.
	until := start.Add(time.Hour)
	if _, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "own", CopySource: "bkt/src", ObjectLockMode: "GOVERNANCE",
		ObjectLockRetainUntilDate: &until, ObjectLockLegalHoldStatus: "ON"}); err != nil {
		t.Fatal(err)
	}
	head, _ := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "own"})
	if head.ObjectLockMode != "GOVERNANCE" || !head.ObjectLockRetainUntilDate.Equal(until) || head.ObjectLockLegalHoldStatus != "ON" {
		t.Fatalf("%+v", head)
	}
}

func TestObjectLockWithDeletesAndLifecycle(t *testing.T) {
	e := lockedBucket(t)
	until := start.AddDate(0, 0, 30)
	locked := e.putLocked(t, "locked", "GOVERNANCE", until)
	free := e.put(t, e.ctx, "bkt", "free", "x").VersionId
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	out, err := e.s.DeleteObjects(ctx, &gen.DeleteObjectsRequest{Bucket: "bkt", Delete: &gen.Delete{Objects: []gen.ObjectIdentifier{
		{Key: "locked", VersionId: locked}, {Key: "free", VersionId: free},
	}}})
	if err != nil || len(out.Deleted) != 1 || len(out.Errors) != 1 || out.Errors[0].Code != "AccessDenied" {
		t.Fatalf("%+v %v", out, err)
	}
	// Lifecycle rules don't remove a locked version, even once it's noncurrent.
	e.put(t, e.ctx, "bkt", "locked", "newer")
	e.putLifecycle(t, gen.LifecycleRule{Status: "Enabled", NoncurrentVersionExpiration: &gen.NoncurrentVersionExpiration{NoncurrentDays: days(1)}})
	e.runAt(t, start.AddDate(0, 0, 5))
	if _, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "locked", VersionId: locked}); err != nil {
		t.Fatal(err)
	}
	e.runAt(t, until)
	_, err = e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "locked", VersionId: locked})
	wantCode(t, err, "NoSuchVersion", 404)
	// A bypass gets through governance mode in a batch too.
	v := e.putLocked(t, "batch", "GOVERNANCE", start.AddDate(1, 0, 0))
	out, err = e.s.DeleteObjects(ctx, &gen.DeleteObjectsRequest{Bucket: "bkt", BypassGovernanceRetention: ptr(true), Delete: &gen.Delete{Objects: []gen.ObjectIdentifier{{Key: "batch", VersionId: v}}}})
	if err != nil || len(out.Deleted) != 1 {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestObjectLockErrors(t *testing.T) {
	e := lockedBucket(t)
	e.create(t, e.ctx, "plain", nil)
	e.put(t, e.ctx, "plain", "k", "x")
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	past, future := start.Add(-time.Hour), start.Add(time.Hour)
	for _, tc := range []struct {
		name string
		in   gen.PutObjectRequest
		code string
	}{
		{"mode without a date", gen.PutObjectRequest{ObjectLockMode: "GOVERNANCE"}, "InvalidArgument"},
		{"date without a mode", gen.PutObjectRequest{ObjectLockRetainUntilDate: &future}, "InvalidArgument"},
		{"unknown mode", gen.PutObjectRequest{ObjectLockMode: "FOREVER", ObjectLockRetainUntilDate: &future}, "InvalidArgument"},
		{"date in the past", gen.PutObjectRequest{ObjectLockMode: "GOVERNANCE", ObjectLockRetainUntilDate: &past}, "InvalidArgument"},
		{"legal hold value", gen.PutObjectRequest{ObjectLockLegalHoldStatus: "MAYBE"}, "InvalidArgument"},
		{"bucket without Object Lock", gen.PutObjectRequest{Bucket: "plain", ObjectLockLegalHoldStatus: "ON"}, "InvalidRequest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.Key, tc.in.Body = "k", body("x")
			if tc.in.Bucket == "" {
				tc.in.Bucket = "bkt"
			}
			_, err := e.s.PutObject(ctx, &tc.in)
			wantCode(t, err, tc.code, 400)
		})
	}
	// Setting Object Lock on an upload needs an integrity check.
	_, err := e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body("x"), ObjectLockLegalHoldStatus: "ON"})
	wantCode(t, err, "InvalidRequest", 400)
	// A checksum trailer, which streamed uploads send, is one.
	if _, err := e.s.PutObject(withHeaders(e.ctx, "X-Amz-Trailer", "x-amz-checksum-crc32"), &gen.PutObjectRequest{Bucket: "bkt", Key: "held",
		Body: body("x"), ObjectLockLegalHoldStatus: "ON"}); err != nil {
		t.Fatal(err)
	}

	v := e.put(t, e.ctx, "bkt", "k", "x").VersionId
	for _, tc := range []struct {
		name string
		r    *gen.ObjectLockRetention
		code string
		want int
	}{
		{"mode without a date", &gen.ObjectLockRetention{Mode: "GOVERNANCE"}, "MalformedXML", 400},
		{"unknown mode", &gen.ObjectLockRetention{Mode: "FOREVER", RetainUntilDate: &future}, "MalformedXML", 400},
		{"date in the past", &gen.ObjectLockRetention{Mode: "GOVERNANCE", RetainUntilDate: &past}, "InvalidArgument", 400},
		{"event hold", &gen.ObjectLockRetention{EventHold: "ON"}, "NotImplemented", 501},
	} {
		_, err := e.s.PutObjectRetention(ctx, &gen.PutObjectRetentionRequest{Bucket: "bkt", Key: "k", VersionId: v, Retention: tc.r})
		wantCode(t, err, tc.code, tc.want)
	}
	// Without a body, retention is removed, which is fine for a version that has none.
	if _, err := e.s.PutObjectRetention(ctx, &gen.PutObjectRetentionRequest{Bucket: "bkt", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.PutObjectRetention(e.ctx, &gen.PutObjectRetentionRequest{Bucket: "bkt", Key: "k"})
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.PutObjectRetention(ctx, &gen.PutObjectRetentionRequest{Bucket: "plain", Key: "k"})
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.PutObjectRetention(ctx, &gen.PutObjectRetentionRequest{Bucket: "bkt", Key: "missing"})
	wantCode(t, err, "NoSuchKey", 404)
	_, err = e.s.PutObjectRetention(ctx, &gen.PutObjectRetentionRequest{Bucket: "missing", Key: "k"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetObjectRetention(e.ctx, &gen.GetObjectRetentionRequest{Bucket: "plain", Key: "k"})
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.GetObjectRetention(e.ctx, &gen.GetObjectRetentionRequest{Bucket: "missing", Key: "k"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetObjectRetention(e.ctx, &gen.GetObjectRetentionRequest{Bucket: "bkt", Key: "missing"})
	wantCode(t, err, "NoSuchKey", 404)

	wantCode(t, e.setLegalHold("k", "", "MAYBE"), "MalformedXML", 400)
	_, err = e.s.PutObjectLegalHold(ctx, &gen.PutObjectLegalHoldRequest{Bucket: "bkt", Key: "k"})
	wantCode(t, err, "MalformedXML", 400)
	_, err = e.s.PutObjectLegalHold(e.ctx, &gen.PutObjectLegalHoldRequest{Bucket: "bkt", Key: "k", LegalHold: &gen.ObjectLockLegalHold{Status: "ON"}})
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.PutObjectLegalHold(ctx, &gen.PutObjectLegalHoldRequest{Bucket: "missing", Key: "k", LegalHold: &gen.ObjectLockLegalHold{Status: "ON"}})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetObjectLegalHold(e.ctx, &gen.GetObjectLegalHoldRequest{Bucket: "plain", Key: "k"})
	wantCode(t, err, "InvalidRequest", 400)
	// A delete marker has no lock.
	marker, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.setLegalHold("k", marker.VersionId, "ON"), "MethodNotAllowed", 405)
}

func TestObjectLockDatabaseFailures(t *testing.T) {
	e := lockedBucket(t)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	v := e.put(t, e.ctx, "bkt", "k", "x").VersionId
	e.put(t, e.ctx, "bkt", "k", "newer")
	future := start.Add(time.Hour)
	if err := e.setRetention("k", v, "GOVERNANCE", &future, false); err != nil {
		t.Fatal(err)
	}

	e.sabotage(t, `CREATE TRIGGER no_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.s.PutObjectLockConfiguration(ctx, &gen.PutObjectLockConfigurationRequest{Bucket: "bkt", ObjectLockConfiguration: lockRule("GOVERNANCE", ptr(int32(1)), nil)})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER no_update; CREATE TRIGGER no_lock BEFORE INSERT ON object_locks BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	wantInternal(t, e.setLegalHold("k", v, "ON"))
	_, err = e.s.PutObject(ctx, &gen.PutObjectRequest{Bucket: "bkt", Key: "k", Body: body("x"), ObjectLockLegalHoldStatus: "ON"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER no_lock; CREATE TRIGGER no_unlock BEFORE DELETE ON object_locks BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	wantInternal(t, e.setRetention("k", v, "", nil, true))
	wantInternal(t, e.deleteVersion("k", v, true))
	e.sabotage(t, `DROP TRIGGER no_unlock; INSERT OR REPLACE INTO object_locks VALUES ('bkt', 'k', '`+v+`', 'GOVERNANCE', 'x', '')`)
	_, err = e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "k", VersionId: v})
	wantInternal(t, err)
	wantInternal(t, e.setRetention("k", v, "GOVERNANCE", &future, false))
	wantInternal(t, e.deleteVersion("k", v, false))
	_, err = e.s.GetObjectRetention(e.ctx, &gen.GetObjectRetentionRequest{Bucket: "bkt", Key: "k", VersionId: v})
	wantInternal(t, err)
	e.putLifecycle(t, gen.LifecycleRule{Status: "Enabled", NoncurrentVersionExpiration: &gen.NoncurrentVersionExpiration{NoncurrentDays: days(1)}})
	e.setClock(start.AddDate(0, 0, 3))
	if err := e.s.runLifecycle(e.ctx, scheduler.Timer{}); err == nil {
		t.Fatal("a lock that can't be read didn't fail the run")
	}
}
