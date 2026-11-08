package sts

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sts/api"
)

const (
	callerAccount = "111111111111"
	roleArn       = "arn:aws:iam::222222222222:role/path/to/Deployer"
)

var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

type env struct {
	s     *Service
	clock *clock.Fake
	sched *scheduler.Scheduler
}

func startIn(t *testing.T, dir string) *env {
	t.Helper()
	m := store.New(dir, store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	fake := clock.NewFake(start)
	sched := scheduler.New(scheduler.DefaultOptions(fake))
	s := New()
	if err := s.Start(context.Background(), kernel.Kernel{Store: m, Clock: fake, Scheduler: sched}); err != nil {
		t.Fatal(err)
	}
	return &env{s: s, clock: fake, sched: sched}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return startIn(t, t.TempDir())
}

// as returns a context for a caller using an access key, in an account.
func as(accessKey, account string) context.Context {
	return kernel.WithPrincipal(context.Background(), kernel.Principal{ID: accessKey, Scope: kernel.Scope{Provider: "aws", Path: []kernel.ScopeSegment{{Key: "account", Value: account}, {Key: "region", Value: "us-east-1"}}}})
}

var root = as("AKIDROOT", callerAccount)

func ptr[T any](v T) *T { return &v }

func wantCode(t *testing.T, err error, want string) {
	t.Helper()
	var e *awserr.Error
	if !errors.As(err, &e) || e.Code() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

func (e *env) assume(t *testing.T, ctx context.Context, in *gen.AssumeRoleRequest) *gen.AssumeRoleResponse {
	t.Helper()
	out, err := e.s.AssumeRole(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGetCallerIdentityForLongTermCredentials(t *testing.T) {
	e := newEnv(t)
	out, err := e.s.GetCallerIdentity(root, &gen.GetCallerIdentityRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Account != callerAccount || out.Arn != "arn:aws:iam::111111111111:root" || out.UserId != callerAccount {
		t.Fatalf("%+v", out)
	}
}

func TestAssumeRoleIssuesCredentialsInTheRolesAccount(t *testing.T) {
	e := newEnv(t)
	out := e.assume(t, root, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "build-42", SourceIdentity: "alice"})
	c := out.Credentials
	if !regexp.MustCompile(`^ASIA[A-Z2-7]{16}$`).MatchString(c.AccessKeyId) || len(c.SecretAccessKey) != 40 || len(c.SessionToken) < 100 {
		t.Fatalf("%+v", c)
	}
	if !c.Expiration.Equal(start.Add(time.Hour)) {
		t.Fatalf("expiration = %v", c.Expiration)
	}
	if out.AssumedRoleUser.Arn != "arn:aws:sts::222222222222:assumed-role/Deployer/build-42" || out.SourceIdentity != "alice" {
		t.Fatalf("%+v", out)
	}
	if !regexp.MustCompile(`^AROA[A-Z2-7]{17}:build-42$`).MatchString(out.AssumedRoleUser.AssumedRoleId) {
		t.Fatalf("role ID = %s", out.AssumedRoleUser.AssumedRoleId)
	}

	who, err := e.s.GetCallerIdentity(as(c.AccessKeyId, "222222222222"), &gen.GetCallerIdentityRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if who.Account != "222222222222" || who.Arn != out.AssumedRoleUser.Arn || who.UserId != out.AssumedRoleUser.AssumedRoleId {
		t.Fatalf("%+v", who)
	}

	sess, found, err := e.s.Lookup(context.Background(), c.AccessKeyId)
	if err != nil || !found || sess.Secret != c.SecretAccessKey || sess.Token != c.SessionToken || sess.Kind != kindRole || !sess.Expires.Equal(*c.Expiration) {
		t.Fatalf("%+v, %v, %v", sess, found, err)
	}
}

func TestRoleIDIsStablePerRole(t *testing.T) {
	e := newEnv(t)
	first := e.assume(t, root, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "one"}).AssumedRoleUser.AssumedRoleId
	second := e.assume(t, root, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "two"}).AssumedRoleUser.AssumedRoleId
	other := e.assume(t, root, &gen.AssumeRoleRequest{RoleArn: "arn:aws:iam::222222222222:role/Other", RoleSessionName: "one"}).AssumedRoleUser.AssumedRoleId
	stem := func(id string) string { return strings.SplitN(id, ":", 2)[0] }
	if stem(first) != stem(second) || stem(first) == stem(other) {
		t.Fatalf("%s %s %s", first, second, other)
	}
}

func TestEveryIssueIsUnique(t *testing.T) {
	e := newEnv(t)
	seen := map[string]bool{}
	for range 20 {
		c := e.assume(t, root, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "s1"}).Credentials
		for _, v := range []string{c.AccessKeyId, c.SecretAccessKey, c.SessionToken} {
			if seen[v] {
				t.Fatalf("value issued twice: %s", v)
			}
			seen[v] = true
		}
	}
}

func TestAssumeRoleDurationLimits(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		seconds int32
		ok      bool
	}{{899, false}, {900, true}, {43200, true}, {43201, false}} {
		out, err := e.s.AssumeRole(root, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "s1", DurationSeconds: ptr(tc.seconds)})
		switch {
		case tc.ok && err != nil:
			t.Errorf("%d: %v", tc.seconds, err)
		case tc.ok && !out.Credentials.Expiration.Equal(start.Add(time.Duration(tc.seconds)*time.Second)):
			t.Errorf("%d: expiration %v", tc.seconds, out.Credentials.Expiration)
		case !tc.ok && err == nil:
			t.Errorf("%d: accepted", tc.seconds)
		}
	}
}

func TestChainedRolesAreLimitedToOneHour(t *testing.T) {
	e := newEnv(t)
	first := e.assume(t, root, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "first"}).Credentials
	chained := as(first.AccessKeyId, "222222222222")
	if _, err := e.s.AssumeRole(chained, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "second", DurationSeconds: ptr(int32(3600))}); err != nil {
		t.Fatalf("one hour should be allowed: %v", err)
	}
	_, err := e.s.AssumeRole(chained, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "second", DurationSeconds: ptr(int32(3601))})
	wantCode(t, err, "ValidationError")
}

func TestAssumeRoleValidation(t *testing.T) {
	e := newEnv(t)
	for name, in := range map[string]*gen.AssumeRoleRequest{
		"not an ARN":        {RoleArn: "Deployer", RoleSessionName: "s1"},
		"user, not role":    {RoleArn: "arn:aws:iam::222222222222:user/bob", RoleSessionName: "s1"},
		"short account":     {RoleArn: "arn:aws:iam::2222:role/r", RoleSessionName: "s1"},
		"bad role name":     {RoleArn: "arn:aws:iam::222222222222:role/has space", RoleSessionName: "s1"},
		"short session":     {RoleArn: roleArn, RoleSessionName: "a"},
		"long session":      {RoleArn: roleArn, RoleSessionName: strings.Repeat("a", 65)},
		"bad session chars": {RoleArn: roleArn, RoleSessionName: "has space"},
	} {
		_, err := e.s.AssumeRole(root, in)
		var ae *awserr.Error
		if !errors.As(err, &ae) || ae.Code() != "ValidationError" || ae.Status != 400 {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	for _, ok := range []string{"arn:aws:iam::222222222222:role/r", "arn:aws:iam::222222222222:role/a/b/c/r", "arn:aws:iam::222222222222:role/" + strings.Repeat("r", 64)} {
		if _, err := e.s.AssumeRole(root, &gen.AssumeRoleRequest{RoleArn: ok, RoleSessionName: "s1"}); err != nil {
			t.Errorf("%s was rejected: %v", ok, err)
		}
	}
}

func TestGetSessionTokenKeepsTheCallersIdentity(t *testing.T) {
	e := newEnv(t)
	out, err := e.s.GetSessionToken(root, &gen.GetSessionTokenRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Credentials.Expiration.Equal(start.Add(12 * time.Hour)) {
		t.Fatalf("expiration = %v", out.Credentials.Expiration)
	}
	who, err := e.s.GetCallerIdentity(as(out.Credentials.AccessKeyId, callerAccount), &gen.GetCallerIdentityRequest{})
	if err != nil || who.Arn != "arn:aws:iam::111111111111:root" || who.Account != callerAccount {
		t.Fatalf("%+v, %v", who, err)
	}
}

func TestGetSessionTokenValidation(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		seconds int32
		ok      bool
	}{{899, false}, {900, true}, {129600, true}, {129601, false}} {
		_, err := e.s.GetSessionToken(root, &gen.GetSessionTokenRequest{DurationSeconds: ptr(tc.seconds)})
		if (err == nil) != tc.ok {
			t.Errorf("%d: %v", tc.seconds, err)
		}
	}
	for name, ctx := range map[string]context.Context{
		"role credentials": as(e.assume(t, root, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "s1"}).Credentials.AccessKeyId, "222222222222"),
		"session credentials": func() context.Context {
			out, err := e.s.GetSessionToken(root, &gen.GetSessionTokenRequest{})
			if err != nil {
				t.Fatal(err)
			}
			return as(out.Credentials.AccessKeyId, callerAccount)
		}(),
	} {
		_, err := e.s.GetSessionToken(ctx, &gen.GetSessionTokenRequest{})
		var ae *awserr.Error
		if !errors.As(err, &ae) || ae.Code() != "AccessDenied" || ae.Status != 403 {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestLookupOfUnknownKey(t *testing.T) {
	e := newEnv(t)
	if _, found, err := e.s.Lookup(context.Background(), "ASIAUNKNOWN"); found || err != nil {
		t.Fatalf("%v, %v", found, err)
	}
}

func (e *env) rows(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestExpiredSessionsAreKeptForADayThenRemoved(t *testing.T) {
	e := newEnv(t)
	e.assume(t, root, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "s1", DurationSeconds: ptr(int32(900))})
	e.clock.Advance(15*time.Minute + 24*time.Hour - time.Millisecond)
	if _, err := e.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.rows(t) != 1 {
		t.Fatal("removed before the retention period ended")
	}
	e.clock.Advance(time.Hour)
	if _, err := e.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.rows(t) != 0 {
		t.Fatal("not removed after the retention period")
	}
}

func execAll(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, q := range statements {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGetCallerIdentityReportsDatabaseFailures(t *testing.T) {
	e := newEnv(t)
	execAll(t, e.s.db, "DROP TABLE sessions")
	if _, err := e.s.GetCallerIdentity(root, &gen.GetCallerIdentityRequest{}); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := e.s.AssumeRole(root, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "s1"}); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := e.s.GetSessionToken(root, &gen.GetSessionTokenRequest{}); err == nil {
		t.Fatal("expected an error")
	}
	if err := e.s.removeExpired(context.Background(), scheduler.Timer{}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestIssueFailuresAreReported(t *testing.T) {
	e := newEnv(t)
	execAll(t, e.s.db, "CREATE TRIGGER f BEFORE INSERT ON sessions BEGIN SELECT RAISE(ABORT, 'injected'); END")
	if _, err := e.s.AssumeRole(root, &gen.AssumeRoleRequest{RoleArn: roleArn, RoleSessionName: "s1"}); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := e.s.GetSessionToken(root, &gen.GetSessionTokenRequest{}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestStartFailures(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New().Start(context.Background(), kernel.Kernel{Store: store.New(filepath.Join(file, "x"), store.Normal)}); err == nil {
		t.Fatal("expected an error for an unusable directory")
	}
	m := store.New(t.TempDir(), store.Normal)
	defer m.Close()
	db, err := m.Open("sts")
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, db, "PRAGMA user_version = 99")
	if err := New().Start(context.Background(), kernel.Kernel{Store: m}); err == nil {
		t.Fatal("expected an error for newer data")
	}
	dir := t.TempDir()
	first := startIn(t, dir)
	execAll(t, first.s.db, "DELETE FROM timers", "CREATE TRIGGER f BEFORE INSERT ON timers BEGIN SELECT RAISE(ABORT, 'injected'); END")
	m2 := store.New(dir, store.Normal)
	defer m2.Close()
	fake := clock.NewFake(start)
	if err := New().Start(context.Background(), kernel.Kernel{Store: m2, Clock: fake, Scheduler: scheduler.New(scheduler.DefaultOptions(fake))}); err == nil {
		t.Fatal("expected an error scheduling the cleanup")
	}
}

func TestServeHTTPAnswersInXML(t *testing.T) {
	e := newEnv(t)
	r := httptest.NewRequest("POST", "/", strings.NewReader("Action=GetCallerIdentity&Version=2011-06-15"))
	r = r.WithContext(root)
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	var got struct {
		Result gen.GetCallerIdentityResponse `xml:"GetCallerIdentityResult"`
	}
	if err := xml.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || got.Result.Account != callerAccount {
		t.Fatalf("%d %s, %v", w.Code, w.Body, err)
	}
}

func TestDescriptorHealthAndStop(t *testing.T) {
	e := newEnv(t)
	d := e.s.Descriptor()
	if d.Name != "sts" || d.Operations["AssumeRole"] != kernel.LevelPartial || d.Operations["AssumeRoot"] != kernel.LevelNone {
		t.Fatalf("%+v", d)
	}
	if err := e.s.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d.Operations["GetFederationToken"] != kernel.LevelNone {
		t.Fatal("an unbuilt operation should be level none")
	}
	_, err := e.s.GetFederationToken(root, &gen.GetFederationTokenRequest{})
	var ae *awserr.Error
	if !errors.As(err, &ae) || ae.Status != http.StatusNotImplemented {
		t.Fatalf("err = %v", err)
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
