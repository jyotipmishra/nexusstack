package s3

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func restoreRequest(days int32, tier string) *gen.RestoreRequest {
	return &gen.RestoreRequest{Days: &days, GlacierJobParameters: &gen.GlacierJobParameters{Tier: tier}}
}

func (e *env) tick(t *testing.T) {
	t.Helper()
	if _, err := e.sched.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
}

func (e *env) restoreHeader(t *testing.T, key string) string {
	t.Helper()
	out, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: key})
	if err != nil {
		t.Fatal(err)
	}
	return out.Restore
}

func TestRestoreObject(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "cold", "frozen", func(in *gen.PutObjectRequest) { in.StorageClass = "GLACIER" })
	_, err := e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "cold"})
	wantCode(t, err, "InvalidObjectState", 403)

	// A new restore is accepted, and is under way until its tier's time has passed.
	body := `<RestoreRequest xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Days>2</Days><GlacierJobParameters><Tier>Expedited</Tier></GlacierJobParameters></RestoreRequest>`
	if w := serve(e, httptest.NewRequest("POST", "/bkt/cold?restore", strings.NewReader(body))); w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := e.restoreHeader(t, "cold"); got != `ongoing-request="true"` {
		t.Fatal(got)
	}
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "cold"})
	wantCode(t, err, "InvalidObjectState", 403)
	_, err = e.s.RestoreObject(e.ctx, &gen.RestoreObjectRequest{Bucket: "bkt", Key: "cold", RestoreRequest: restoreRequest(2, "Expedited")})
	wantCode(t, err, "RestoreAlreadyInProgress", 409)

	// Once done, the copy can be read and copied until the midnight UTC after its days,
	// counted from when it finished.
	e.setClock(start.Add(time.Minute))
	e.tick(t)
	if got := e.restoreHeader(t, "cold"); got != `ongoing-request="false", expiry-date="Sun, 04 Jan 2026 00:00:00 GMT"` {
		t.Fatal(got)
	}
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "bkt", Key: "cold"}); data != "frozen" {
		t.Fatal(data)
	}
	if _, err := e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "warm", CopySource: "bkt/cold"}); err != nil {
		t.Fatal(err)
	}
	// Asking again extends it, and isn't a new restore.
	if w := serve(e, httptest.NewRequest("POST", "/bkt/cold?restore", strings.NewReader(strings.Replace(body, "<Days>2", "<Days>5", 1)))); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := e.restoreHeader(t, "cold"); !strings.Contains(got, "Wed, 07 Jan 2026") {
		t.Fatal(got)
	}
	e.setClock(time.Date(2026, 1, 7, 0, 0, 0, 0, time.UTC))
	e.tick(t)
	if got := e.restoreHeader(t, "cold"); got != "" {
		t.Fatal(got)
	}
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "bkt", Key: "cold"})
	wantCode(t, err, "InvalidObjectState", 403)
}

func TestRestoreTimes(t *testing.T) {
	for _, tc := range []struct {
		class, tier string
		want        time.Duration
	}{
		{"GLACIER", "Expedited", time.Minute}, {"GLACIER", "Standard", 3 * time.Hour}, {"GLACIER", "Bulk", 5 * time.Hour},
		{"DEEP_ARCHIVE", "Standard", 12 * time.Hour}, {"DEEP_ARCHIVE", "Bulk", 48 * time.Hour},
	} {
		if got := restoreTime(tc.class, tc.tier); got != tc.want {
			t.Errorf("%s %s: %v, want %v", tc.class, tc.tier, got, tc.want)
		}
	}
	// A restore without a tier is Standard.
	if tier, err := checkRestoreRequest(&gen.RestoreRequest{Days: ptr(int32(1))}); err != nil || tier != "Standard" {
		t.Fatal(tier, err)
	}
	if tier, err := checkRestoreRequest(&gen.RestoreRequest{Days: ptr(int32(1)), Tier: "Bulk"}); err != nil || tier != "Bulk" {
		t.Fatal(tier, err)
	}
}

func TestRestoreObjectErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "cold", "x", func(in *gen.PutObjectRequest) { in.StorageClass = "DEEP_ARCHIVE" })
	e.put(t, e.ctx, "bkt", "warm", "x")
	for _, tc := range []struct {
		name   string
		in     gen.RestoreObjectRequest
		code   string
		status int
	}{
		{"no request", gen.RestoreObjectRequest{}, "MalformedXML", 400},
		{"no days", gen.RestoreObjectRequest{RestoreRequest: &gen.RestoreRequest{Tier: "Bulk"}}, "MalformedXML", 400},
		{"tier", gen.RestoreObjectRequest{RestoreRequest: restoreRequest(1, "Instant")}, "MalformedXML", 400},
		{"days", gen.RestoreObjectRequest{RestoreRequest: restoreRequest(0, "Bulk")}, "InvalidArgument", 400},
		{"select", gen.RestoreObjectRequest{RestoreRequest: &gen.RestoreRequest{Days: ptr(int32(1)), Type: "SELECT"}}, "NotImplemented", 501},
		{"expedited deep archive", gen.RestoreObjectRequest{RestoreRequest: restoreRequest(1, "Expedited")}, "InvalidArgument", 400},
		{"not archived", gen.RestoreObjectRequest{Key: "warm", RestoreRequest: restoreRequest(1, "Bulk")}, "InvalidObjectState", 403},
		{"missing key", gen.RestoreObjectRequest{Key: "missing", RestoreRequest: restoreRequest(1, "Bulk")}, "NoSuchKey", 404},
		{"missing bucket", gen.RestoreObjectRequest{Bucket: "missing", RestoreRequest: restoreRequest(1, "Bulk")}, "NoSuchBucket", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.in.Bucket == "" {
				tc.in.Bucket = "bkt"
			}
			if tc.in.Key == "" {
				tc.in.Key = "cold"
			}
			_, err := e.s.RestoreObject(e.ctx, &tc.in)
			wantCode(t, err, tc.code, tc.status)
		})
	}
}

func TestRestoreLifecycle(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.allowPublic(t, "bkt")
	e.putPolicy(t, statement(`"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::bkt/*"`))
	e.putWebsite(t, "bkt", site("index.html", ""))
	e.put(t, e.ctx, "bkt", "index.html", "home", func(in *gen.PutObjectRequest) { in.StorageClass = "GLACIER" })
	if w := e.visit("bkt", "GET", "/"); w.Code != 403 {
		t.Fatalf("%d", w.Code)
	}
	if _, err := e.s.RestoreObject(e.ctx, &gen.RestoreObjectRequest{Bucket: "bkt", Key: "index.html", RestoreRequest: restoreRequest(1, "Standard")}); err != nil {
		t.Fatal(err)
	}
	e.setClock(start.Add(3 * time.Hour))
	e.tick(t)
	// A restored page is served.
	if w := e.visit("bkt", "GET", "/"); w.Code != 200 || w.Body.String() != "home" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// A version deleted while being restored leaves nothing to finish or expire.
	e.put(t, e.ctx, "bkt", "gone", "x", func(in *gen.PutObjectRequest) { in.StorageClass = "GLACIER" })
	if _, err := e.s.RestoreObject(e.ctx, &gen.RestoreObjectRequest{Bucket: "bkt", Key: "gone", RestoreRequest: restoreRequest(1, "Expedited")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "gone"}); err != nil {
		t.Fatal(err)
	}
	e.setClock(start.Add(4 * time.Hour))
	e.tick(t)
	for _, run := range []func() error{
		func() error { return e.s.finishRestore(e.ctx, scheduler.Timer{Payload: []byte("not json")}) },
		func() error { return e.s.expireRestore(e.ctx, scheduler.Timer{Payload: []byte("not json")}) },
	} {
		if err := run(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRestoreDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	for _, key := range []string{"a", "b", "c"} {
		e.put(t, e.ctx, "bkt", key, "x", func(in *gen.PutObjectRequest) { in.StorageClass = "GLACIER" })
	}
	restore := func(key string) error {
		_, err := e.s.RestoreObject(e.ctx, &gen.RestoreObjectRequest{Bucket: "bkt", Key: key, RestoreRequest: restoreRequest(1, "Expedited")})
		return err
	}
	if err := restore("b"); err != nil {
		t.Fatal(err)
	}
	job := scheduler.Timer{Payload: []byte(`{"Bucket":"bkt","Key":"b","Version":"null"}`)}
	// Removing a version removes its restore, or fails.
	e.sabotage(t, `CREATE TRIGGER t BEFORE DELETE ON object_restores BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "bkt", Key: "b"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER t; CREATE TRIGGER t BEFORE INSERT ON object_restores BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	wantInternal(t, restore("a"))
	e.sabotage(t, `DROP TRIGGER t; CREATE TRIGGER t BEFORE UPDATE ON object_restores BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	if err := e.s.finishRestore(e.ctx, job); err == nil {
		t.Fatal("no error")
	}
	e.sabotage(t, `DROP TRIGGER t`)
	if err := e.s.finishRestore(e.ctx, job); err != nil {
		t.Fatal(err)
	}
	e.sabotage(t, `CREATE TRIGGER t BEFORE UPDATE ON object_restores BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	wantInternal(t, restore("b"))
	e.sabotage(t, `DROP TRIGGER t; CREATE TABLE saved AS SELECT * FROM timers; DROP TABLE timers`)
	wantInternal(t, restore("c"))
	if err := e.s.finishRestore(e.ctx, job); err == nil {
		t.Fatal("no error")
	}
	e.sabotage(t, `CREATE TABLE timers AS SELECT * FROM saved; UPDATE object_restores SET days = 'x'`)
	if err := e.s.finishRestore(e.ctx, job); err == nil {
		t.Fatal("no error")
	}
	_, err = e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "bkt", Key: "b"})
	wantInternal(t, err)
	wantInternal(t, restore("b"))
	_, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "bkt", Key: "copy", CopySource: "bkt/b"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TABLE object_restores`)
	if err := e.s.expireRestore(e.ctx, job); err == nil {
		t.Fatal("no error")
	}
}
