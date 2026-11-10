package s3

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/blob"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const (
	account = "111111111111"
	other   = "222222222222"
)

var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

type env struct {
	s     *Service
	clock *clock.Fake
	sched *scheduler.Scheduler
	bus   *events.Bus
	ctx   context.Context // The default caller, in us-east-1.
	dir   string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return startIn(t, t.TempDir())
}

func startIn(t *testing.T, dir string) *env {
	t.Helper()
	m := store.New(dir, store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	fake := clock.NewFake(start)
	blobs := blob.New(filepath.Join(dir, "blobs"), fake)
	if err := blobs.Init(); err != nil {
		t.Fatal(err)
	}
	sched := scheduler.New(scheduler.DefaultOptions(fake))
	bus := events.NewBus(events.DefaultOptions(fake))
	s := New()
	if err := s.Start(context.Background(), kernel.Kernel{Store: m, Clock: fake, Blobs: blobs, Scheduler: sched, Events: bus}); err != nil {
		t.Fatal(err)
	}
	return &env{s: s, clock: fake, sched: sched, bus: bus, ctx: as(account, "us-east-1"), dir: dir}
}

// as returns a context for a caller in an account and region.
func as(account, region string) context.Context {
	return kernel.WithPrincipal(context.Background(), kernel.Principal{ID: "AKID", Scope: kernel.Scope{Provider: "aws", Path: []kernel.ScopeSegment{
		{Key: "account", Value: account}, {Key: "region", Value: region},
	}}})
}

func ptr[T any](v T) *T { return &v }

func wantCode(t *testing.T, err error, code string, status int) *awserr.Error {
	t.Helper()
	var e *awserr.Error
	if !errors.As(err, &e) || e.Code() != code || e.Status != status {
		t.Fatalf("err = %v, want %s (%d)", err, code, status)
	}
	return e
}

func wantInternal(t *testing.T, err error) {
	t.Helper()
	var e *awserr.Error
	if err == nil || errors.As(err, &e) {
		t.Fatalf("err = %v, want an internal error", err)
	}
}

func (e *env) sabotage(t *testing.T, sql string) {
	t.Helper()
	if _, err := e.s.db.Exec(sql); err != nil {
		t.Fatal(err)
	}
}

func (e *env) create(t *testing.T, ctx context.Context, name string, cfg *gen.CreateBucketConfiguration) {
	t.Helper()
	if _, err := e.s.CreateBucket(ctx, &gen.CreateBucketRequest{Bucket: name, CreateBucketConfiguration: cfg}); err != nil {
		t.Fatal(err)
	}
}

func TestDescriptor(t *testing.T) {
	d := New().Descriptor()
	if d.Name != "s3" || d.Operations["CreateBucket"] != kernel.LevelPartial || d.Operations["WriteGetObjectResponse"] != kernel.LevelNone {
		t.Fatalf("%+v", d)
	}
}

func TestMigrationsAreAppendOnly(t *testing.T) {
	lock, err := os.ReadFile("testdata/migrations.sum")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CheckMigrationLock(string(lock), migrations); err != nil {
		t.Fatal(err)
	}
}

func TestHealthAndStop(t *testing.T) {
	e := newEnv(t)
	if err := e.s.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestStartFailures(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New().Start(context.Background(), kernel.Kernel{Store: store.New(filepath.Join(file, "x"), store.Normal)}); err == nil {
		t.Fatal("expected an error for an unusable data directory")
	}
	// Data from a newer version must be refused, not overwritten.
	m := store.New(t.TempDir(), store.Normal)
	defer m.Close()
	db, err := m.Open("s3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if err := New().Start(context.Background(), kernel.Kernel{Store: m}); err == nil {
		t.Fatal("expected an error for newer data")
	}
}

func TestCreateBucket(t *testing.T) {
	e := newEnv(t)
	out, err := e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "photos", ACL: "private", ObjectOwnership: "BucketOwnerEnforced", BucketNamespace: "global"})
	if err != nil || out.Location != "/photos" {
		t.Fatalf("%+v %v", out, err)
	}
	// Through us-east-1, a bucket can go in any region.
	e.create(t, e.ctx, "eu-photos", &gen.CreateBucketConfiguration{LocationConstraint: "EU"})
	e.create(t, e.ctx, "tokyo-photos", &gen.CreateBucketConfiguration{LocationConstraint: "ap-northeast-1"})
	// Other regions accept their own.
	e.create(t, as(account, "eu-central-1"), "frankfurt", &gen.CreateBucketConfiguration{LocationConstraint: "eu-central-1"})
	e.create(t, as(account, "eu-west-1"), "ireland", &gen.CreateBucketConfiguration{LocationConstraint: "EU"})

	for name, want := range map[string]string{"photos": "", "eu-photos": "EU", "tokyo-photos": "ap-northeast-1", "frankfurt": "eu-central-1", "ireland": "EU"} {
		got, err := e.s.GetBucketLocation(e.ctx, &gen.GetBucketLocationRequest{Bucket: name})
		if err != nil || got.LocationConstraint != want {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	for name, want := range map[string]string{"photos": "us-east-1", "eu-photos": "eu-west-1", "ireland": "eu-west-1", "frankfurt": "eu-central-1"} {
		got, err := e.s.HeadBucket(as(account, want), &gen.HeadBucketRequest{Bucket: name})
		if err != nil || got.BucketRegion != want || got.AccessPointAlias == nil || *got.AccessPointAlias {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}

	// Owning the bucket already succeeds in us-east-1, and resets its ACL.
	if _, err := e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "photos"}); err != nil {
		t.Fatal(err)
	}
	// A new bucket blocks public ACLs, so one can only be set again once that's turned off.
	publicACL := &gen.CreateBucketRequest{Bucket: "acl", ObjectOwnership: "ObjectWriter", ACL: "public-read"}
	_, err = e.s.CreateBucket(e.ctx, publicACL)
	wantCode(t, err, "InvalidBucketAclWithBlockPublicAccessError", 400)
	if _, err := e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "acl", ObjectOwnership: "ObjectWriter"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.CreateBucket(e.ctx, publicACL)
	wantCode(t, err, "InvalidBucketAclWithBlockPublicAccessError", 400)
	if _, err := e.s.DeletePublicAccessBlock(e.ctx, &gen.DeletePublicAccessBlockRequest{Bucket: "acl"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateBucket(e.ctx, publicACL); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "acl", ObjectOwnership: "ObjectWriter"}); err != nil {
		t.Fatal(err)
	}
	var acl string
	if err := e.s.db.QueryRow(`SELECT acl FROM buckets WHERE name = 'acl'`).Scan(&acl); err != nil || acl != "private" {
		t.Errorf("acl = %q, %v", acl, err)
	}
	// Elsewhere it's an error, whichever region the request goes through.
	_, err = e.s.CreateBucket(as(account, "eu-central-1"), &gen.CreateBucketRequest{Bucket: "frankfurt", CreateBucketConfiguration: &gen.CreateBucketConfiguration{LocationConstraint: "eu-central-1"}})
	wantCode(t, err, "BucketAlreadyOwnedByYou", 409)
	_, err = e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "frankfurt", CreateBucketConfiguration: &gen.CreateBucketConfiguration{LocationConstraint: "eu-central-1"}})
	wantCode(t, err, "BucketAlreadyOwnedByYou", 409)
	_, err = e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "photos", CreateBucketConfiguration: &gen.CreateBucketConfiguration{LocationConstraint: "eu-central-1"}})
	wantCode(t, err, "BucketAlreadyOwnedByYou", 409)
	// Names are global, so another account can't take one.
	_, err = e.s.CreateBucket(as(other, "us-east-1"), &gen.CreateBucketRequest{Bucket: "photos"})
	wantCode(t, err, "BucketAlreadyExists", 409)
}

func TestCreateBucketValidation(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"ab", strings.Repeat("a", 64), "Photos", "-photos", "photos-", "pho..tos", "192.168.1.1", "pho_tos",
		"xn--photos", "sthree-photos", "amzn-s3-demo-photos", "photos-s3alias", "photos--ol-s3", "photos.mrap", "photos--x-s3", "photos--table-s3"} {
		_, err := e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: name})
		if got := wantCode(t, err, "InvalidBucketName", 400); got.Fields["BucketName"] != name {
			t.Errorf("%s: fields %v", name, got.Fields)
		}
	}
	for _, name := range []string{"abc", strings.Repeat("a", 63), "my.photos-2", "1photos", "192.168.1"} {
		e.create(t, e.ctx, name, nil)
	}

	for _, tc := range []struct {
		region, location, code string
	}{
		{"eu-west-1", "", "IllegalLocationConstraintException"},
		{"eu-west-1", "eu-central-1", "IllegalLocationConstraintException"},
		{"eu-central-1", "EU", "IllegalLocationConstraintException"},
		{"us-east-1", "us-east-1", "InvalidLocationConstraint"},
		{"us-east-1", "mars-1", "InvalidLocationConstraint"},
		{"us-east-1", "EU-WEST-1", "InvalidLocationConstraint"},
	} {
		_, err := e.s.CreateBucket(as(account, tc.region), &gen.CreateBucketRequest{Bucket: "new-bucket", CreateBucketConfiguration: &gen.CreateBucketConfiguration{LocationConstraint: tc.location}})
		e := wantCode(t, err, tc.code, 400)
		if tc.location != "" && tc.code == "IllegalLocationConstraintException" && !strings.Contains(e.Message, "The "+tc.location+" location") {
			t.Errorf("%+v: %s", tc, e.Message)
		}
	}
	_, err := e.s.CreateBucket(as(account, "eu-west-1"), &gen.CreateBucketRequest{Bucket: "new-bucket"})
	if e := wantCode(t, err, "IllegalLocationConstraintException", 400); !strings.Contains(e.Message, "unspecified") {
		t.Error(e.Message)
	}

	tags := func(n int) []gen.Tag {
		var out []gen.Tag
		for i := range n {
			out = append(out, gen.Tag{Key: strings.Repeat("k", i+1), Value: "v"})
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		in     gen.CreateBucketRequest
		code   string
		status int
	}{
		{"ownership", gen.CreateBucketRequest{ObjectOwnership: "Mine"}, "InvalidArgument", 400},
		{"acl", gen.CreateBucketRequest{ObjectOwnership: "ObjectWriter", ACL: "bucket-owner-full-control"}, "InvalidArgument", 400},
		{"acl when enforced", gen.CreateBucketRequest{ACL: "public-read"}, "InvalidBucketAclWithObjectOwnership", 400},
		{"grant when enforced", gen.CreateBucketRequest{GrantRead: "id=x"}, "InvalidBucketAclWithObjectOwnership", 400},
		{"grant", gen.CreateBucketRequest{ObjectOwnership: "BucketOwnerPreferred", GrantWriteACP: "id=x"}, "NotImplemented", 501},
		{"namespace", gen.CreateBucketRequest{BucketNamespace: "account-regional"}, "NotImplemented", 501},
		{"directory bucket", gen.CreateBucketRequest{CreateBucketConfiguration: &gen.CreateBucketConfiguration{Bucket: &gen.BucketInfo{Type: "Directory"}}}, "NotImplemented", 501},
		{"zone", gen.CreateBucketRequest{CreateBucketConfiguration: &gen.CreateBucketConfiguration{Location: &gen.LocationInfo{Type: "AvailabilityZone"}}}, "NotImplemented", 501},
		{"too many tags", gen.CreateBucketRequest{CreateBucketConfiguration: &gen.CreateBucketConfiguration{Tags: tags(51)}}, "InvalidTag", 400},
		{"empty key", gen.CreateBucketRequest{CreateBucketConfiguration: &gen.CreateBucketConfiguration{Tags: []gen.Tag{{Value: "v"}}}}, "InvalidTag", 400},
		{"long key", gen.CreateBucketRequest{CreateBucketConfiguration: &gen.CreateBucketConfiguration{Tags: []gen.Tag{{Key: strings.Repeat("k", 129)}}}}, "InvalidTag", 400},
		{"long value", gen.CreateBucketRequest{CreateBucketConfiguration: &gen.CreateBucketConfiguration{Tags: []gen.Tag{{Key: "k", Value: strings.Repeat("v", 257)}}}}, "InvalidTag", 400},
		{"duplicate key", gen.CreateBucketRequest{CreateBucketConfiguration: &gen.CreateBucketConfiguration{Tags: []gen.Tag{{Key: "k"}, {Key: "k"}}}}, "InvalidTag", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.Bucket = "new-bucket"
			_, err := e.s.CreateBucket(e.ctx, &tc.in)
			wantCode(t, err, tc.code, tc.status)
		})
	}
	// The limits themselves are allowed.
	e.create(t, e.ctx, "tagged", &gen.CreateBucketConfiguration{Tags: append(tags(49), gen.Tag{Key: strings.Repeat("x", 128), Value: strings.Repeat("v", 256)})})
	if _, err := e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "writer", ObjectOwnership: "ObjectWriter", ACL: "private", ObjectLockEnabledForBucket: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := e.s.db.QueryRow(`SELECT tags FROM buckets WHERE name = 'tagged'`).Scan(&stored); err != nil || !strings.Contains(stored, `{"Key":"k","Value":"v"}`) {
		t.Errorf("tags = %s, %v", stored, err)
	}
}

func TestBucketAccess(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "photos", nil)
	e.create(t, e.ctx, "eu-photos", &gen.CreateBucketConfiguration{LocationConstraint: "eu-west-1"})
	theirs := as(other, "us-east-1")

	_, err := e.s.HeadBucket(e.ctx, &gen.HeadBucketRequest{Bucket: "missing"})
	if e := wantCode(t, err, "NoSuchBucket", 404); e.Fields["BucketName"] != "missing" {
		t.Errorf("fields %v", e.Fields)
	}
	_, err = e.s.HeadBucket(theirs, &gen.HeadBucketRequest{Bucket: "photos"})
	wantCode(t, err, "AccessDenied", 403)
	_, err = e.s.HeadBucket(e.ctx, &gen.HeadBucketRequest{Bucket: "photos", ExpectedBucketOwner: other})
	wantCode(t, err, "AccessDenied", 403)
	if _, err := e.s.HeadBucket(e.ctx, &gen.HeadBucketRequest{Bucket: "photos", ExpectedBucketOwner: account}); err != nil {
		t.Fatal(err)
	}
	// A bucket is served only from its own region, and the redirect says which that is.
	_, err = e.s.HeadBucket(e.ctx, &gen.HeadBucketRequest{Bucket: "eu-photos"})
	if e := wantCode(t, err, "PermanentRedirect", 301); e.Headers["x-amz-bucket-region"] != "eu-west-1" || e.Fields["Bucket"] != "eu-photos" {
		t.Errorf("%+v", e)
	}
	_, err = e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "eu-photos"})
	wantCode(t, err, "PermanentRedirect", 301)
	// GetBucketLocation works from anywhere, but still only for the owner.
	if got, err := e.s.GetBucketLocation(e.ctx, &gen.GetBucketLocationRequest{Bucket: "eu-photos", ExpectedBucketOwner: account}); err != nil || got.LocationConstraint != "eu-west-1" {
		t.Fatalf("%+v %v", got, err)
	}
	_, err = e.s.GetBucketLocation(theirs, &gen.GetBucketLocationRequest{Bucket: "eu-photos"})
	wantCode(t, err, "AccessDenied", 403)
	_, err = e.s.GetBucketLocation(e.ctx, &gen.GetBucketLocationRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)

	_, err = e.s.DeleteBucket(theirs, &gen.DeleteBucketRequest{Bucket: "photos"})
	wantCode(t, err, "AccessDenied", 403)
	_, err = e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "photos", ExpectedBucketOwner: other})
	wantCode(t, err, "AccessDenied", 403)
	if _, err := e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "photos"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "photos"})
	wantCode(t, err, "NoSuchBucket", 404)
	if _, err := e.s.DeleteBucket(as(account, "eu-west-1"), &gen.DeleteBucketRequest{Bucket: "eu-photos"}); err != nil {
		t.Fatal(err)
	}
	// A deleted name is free for anyone.
	e.create(t, theirs, "photos", nil)
}

func names(out *gen.ListBucketsOutput) string {
	var list []string
	for _, b := range out.Buckets {
		list = append(list, b.Name+"@"+b.BucketRegion)
	}
	return strings.Join(list, " ")
}

func TestListBuckets(t *testing.T) {
	e := newEnv(t)
	out, err := e.s.ListBuckets(e.ctx, &gen.ListBucketsRequest{})
	if err != nil || len(out.Buckets) != 0 || out.Buckets == nil || out.Owner.ID != canonicalID(account) || len(out.Owner.ID) != 64 {
		t.Fatalf("empty: %+v %v", out, err)
	}
	e.create(t, e.ctx, "b-photos", nil)
	e.clock.Advance(time.Second)
	e.create(t, e.ctx, "a-logs", &gen.CreateBucketConfiguration{LocationConstraint: "eu-west-1"})
	e.create(t, e.ctx, "b-videos", nil)
	e.create(t, e.ctx, "c-data", nil)
	e.create(t, as(other, "us-east-1"), "b-theirs", nil)

	out, err = e.s.ListBuckets(e.ctx, &gen.ListBucketsRequest{})
	if err != nil || names(out) != "a-logs@ b-photos@ b-videos@ c-data@" || out.ContinuationToken != "" || out.Prefix != "" {
		t.Fatalf("all: %s %+v %v", names(out), out, err)
	}
	if !out.Buckets[1].CreationDate.Equal(start) || !out.Buckets[0].CreationDate.Equal(start.Add(time.Second)) {
		t.Errorf("dates: %v %v", out.Buckets[1].CreationDate, out.Buckets[0].CreationDate)
	}

	out, err = e.s.ListBuckets(e.ctx, &gen.ListBucketsRequest{Prefix: "b-"})
	if err != nil || names(out) != "b-photos@us-east-1 b-videos@us-east-1" || out.Prefix != "b-" {
		t.Fatalf("prefix: %s %v", names(out), err)
	}
	out, err = e.s.ListBuckets(e.ctx, &gen.ListBucketsRequest{BucketRegion: "eu-west-1"})
	if err != nil || names(out) != "a-logs@eu-west-1" {
		t.Fatalf("region: %s %v", names(out), err)
	}

	var pages []string
	token := ""
	for {
		out, err := e.s.ListBuckets(e.ctx, &gen.ListBucketsRequest{MaxBuckets: ptr(int32(3)), ContinuationToken: token})
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, names(out))
		if token = out.ContinuationToken; token == "" {
			break
		}
	}
	if strings.Join(pages, " | ") != "a-logs@eu-west-1 b-photos@us-east-1 b-videos@us-east-1 | c-data@us-east-1" {
		t.Fatalf("pages: %q", pages)
	}
	out, err = e.s.ListBuckets(e.ctx, &gen.ListBucketsRequest{MaxBuckets: ptr(int32(4))})
	if err != nil || len(out.Buckets) != 4 || out.ContinuationToken != "" {
		t.Fatalf("exact page: %s %q %v", names(out), out.ContinuationToken, err)
	}

	for _, in := range []gen.ListBucketsRequest{
		{MaxBuckets: ptr(int32(0))},
		{MaxBuckets: ptr(int32(10001))},
		{ContinuationToken: "!!!"},
		{ContinuationToken: "="},
	} {
		_, err := e.s.ListBuckets(e.ctx, &in)
		wantCode(t, err, "InvalidArgument", 400)
	}
	if _, err := e.s.ListBuckets(e.ctx, &gen.ListBucketsRequest{MaxBuckets: ptr(int32(10000))}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.ListBuckets(e.ctx, &gen.ListBucketsRequest{MaxBuckets: ptr(int32(1))}); err != nil {
		t.Fatal(err)
	}
}

func TestBucketDatabaseFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "photos", nil)
	e.create(t, e.ctx, "acl", nil)
	e.sabotage(t, `CREATE TRIGGER no_insert BEFORE INSERT ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_update BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_delete BEFORE DELETE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END;`)
	_, err := e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "new-bucket"})
	wantInternal(t, err)
	_, err = e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "acl"})
	wantInternal(t, err)
	_, err = e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "photos"})
	wantInternal(t, err)

	// A row that can't be read fails the listing.
	e.sabotage(t, `DROP TRIGGER no_insert; INSERT INTO buckets (name, account, region, location, created, ownership, acl) VALUES ('zz', '`+account+`', 'us-east-1', '', 'not a number', 'BucketOwnerEnforced', 'private')`)
	_, err = e.s.ListBuckets(e.ctx, &gen.ListBucketsRequest{})
	wantInternal(t, err)

	e.sabotage(t, `DROP TABLE buckets`)
	_, err = e.s.CreateBucket(e.ctx, &gen.CreateBucketRequest{Bucket: "new-bucket"})
	wantInternal(t, err)
	_, err = e.s.HeadBucket(e.ctx, &gen.HeadBucketRequest{Bucket: "photos"})
	wantInternal(t, err)
	_, err = e.s.ListBuckets(e.ctx, &gen.ListBucketsRequest{})
	wantInternal(t, err)
}

func serve(e *env, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r.WithContext(e.ctx))
	return w
}

func TestServeHTTP(t *testing.T) {
	e := newEnv(t)
	w := serve(e, httptest.NewRequest("PUT", "/photos", strings.NewReader(`<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>eu-west-1</LocationConstraint></CreateBucketConfiguration>`)))
	if w.Code != 200 || w.Header().Get("Location") != "/photos" {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	// A virtual-hosted-style request names the bucket in the host.
	r := httptest.NewRequest("GET", "/?location", nil)
	r.Host = "Photos.s3.nexus.localhost:4750"
	w = serve(e, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">eu-west-1</LocationConstraint>`) {
		t.Fatalf("virtual host: %d %s", w.Code, w.Body)
	}
	r = httptest.NewRequest("GET", "/?location", nil)
	r.Host = "photos.s3.nexus.localhost"
	r.URL.RawPath = "/"
	if w = serve(e, r); w.Code != 200 {
		t.Fatalf("virtual host without a port: %d %s", w.Code, w.Body)
	}
	// The service host on its own is path-style.
	r = httptest.NewRequest("GET", "/", nil)
	r.Host = "s3.nexus.localhost"
	if w = serve(e, r); w.Code != 200 || !strings.Contains(w.Body.String(), "<ListAllMyBucketsResult") {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	w = serve(e, httptest.NewRequest("HEAD", "/photos", nil))
	if w.Code != 301 || w.Header().Get("x-amz-bucket-region") != "eu-west-1" {
		t.Fatalf("head: %d %v", w.Code, w.Header())
	}
	w = serve(e, httptest.NewRequest("GET", "/photos?metadataTable", nil))
	if w.Code != 501 || !strings.Contains(w.Body.String(), "<Code>NotImplemented</Code>") {
		t.Fatalf("unimplemented: %d %s", w.Code, w.Body)
	}
}

func TestImpliedID(t *testing.T) {
	for _, tc := range []struct {
		method, target, copySource, want string
	}{
		{"PUT", "/b/k", "", "PutObject"},
		{"PUT", "/b/k", "src/k", "CopyObject"},
		{"PUT", "/b/k?partNumber=1&uploadId=u", "", "UploadPart"},
		{"PUT", "/b/k?partNumber=1&uploadId=u", "src/k", "UploadPartCopy"},
		{"GET", "/b/k", "", "GetObject"},
		{"GET", "/b/k?uploadId=u", "", "ListParts"},
		{"GET", "/b/k?annotation&annotationName=n", "", "GetObjectAnnotation"},
		{"GET", "/b/k?annotation", "", "ListObjectAnnotations"},
		{"DELETE", "/b/k", "", "DeleteObject"},
		{"DELETE", "/b/k?uploadId=u", "", "AbortMultipartUpload"},
		{"POST", "/b/k?uploadId=u", "", ""},
		{"GET", "/b?analytics&id=x", "", "GetBucketAnalyticsConfiguration"},
		{"GET", "/b?analytics", "", "ListBucketAnalyticsConfigurations"},
		{"GET", "/b?intelligent-tiering", "", "ListBucketIntelligentTieringConfigurations"},
		{"GET", "/b?inventory&id=x", "", "GetBucketInventoryConfiguration"},
		{"GET", "/b?metrics", "", "ListBucketMetricsConfigurations"},
		{"GET", "/b", "", ""},
		{"GET", "/b/", "", ""},
		{"PUT", "/b", "", ""},
		{"GET", "/", "", ""},
	} {
		r := httptest.NewRequest(tc.method, tc.target, nil)
		if tc.copySource != "" {
			r.Header.Set("X-Amz-Copy-Source", tc.copySource)
		}
		if got := impliedID(r, r.URL.Query()); got != tc.want {
			t.Errorf("%s %s: %q, want %q", tc.method, tc.target, got, tc.want)
		}
	}
}

func TestServeObjects(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "photos", nil)
	if e.s.MaxBodyBytes() != 5<<30 {
		t.Fatal(e.s.MaxBodyBytes())
	}
	// Without x-id, a copy is told from an upload by its source header.
	w := serve(e, httptest.NewRequest("PUT", "/photos/cat", strings.NewReader("meow")))
	if w.Code != 200 || w.Header().Get("ETag") != `"`+md5Hex("meow")+`"` {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	r := httptest.NewRequest("PUT", "/photos/copy", nil)
	r.Header.Set("X-Amz-Copy-Source", "photos/cat")
	if w = serve(e, r); w.Code != 200 || !strings.Contains(w.Body.String(), "<CopyObjectResult") {
		t.Fatalf("copy: %d %s", w.Code, w.Body)
	}
	// A ranged read is 206 Partial Content.
	r = httptest.NewRequest("GET", "/photos/cat", nil)
	r.Header.Set("Range", "bytes=1-2")
	if w = serve(e, r); w.Code != 206 || w.Body.String() != "eo" || w.Header().Get("Content-Range") != "bytes 1-2/4" {
		t.Fatalf("range: %d %q %v", w.Code, w.Body, w.Header())
	}
	r = httptest.NewRequest("GET", "/cat", nil)
	r.Host = "photos.s3.nexus.localhost"
	if w = serve(e, r); w.Code != 200 || w.Body.String() != "meow" || w.Header().Get("Content-Type") != "binary/octet-stream" {
		t.Fatalf("get: %d %q %v", w.Code, w.Body, w.Header())
	}
	// An escaped key keeps its escapes through the virtual host rewrite.
	r = httptest.NewRequest("PUT", "/a%2Fb", strings.NewReader("x"))
	r.Host = "photos.s3.nexus.localhost"
	if w = serve(e, r); w.Code != 200 {
		t.Fatalf("escaped put: %d %s", w.Code, w.Body)
	}
	if out, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "photos", Key: "a/b"}); err != nil || *out.ContentLength != 1 {
		t.Fatalf("%+v %v", out, err)
	}
	r = httptest.NewRequest("GET", "/photos/cat", nil)
	r.Header.Set("If-None-Match", `"`+md5Hex("meow")+`"`)
	if w = serve(e, r); w.Code != 304 {
		t.Fatalf("not modified: %d", w.Code)
	}
	r = httptest.NewRequest("POST", "/photos?delete", strings.NewReader(`<Delete><Object><Key>cat</Key></Object><Object><Key>copy</Key></Object></Delete>`))
	r.Header.Set("Content-MD5", "x")
	if w = serve(e, r); w.Code != 200 || strings.Count(w.Body.String(), "<Deleted>") != 2 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	w = serve(e, httptest.NewRequest("GET", "/photos?list-type=2&delimiter=/", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<CommonPrefixes><Prefix>a/</Prefix></CommonPrefixes>") || !strings.Contains(w.Body.String(), "<KeyCount>1</KeyCount>") {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
}

func TestUpgrade(t *testing.T) {
	// A data directory from the first release, which had buckets but no objects.
	dir := t.TempDir()
	m := store.New(dir, store.Normal)
	db, err := m.Open("s3")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background(), db, migrations[:1]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO buckets (name, account, region, location, created, ownership, acl) VALUES ('old', ?, 'us-east-1', '', 0, 'BucketOwnerEnforced', 'private')`, account); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	e := startIn(t, dir)
	e.put(t, e.ctx, "old", "k", "survived")
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "old", Key: "k"}); data != "survived" {
		t.Fatal(data)
	}
}

func TestObjectDatabaseFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "photos", nil)
	e.put(t, e.ctx, "photos", "k", "x")
	e.sabotage(t, `CREATE TRIGGER no_object_insert BEFORE INSERT ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END;
		CREATE TRIGGER no_object_delete BEFORE DELETE ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END;`)
	_, err := e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "photos", Key: "new", Body: body("x")})
	wantInternal(t, err)
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "photos", Key: "k"})
	wantInternal(t, err)

	// Unreadable rows.
	e.sabotage(t, `DROP TRIGGER no_object_insert; UPDATE objects SET metadata = 'not json'`)
	_, err = e.s.GetObject(e.ctx, &gen.GetObjectRequest{Bucket: "photos", Key: "k"})
	wantInternal(t, err)
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "photos", Key: "k", Body: body("x")})
	wantInternal(t, err)
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "photos", Key: "k"})
	wantInternal(t, err)
	_, err = e.s.CopyObject(e.ctx, &gen.CopyObjectRequest{Bucket: "photos", Key: "new", CopySource: "photos/k"})
	wantInternal(t, err)

	e.sabotage(t, `DROP TABLE objects`)
	_, err = e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "photos"})
	wantInternal(t, err)
	e.sabotage(t, `ALTER TABLE buckets RENAME TO gone`)
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "photos", Key: "k", Body: body("x")})
	wantInternal(t, err)
}
