package s3

import (
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func (e *env) putLifecycle(t *testing.T, rules ...gen.LifecycleRule) {
	t.Helper()
	if _, err := e.s.PutBucketLifecycleConfiguration(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketLifecycleConfigurationRequest{Bucket: "bkt",
		LifecycleConfiguration: &gen.BucketLifecycleConfiguration{Rules: rules}}); err != nil {
		t.Fatal(err)
	}
}

// setClock moves the clock forward to a time.
func (e *env) setClock(at time.Time) { e.clock.Advance(at.Sub(e.clock.Now())) }

// runAt moves the clock to a time and runs the lifecycle rules, as the daily timer does.
func (e *env) runAt(t *testing.T, at time.Time) {
	t.Helper()
	e.setClock(at)
	if err := e.s.runLifecycle(e.ctx, scheduler.Timer{}); err != nil {
		t.Fatal(err)
	}
}

// keys lists the bucket's keys and versions as "key@contents-or-marker" entries.
func (e *env) keys(t *testing.T) string {
	t.Helper()
	listing, _ := e.versions(t, gen.ListObjectVersionsRequest{})
	return listing
}

func (e *env) classOf(t *testing.T, key, version string) string {
	t.Helper()
	o, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: key, VersionId: version})
	if err != nil {
		t.Fatal(err)
	}
	if o.StorageClass == "" {
		return "STANDARD"
	}
	return o.StorageClass
}

func days(n int32) *int32 { return &n }

func at(days int, hour int) time.Time {
	return start.AddDate(0, 0, days).Add(time.Duration(hour) * time.Hour)
}

func TestBucketLifecycle(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.GetBucketLifecycleConfiguration(e.ctx, &gen.GetBucketLifecycleConfigurationRequest{Bucket: "bkt"})
	if e := wantCode(t, err, "NoSuchLifecycleConfiguration", 404); e.Fields["BucketName"] != "bkt" {
		t.Fatal(e.Fields)
	}
	until := start.AddDate(1, 0, 0)
	e.putLifecycle(t, gen.LifecycleRule{ID: "logs", Status: "Enabled", Filter: &gen.LifecycleRuleFilter{Prefix: "logs/"}, Expiration: &gen.LifecycleExpiration{Date: &until}},
		gen.LifecycleRule{Status: "Disabled", Prefix: "tmp/", Transitions: []gen.Transition{{Days: days(0), StorageClass: "GLACIER"}}})
	got, err := e.s.GetBucketLifecycleConfiguration(e.ctx, &gen.GetBucketLifecycleConfigurationRequest{Bucket: "bkt"})
	if err != nil || len(got.Rules) != 2 || !got.Rules[0].Expiration.Date.Equal(until) || got.Rules[1].Prefix != "tmp/" ||
		got.TransitionDefaultMinimumObjectSize != "all_storage_classes_128K" {
		t.Fatalf("%+v %v", got, err)
	}
	out, err := e.s.PutBucketLifecycleConfiguration(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketLifecycleConfigurationRequest{Bucket: "bkt",
		TransitionDefaultMinimumObjectSize: "varies_by_storage_class", LifecycleConfiguration: &gen.BucketLifecycleConfiguration{Rules: got.Rules}})
	if err != nil || out.TransitionDefaultMinimumObjectSize != "varies_by_storage_class" {
		t.Fatalf("%+v %v", out, err)
	}
	if _, err := e.s.DeleteBucketLifecycle(e.ctx, &gen.DeleteBucketLifecycleRequest{Bucket: "bkt"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetBucketLifecycleConfiguration(e.ctx, &gen.GetBucketLifecycleConfigurationRequest{Bucket: "bkt"})
	wantCode(t, err, "NoSuchLifecycleConfiguration", 404)
}

func TestBucketLifecycleErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	_, err := e.s.PutBucketLifecycleConfiguration(e.ctx, &gen.PutBucketLifecycleConfigurationRequest{Bucket: "bkt"})
	wantCode(t, err, "InvalidRequest", 400)
	ctx := withHeaders(e.ctx, "Content-MD5", "x")
	expire := &gen.LifecycleExpiration{Days: days(1)}
	noon := start.Add(12 * time.Hour)
	tag := &gen.Tag{Key: "k", Value: "v"}
	tooMany := make([]gen.LifecycleRule, 1001)
	for i := range tooMany {
		tooMany[i] = gen.LifecycleRule{Status: "Enabled", Expiration: expire}
	}
	for _, tc := range []struct {
		name  string
		rules []gen.LifecycleRule
		code  string
	}{
		{"no rules", nil, "MalformedXML"},
		{"too many rules", tooMany, "MalformedXML"},
		{"status", []gen.LifecycleRule{{Status: "On", Expiration: expire}}, "MalformedXML"},
		{"prefix and filter", []gen.LifecycleRule{{Status: "Enabled", Prefix: "a", Filter: &gen.LifecycleRuleFilter{}, Expiration: expire}}, "MalformedXML"},
		{"two conditions without And", []gen.LifecycleRule{{Status: "Enabled", Filter: &gen.LifecycleRuleFilter{Prefix: "a", Tag: tag}, Expiration: expire}}, "MalformedXML"},
		{"long ID", []gen.LifecycleRule{{ID: strings.Repeat("i", 256), Status: "Enabled", Expiration: expire}}, "InvalidArgument"},
		{"same ID", []gen.LifecycleRule{{ID: "a", Status: "Enabled", Expiration: expire}, {ID: "a", Status: "Enabled", Expiration: expire}}, "InvalidArgument"},
		{"no action", []gen.LifecycleRule{{Status: "Enabled"}}, "InvalidRequest"},
		{"days and marker", []gen.LifecycleRule{{Status: "Enabled", Expiration: &gen.LifecycleExpiration{Days: days(1), ExpiredObjectDeleteMarker: ptr(true)}}}, "InvalidArgument"},
		{"days and date", []gen.LifecycleRule{{Status: "Enabled", Expiration: &gen.LifecycleExpiration{Days: days(1), Date: &start}}}, "MalformedXML"},
		{"empty expiration", []gen.LifecycleRule{{Status: "Enabled", Expiration: &gen.LifecycleExpiration{}}}, "MalformedXML"},
		{"zero days", []gen.LifecycleRule{{Status: "Enabled", Expiration: &gen.LifecycleExpiration{Days: days(0)}}}, "InvalidArgument"},
		{"date not at midnight", []gen.LifecycleRule{{Status: "Enabled", Expiration: &gen.LifecycleExpiration{Date: &noon}}}, "InvalidArgument"},
		{"marker with tags", []gen.LifecycleRule{{Status: "Enabled", Filter: &gen.LifecycleRuleFilter{Tag: tag}, Expiration: &gen.LifecycleExpiration{ExpiredObjectDeleteMarker: ptr(true)}}}, "InvalidRequest"},
		{"transition days and date", []gen.LifecycleRule{{Status: "Enabled", Transitions: []gen.Transition{{Days: days(1), Date: &start, StorageClass: "GLACIER"}}}}, "MalformedXML"},
		{"transition class", []gen.LifecycleRule{{Status: "Enabled", Transitions: []gen.Transition{{Days: days(1), StorageClass: "STANDARD"}}}}, "MalformedXML"},
		{"negative transition", []gen.LifecycleRule{{Status: "Enabled", Transitions: []gen.Transition{{Days: days(-1), StorageClass: "GLACIER"}}}}, "InvalidArgument"},
		{"early infrequent access", []gen.LifecycleRule{{Status: "Enabled", Transitions: []gen.Transition{{Days: days(29), StorageClass: "STANDARD_IA"}}}}, "InvalidArgument"},
		{"transition date", []gen.LifecycleRule{{Status: "Enabled", Transitions: []gen.Transition{{Date: &noon, StorageClass: "GLACIER"}}}}, "InvalidArgument"},
		{"noncurrent days", []gen.LifecycleRule{{Status: "Enabled", NoncurrentVersionExpiration: &gen.NoncurrentVersionExpiration{}}}, "InvalidArgument"},
		{"newer versions", []gen.LifecycleRule{{Status: "Enabled", NoncurrentVersionExpiration: &gen.NoncurrentVersionExpiration{NoncurrentDays: days(1), NewerNoncurrentVersions: days(101)}}}, "InvalidArgument"},
		{"noncurrent class", []gen.LifecycleRule{{Status: "Enabled", NoncurrentVersionTransitions: []gen.NoncurrentVersionTransition{{NoncurrentDays: days(1), StorageClass: "X"}}}}, "MalformedXML"},
		{"noncurrent transition days", []gen.LifecycleRule{{Status: "Enabled", NoncurrentVersionTransitions: []gen.NoncurrentVersionTransition{{StorageClass: "GLACIER"}}}}, "InvalidArgument"},
		{"early noncurrent infrequent access", []gen.LifecycleRule{{Status: "Enabled", NoncurrentVersionTransitions: []gen.NoncurrentVersionTransition{{NoncurrentDays: days(1), StorageClass: "ONEZONE_IA"}}}}, "InvalidArgument"},
		{"abort days", []gen.LifecycleRule{{Status: "Enabled", AbortIncompleteMultipartUpload: &gen.AbortIncompleteMultipartUpload{}}}, "InvalidArgument"},
		{"abort with tags", []gen.LifecycleRule{{Status: "Enabled", Filter: &gen.LifecycleRuleFilter{Tag: tag}, AbortIncompleteMultipartUpload: &gen.AbortIncompleteMultipartUpload{DaysAfterInitiation: days(1)}}}, "InvalidRequest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.s.PutBucketLifecycleConfiguration(ctx, &gen.PutBucketLifecycleConfigurationRequest{Bucket: "bkt",
				LifecycleConfiguration: &gen.BucketLifecycleConfiguration{Rules: tc.rules}})
			wantCode(t, err, tc.code, 400)
		})
	}
	_, err = e.s.PutBucketLifecycleConfiguration(ctx, &gen.PutBucketLifecycleConfigurationRequest{Bucket: "bkt"})
	wantCode(t, err, "MalformedXML", 400)
	_, err = e.s.PutBucketLifecycleConfiguration(ctx, &gen.PutBucketLifecycleConfigurationRequest{Bucket: "bkt", TransitionDefaultMinimumObjectSize: "tiny"})
	wantCode(t, err, "InvalidRequest", 400)
	_, err = e.s.PutBucketLifecycleConfiguration(ctx, &gen.PutBucketLifecycleConfigurationRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.GetBucketLifecycleConfiguration(e.ctx, &gen.GetBucketLifecycleConfigurationRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeleteBucketLifecycle(e.ctx, &gen.DeleteBucketLifecycleRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestLifecycleExpiration(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setClock(at(0, 10))
	for _, k := range []string{"logs/a", "logs/big", "logs/tagged", "keep/b", "dated"} {
		e.put(t, e.ctx, "bkt", k, k, func(in *gen.PutObjectRequest) {
			if k == "logs/tagged" {
				in.Tagging = "temp=yes&x=1"
			}
		})
	}
	newYear := start.AddDate(0, 0, 5)
	e.putLifecycle(t,
		gen.LifecycleRule{Status: "Enabled", Filter: &gen.LifecycleRuleFilter{And: &gen.LifecycleRuleAndOperator{Prefix: "logs/", ObjectSizeLessThan: ptr(int64(7))}},
			Expiration: &gen.LifecycleExpiration{Days: days(1)}},
		gen.LifecycleRule{Status: "Enabled", Filter: &gen.LifecycleRuleFilter{Tag: &gen.Tag{Key: "temp", Value: "yes"}}, Expiration: &gen.LifecycleExpiration{Days: days(2)}},
		gen.LifecycleRule{Status: "Enabled", Filter: &gen.LifecycleRuleFilter{Prefix: "dated"}, Expiration: &gen.LifecycleExpiration{Date: &newYear}},
		gen.LifecycleRule{Status: "Disabled", Prefix: "keep/", Expiration: &gen.LifecycleExpiration{Days: days(1)}},
	)
	// Written at 10:00 on day 0, an object with one day to live goes at the first midnight
	// after 10:00 on day 1: midnight starting day 2.
	e.runAt(t, at(1, 23))
	if got := e.keys(t); got != "dated@null* keep/b@null* logs/a@null* logs/big@null* logs/tagged@null*" {
		t.Fatal(got)
	}
	e.runAt(t, at(2, 0))
	if got := e.keys(t); got != "dated@null* keep/b@null* logs/big@null* logs/tagged@null*" {
		t.Fatal(got)
	}
	// "logs/tagged" is too large for the first rule, and its tag gives it a day longer.
	e.runAt(t, at(3, 0))
	if got := e.keys(t); got != "dated@null* keep/b@null* logs/big@null*" {
		t.Fatal(got)
	}
	e.runAt(t, newYear)
	if got := e.keys(t); got != "keep/b@null* logs/big@null*" {
		t.Fatal(got)
	}
}

func TestLifecycleVersions(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	e.setClock(at(0, 1))
	v1 := e.put(t, e.ctx, "bkt", "k", "1").VersionId
	e.setClock(at(1, 1))
	v2 := e.put(t, e.ctx, "bkt", "k", "2").VersionId
	e.setClock(at(2, 1))
	v3 := e.put(t, e.ctx, "bkt", "k", "3").VersionId
	e.putLifecycle(t,
		gen.LifecycleRule{Status: "Enabled", Expiration: &gen.LifecycleExpiration{Days: days(10)},
			NoncurrentVersionExpiration: &gen.NoncurrentVersionExpiration{NoncurrentDays: days(1), NewerNoncurrentVersions: days(1)}},
		gen.LifecycleRule{Status: "Enabled", Expiration: &gen.LifecycleExpiration{ExpiredObjectDeleteMarker: ptr(true)}},
	)
	// v1 became noncurrent on day 1 and v2 on day 2. One noncurrent version is kept, so only
	// v1, which has a newer noncurrent version, goes, once its day is up.
	e.runAt(t, at(3, 0))
	if got := e.keys(t); got != "k@"+v3+"* k@"+v2 {
		t.Fatal(got)
	}
	// The current version expires into a delete marker. Each run is one pass, so the
	// versions that made noncurrent are looked at in the next run.
	e.runAt(t, at(13, 0))
	if got := e.keys(t); got != "k@"+v3+" k@"+v2+" k@marker*" {
		t.Fatal(got, v1)
	}
	// v2 now has a newer noncurrent version, v3, which is the one kept.
	e.runAt(t, at(14, 0))
	if got := e.keys(t); got != "k@"+v3+" k@marker*" {
		t.Fatal(got)
	}
	// Once the marker is all that's left of the key, it goes too.
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k", VersionId: v3}); err != nil {
		t.Fatal(err)
	}
	e.runAt(t, at(15, 0))
	if got := e.keys(t); got != "" {
		t.Fatal(got)
	}
}

func TestLifecycleTransitions(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	old := e.put(t, e.ctx, "bkt", "k", "1").VersionId
	e.put(t, e.ctx, "bkt", "k", "2")
	glacierDay := start.AddDate(0, 0, 90)
	e.putLifecycle(t, gen.LifecycleRule{Status: "Enabled",
		Transitions: []gen.Transition{{Days: days(30), StorageClass: "STANDARD_IA"}, {Date: &glacierDay, StorageClass: "GLACIER"}},
		NoncurrentVersionTransitions: []gen.NoncurrentVersionTransition{{NoncurrentDays: days(0), StorageClass: "GLACIER_IR"},
			{NoncurrentDays: days(40), StorageClass: "DEEP_ARCHIVE"}}},
		// A rule whose filter matches nothing changes nothing.
		gen.LifecycleRule{Status: "Enabled", Prefix: "other/", NoncurrentVersionExpiration: &gen.NoncurrentVersionExpiration{NoncurrentDays: days(1)}})
	e.runAt(t, at(0, 0))
	if e.classOf(t, "k", "") != "STANDARD" || e.classOf(t, "k", old) != "GLACIER_IR" {
		t.Fatal(e.classOf(t, "k", ""), e.classOf(t, "k", old))
	}
	e.runAt(t, at(30, 0))
	if e.classOf(t, "k", "") != "STANDARD_IA" {
		t.Fatal(e.classOf(t, "k", ""))
	}
	e.runAt(t, at(40, 0))
	if e.classOf(t, "k", old) != "DEEP_ARCHIVE" {
		t.Fatal(e.classOf(t, "k", old))
	}
	// An archived object can't be read until it's restored.
	e.runAt(t, glacierDay)
	_, err := e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "k"})
	wantCode(t, err, "InvalidObjectState", 403)
	// A delete marker has no storage class to change.
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	e.put(t, e.ctx, "bkt", "k", "3")
	e.runAt(t, at(100, 0))
}

func TestLifecycleAbortsUploads(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setClock(at(0, 12))
	stale := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "uploads/a"})
	other := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "keep/a"})
	e.putLifecycle(t, gen.LifecycleRule{Status: "Enabled", Filter: &gen.LifecycleRuleFilter{Prefix: "uploads/"},
		AbortIncompleteMultipartUpload: &gen.AbortIncompleteMultipartUpload{DaysAfterInitiation: days(7)}})
	e.runAt(t, at(7, 23))
	e.runAt(t, at(8, 0))
	out, err := e.s.ListMultipartUploads(e.ctx, &gen.ListMultipartUploadsRequest{Bucket: "bkt"})
	if err != nil || len(out.Uploads) != 1 || out.Uploads[0].UploadId != other {
		t.Fatalf("%+v %v (aborted %s)", out, err, stale)
	}
}

func TestLifecycleTimer(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	e.putLifecycle(t, gen.LifecycleRule{Status: "Enabled", Expiration: &gen.LifecycleExpiration{Days: days(1)}})
	// The timer fires at midnight, each day.
	for _, n := range []int{1, 2} {
		e.setClock(at(n, 0))
		if _, err := e.sched.Tick(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.keys(t); got != "" {
		t.Fatal(got)
	}
	if nextMidnight(at(1, 0)) != at(1, 0) || nextMidnight(at(1, 1)) != at(2, 0) {
		t.Fatal("midnight rounding")
	}
}

func TestLifecycleDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.setVersioning(t, "bkt", "Enabled")
	e.put(t, e.ctx, "bkt", "k", "1")
	e.put(t, e.ctx, "bkt", "k", "2")
	e.put(t, e.ctx, "bkt", "gone", "x")
	e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "u"})
	run := func() error { e.setClock(at(200, 0)); return e.s.runLifecycle(e.ctx, scheduler.Timer{}) }
	ctx := withHeaders(e.ctx, "Content-MD5", "x")

	e.sabotage(t, `CREATE TRIGGER no_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.s.PutBucketLifecycleConfiguration(ctx, &gen.PutBucketLifecycleConfigurationRequest{Bucket: "bkt",
		LifecycleConfiguration: &gen.BucketLifecycleConfiguration{Rules: []gen.LifecycleRule{{Status: "Enabled", Expiration: &gen.LifecycleExpiration{Days: days(1)}}}}})
	wantInternal(t, err)
	_, err = e.s.DeleteBucketLifecycle(e.ctx, &gen.DeleteBucketLifecycleRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER no_update`)

	// Each step of a run reports its failure.
	for _, tc := range []struct {
		name, rules, sabotage string
	}{
		{"uploads", `[{"Status":"Enabled","AbortIncompleteMultipartUpload":{"DaysAfterInitiation":1}}]`,
			`CREATE TRIGGER t BEFORE DELETE ON uploads BEGIN SELECT RAISE(ABORT, 'broken'); END`},
		{"noncurrent expiration", `[{"Status":"Enabled","NoncurrentVersionExpiration":{"NoncurrentDays":1}}]`,
			`CREATE TRIGGER t BEFORE DELETE ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END`},
		{"noncurrent transition", `[{"Status":"Enabled","NoncurrentVersionTransitions":[{"NoncurrentDays":1,"StorageClass":"GLACIER"}]}]`,
			`CREATE TRIGGER t BEFORE UPDATE ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END`},
		{"expiration", `[{"Status":"Enabled","Expiration":{"Days":1}}]`,
			`CREATE TRIGGER t BEFORE INSERT ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END`},
		{"marker", `[{"Status":"Enabled","Expiration":{"ExpiredObjectDeleteMarker":true}}]`,
			`CREATE TRIGGER t BEFORE DELETE ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END`},
		{"rules", `not json`, `CREATE TRIGGER t BEFORE DELETE ON objects BEGIN SELECT 1; END`},
	} {
		if tc.name == "marker" {
			if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "gone"}); err != nil {
				t.Fatal(err)
			}
			e.sabotage(t, `DELETE FROM objects WHERE key = 'gone' AND delete_marker = 0`)
		}
		e.sabotage(t, `UPDATE buckets SET lifecycle = '`+tc.rules+`'; `+tc.sabotage)
		if err := run(); err == nil {
			t.Errorf("%s: no error", tc.name)
		}
		e.sabotage(t, `DROP TRIGGER t`)
	}
	e.sabotage(t, `UPDATE buckets SET lifecycle = '[{"Status":"Enabled","Expiration":{"Days":1}}]'; UPDATE objects SET metadata = 'not json'`)
	if run() == nil {
		t.Fatal("a version that can't be read didn't fail the run")
	}
	e.sabotage(t, `ALTER TABLE buckets DROP COLUMN lifecycle_min_size`)
	_, err = e.s.GetBucketLifecycleConfiguration(e.ctx, &gen.GetBucketLifecycleConfigurationRequest{Bucket: "bkt"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE objects`)
	if run() == nil {
		t.Fatal("a missing table didn't fail the run")
	}
	e.sabotage(t, `UPDATE uploads SET initiated = 'x'`)
	if run() == nil {
		t.Fatal("an upload that can't be read didn't fail the run")
	}
	e.sabotage(t, `DROP TABLE uploads`)
	if run() == nil {
		t.Fatal("a missing table didn't fail the run")
	}
	e.sabotage(t, `UPDATE buckets SET name = NULL`)
	if run() == nil {
		t.Fatal("a bucket that can't be read didn't fail the run")
	}
	e.sabotage(t, `DROP TABLE buckets`)
	if run() == nil {
		t.Fatal("a missing table didn't fail the run")
	}
}
