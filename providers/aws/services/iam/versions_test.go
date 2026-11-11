package iam

import (
	"context"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

const writeDoc = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::bucket/*"}]}`

func versionIDs(versions []gen.PolicyVersion) string {
	var ids []string
	for _, v := range versions {
		id := v.VersionId
		if *v.IsDefaultVersion {
			id += "*"
		}
		ids = append(ids, id)
	}
	return strings.Join(ids, ",")
}

func TestPolicyVersions(t *testing.T) {
	e := newEnv(t)
	arn := e.policy(t, "rw").Arn
	v2 := must(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: arn, PolicyDocument: writeDoc})).PolicyVersion
	if v2.VersionId != "v2" || *v2.IsDefaultVersion || v2.CreateDate == nil {
		t.Fatalf("%+v", v2)
	}
	// A version made the default is the one the policy applies.
	must(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: arn, PolicyDocument: writeDoc, SetAsDefault: ptr(true)}))
	if p := must(e.s.GetPolicy(e.ctx, &gen.GetPolicyRequest{PolicyArn: arn})).Policy; p.DefaultVersionId != "v3" {
		t.Fatalf("%+v", p)
	}
	v3 := must(e.s.GetPolicyVersion(e.ctx, &gen.GetPolicyVersionRequest{PolicyArn: arn, VersionId: "v3"})).PolicyVersion
	if !*v3.IsDefaultVersion || decode(t, v3.Document) != writeDoc {
		t.Fatalf("%+v", v3)
	}
	if v1 := must(e.s.GetPolicyVersion(e.ctx, &gen.GetPolicyVersionRequest{PolicyArn: arn, VersionId: "v1"})).PolicyVersion; *v1.IsDefaultVersion || decode(t, v1.Document) != readDoc {
		t.Fatalf("%+v", v1)
	}
	// Lists are newest first and leave documents out.
	list := must(e.s.ListPolicyVersions(e.ctx, &gen.ListPolicyVersionsRequest{PolicyArn: arn}))
	if versionIDs(list.Versions) != "v3*,v2,v1" || list.Versions[0].Document != "" {
		t.Fatalf("%+v", list.Versions)
	}
	if page := must(e.s.ListPolicyVersions(e.ctx, &gen.ListPolicyVersionsRequest{PolicyArn: arn, MaxItems: ptr(int32(1))})); !*page.IsTruncated || len(page.Versions) != 1 {
		t.Fatalf("%+v", page)
	}
	must(e.s.SetDefaultPolicyVersion(e.ctx, &gen.SetDefaultPolicyVersionRequest{PolicyArn: arn, VersionId: "v1"}))
	// The default can't be deleted, and others can. Numbers aren't reused.
	wantCode(t, second(e.s.DeletePolicyVersion(e.ctx, &gen.DeletePolicyVersionRequest{PolicyArn: arn, VersionId: "v1"})), "DeleteConflict")
	must(e.s.DeletePolicyVersion(e.ctx, &gen.DeletePolicyVersionRequest{PolicyArn: arn, VersionId: "v3"}))
	if v := must(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: arn, PolicyDocument: writeDoc})).PolicyVersion; v.VersionId != "v4" {
		t.Fatalf("%+v", v)
	}
	// A policy keeps five versions at most.
	for range 2 {
		must(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: arn, PolicyDocument: writeDoc}))
	}
	wantCode(t, second(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: arn, PolicyDocument: writeDoc})), "LimitExceeded")
	// A policy with versions besides its default can't be deleted until they're gone.
	wantCode(t, second(e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: arn})), "DeleteConflict")
	for _, v := range []string{"v2", "v4", "v5", "v6"} {
		must(e.s.DeletePolicyVersion(e.ctx, &gen.DeletePolicyVersionRequest{PolicyArn: arn, VersionId: v}))
	}
	must(e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: arn}))
	wantCode(t, second(e.s.GetPolicyVersion(e.ctx, &gen.GetPolicyVersionRequest{PolicyArn: arn, VersionId: "v1"})), "NoSuchEntity")
}

func TestPolicyVersionErrors(t *testing.T) {
	e := newEnv(t)
	arn := e.policy(t, "rw").Arn
	missing := "arn:aws:iam::111111111111:policy/missing"
	for _, id := range []string{"v9", "x", "v0", ""} {
		wantCode(t, second(e.s.GetPolicyVersion(e.ctx, &gen.GetPolicyVersionRequest{PolicyArn: arn, VersionId: id})), "NoSuchEntity")
		wantCode(t, second(e.s.SetDefaultPolicyVersion(e.ctx, &gen.SetDefaultPolicyVersionRequest{PolicyArn: arn, VersionId: id})), "NoSuchEntity")
		wantCode(t, second(e.s.DeletePolicyVersion(e.ctx, &gen.DeletePolicyVersionRequest{PolicyArn: arn, VersionId: id})), "NoSuchEntity")
	}
	for _, err := range []error{
		second(e.s.GetPolicyVersion(e.ctx, &gen.GetPolicyVersionRequest{PolicyArn: missing, VersionId: "v1"})),
		second(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: missing, PolicyDocument: readDoc})),
		second(e.s.SetDefaultPolicyVersion(e.ctx, &gen.SetDefaultPolicyVersionRequest{PolicyArn: missing, VersionId: "v1"})),
		second(e.s.DeletePolicyVersion(e.ctx, &gen.DeletePolicyVersionRequest{PolicyArn: missing, VersionId: "v1"})),
		second(e.s.ListPolicyVersions(e.ctx, &gen.ListPolicyVersionsRequest{PolicyArn: missing})),
	} {
		wantCode(t, err, "NoSuchEntity")
	}
	wantCode(t, second(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: arn, PolicyDocument: "{}"})), "MalformedPolicyDocument")
	wantCode(t, second(e.s.ListPolicyVersions(e.ctx, &gen.ListPolicyVersionsRequest{PolicyArn: arn, Marker: "x"})), "InvalidInput")

	// Database failures are internal errors.
	for _, tc := range []struct {
		name, inject string
		call         func() error
	}{
		{"read version", "DROP TABLE policy_versions", func() error {
			return second(e.s.GetPolicyVersion(e.ctx, &gen.GetPolicyVersionRequest{PolicyArn: arn, VersionId: "v1"}))
		}},
		{"count versions", "DROP TABLE policy_versions", func() error {
			return second(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: arn, PolicyDocument: readDoc}))
		}},
		{"insert version", fail("INSERT", "policy_versions"), func() error {
			return second(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: arn, PolicyDocument: readDoc}))
		}},
		{"bump version", fail("UPDATE", "policies"), func() error {
			return second(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: arn, PolicyDocument: readDoc}))
		}},
		{"set default", fail("UPDATE", "policies"), func() error {
			return second(e.s.SetDefaultPolicyVersion(e.ctx, &gen.SetDefaultPolicyVersionRequest{PolicyArn: arn, VersionId: "v1"}))
		}},
		{"read default", "DROP TABLE policy_versions", func() error {
			return second(e.s.SetDefaultPolicyVersion(e.ctx, &gen.SetDefaultPolicyVersionRequest{PolicyArn: arn, VersionId: "v1"}))
		}},
		{"delete version", "DROP TABLE policy_versions", func() error {
			return second(e.s.DeletePolicyVersion(e.ctx, &gen.DeletePolicyVersionRequest{PolicyArn: arn, VersionId: "v2"}))
		}},
		{"list versions", "DROP TABLE policy_versions", func() error {
			return second(e.s.ListPolicyVersions(e.ctx, &gen.ListPolicyVersionsRequest{PolicyArn: arn}))
		}},
		{"count before delete", "DROP TABLE policy_versions", func() error {
			return second(e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: arn}))
		}},
		{"delete versions", fail("DELETE", "policy_versions"), func() error {
			return second(e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: arn}))
		}},
		{"create first version", fail("INSERT", "policy_versions"), func() error {
			return second(e.s.CreatePolicy(e.ctx, &gen.CreatePolicyRequest{PolicyName: "other", PolicyDocument: readDoc}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e = newEnv(t)
			arn = e.policy(t, "rw").Arn
			execAll(t, e.s.db, tc.inject)
			wantInternal(t, tc.call())
		})
	}
	// Making a new version the default can fail as it's saved.
	e = newEnv(t)
	arn = e.policy(t, "rw").Arn
	execAll(t, e.s.db, `CREATE TRIGGER f BEFORE UPDATE OF data ON policies BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	wantInternal(t, second(e.s.CreatePolicyVersion(e.ctx, &gen.CreatePolicyVersionRequest{PolicyArn: arn, PolicyDocument: readDoc, SetAsDefault: ptr(true)})))
}

func TestPermissionsBoundaries(t *testing.T) {
	e := newEnv(t)
	arn := e.policy(t, "boundary").Arn
	e.role(t, "app")
	e.user(t, "ana")
	must(e.s.PutRolePermissionsBoundary(e.ctx, &gen.PutRolePermissionsBoundaryRequest{RoleName: "app", PermissionsBoundary: arn}))
	must(e.s.PutUserPermissionsBoundary(e.ctx, &gen.PutUserPermissionsBoundaryRequest{UserName: "ana", PermissionsBoundary: awsPolicy}))
	r := must(e.s.GetRole(e.ctx, &gen.GetRoleRequest{RoleName: "app"})).Role
	if r.PermissionsBoundary.PermissionsBoundaryArn != arn || r.PermissionsBoundary.PermissionsBoundaryType != "PermissionsBoundaryPolicy" {
		t.Fatalf("%+v", r.PermissionsBoundary)
	}
	if u := must(e.s.GetUser(e.ctx, &gen.GetUserRequest{UserName: "ana"})).User; u.PermissionsBoundary.PermissionsBoundaryArn != awsPolicy {
		t.Fatalf("%+v", u.PermissionsBoundary)
	}
	// A policy in use as a boundary is counted, and can't be deleted.
	if p := must(e.s.GetPolicy(e.ctx, &gen.GetPolicyRequest{PolicyArn: arn})).Policy; *p.PermissionsBoundaryUsageCount != 1 || *p.AttachmentCount != 0 {
		t.Fatalf("%+v", p)
	}
	wantCode(t, second(e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: arn})), "DeleteConflict")
	must(e.s.DeleteRolePermissionsBoundary(e.ctx, &gen.DeleteRolePermissionsBoundaryRequest{RoleName: "app"}))
	must(e.s.DeleteUserPermissionsBoundary(e.ctx, &gen.DeleteUserPermissionsBoundaryRequest{UserName: "ana"}))
	if r := must(e.s.GetRole(e.ctx, &gen.GetRoleRequest{RoleName: "app"})).Role; r.PermissionsBoundary != nil {
		t.Fatalf("%+v", r.PermissionsBoundary)
	}
	must(e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: arn}))

	missing := "arn:aws:iam::111111111111:policy/missing"
	for _, err := range []error{
		second(e.s.PutRolePermissionsBoundary(e.ctx, &gen.PutRolePermissionsBoundaryRequest{RoleName: "app", PermissionsBoundary: missing})),
		second(e.s.PutUserPermissionsBoundary(e.ctx, &gen.PutUserPermissionsBoundaryRequest{UserName: "ana", PermissionsBoundary: missing})),
		second(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "r2", AssumeRolePolicyDocument: trustDoc, PermissionsBoundary: missing})),
		second(e.s.CreateUser(e.ctx, &gen.CreateUserRequest{UserName: "u2", PermissionsBoundary: missing})),
		second(e.s.PutRolePermissionsBoundary(e.ctx, &gen.PutRolePermissionsBoundaryRequest{RoleName: "missing", PermissionsBoundary: awsPolicy})),
		second(e.s.DeleteRolePermissionsBoundary(e.ctx, &gen.DeleteRolePermissionsBoundaryRequest{RoleName: "missing"})),
		second(e.s.PutUserPermissionsBoundary(e.ctx, &gen.PutUserPermissionsBoundaryRequest{UserName: "missing", PermissionsBoundary: awsPolicy})),
		second(e.s.DeleteUserPermissionsBoundary(e.ctx, &gen.DeleteUserPermissionsBoundaryRequest{UserName: "missing"})),
	} {
		wantCode(t, err, "NoSuchEntity")
	}
	execAll(t, e.s.db, fail("UPDATE", "roles"), fail("UPDATE", "users"))
	for _, err := range []error{
		second(e.s.PutRolePermissionsBoundary(e.ctx, &gen.PutRolePermissionsBoundaryRequest{RoleName: "app", PermissionsBoundary: awsPolicy})),
		second(e.s.DeleteRolePermissionsBoundary(e.ctx, &gen.DeleteRolePermissionsBoundaryRequest{RoleName: "app"})),
		second(e.s.PutUserPermissionsBoundary(e.ctx, &gen.PutUserPermissionsBoundaryRequest{UserName: "ana", PermissionsBoundary: awsPolicy})),
		second(e.s.DeleteUserPermissionsBoundary(e.ctx, &gen.DeleteUserPermissionsBoundaryRequest{UserName: "ana"})),
	} {
		wantInternal(t, err)
	}
}

func TestListEntitiesForPolicy(t *testing.T) {
	e := newEnv(t)
	arn := e.policy(t, "shared").Arn
	for _, name := range []string{"web", "batch"} {
		e.role(t, name)
	}
	must(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "ops", Path: "/ops/", AssumeRolePolicyDocument: trustDoc}))
	e.user(t, "ana")
	for _, name := range []string{"web", "ops"} {
		must(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: name, PolicyArn: arn}))
	}
	must(e.s.AttachUserPolicy(e.ctx, &gen.AttachUserPolicyRequest{UserName: "ana", PolicyArn: arn}))
	must(e.s.PutRolePermissionsBoundary(e.ctx, &gen.PutRolePermissionsBoundaryRequest{RoleName: "batch", PermissionsBoundary: arn}))
	names := func(in gen.ListEntitiesForPolicyRequest) string {
		t.Helper()
		in.PolicyArn = arn
		out := must(e.s.ListEntitiesForPolicy(e.ctx, &in))
		var got []string
		for _, r := range out.PolicyRoles {
			if !strings.HasPrefix(r.RoleId, "AROA") {
				t.Fatalf("%+v", r)
			}
			got = append(got, "role:"+r.RoleName)
		}
		for _, u := range out.PolicyUsers {
			got = append(got, "user:"+u.UserName)
		}
		return strings.Join(got, ",")
	}
	for _, tc := range []struct {
		in   gen.ListEntitiesForPolicyRequest
		want string
	}{
		{gen.ListEntitiesForPolicyRequest{}, "role:batch,role:ops,role:web,user:ana"},
		{gen.ListEntitiesForPolicyRequest{PolicyUsageFilter: "PermissionsPolicy"}, "role:ops,role:web,user:ana"},
		{gen.ListEntitiesForPolicyRequest{PolicyUsageFilter: "PermissionsBoundary"}, "role:batch"},
		{gen.ListEntitiesForPolicyRequest{EntityFilter: "User"}, "user:ana"},
		{gen.ListEntitiesForPolicyRequest{EntityFilter: "Role", PathPrefix: "/ops/"}, "role:ops"},
		{gen.ListEntitiesForPolicyRequest{EntityFilter: "Group"}, ""},
		{gen.ListEntitiesForPolicyRequest{EntityFilter: "LocalManagedPolicy"}, "role:batch,role:ops,role:web,user:ana"},
		{gen.ListEntitiesForPolicyRequest{EntityFilter: "AWSManagedPolicy"}, ""},
		{gen.ListEntitiesForPolicyRequest{MaxItems: ptr(int32(3))}, "role:batch,role:ops,role:web"},
		{gen.ListEntitiesForPolicyRequest{Marker: "3"}, "user:ana"},
	} {
		if got := names(tc.in); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.in, got, tc.want)
		}
	}
	// AWS managed policies are listed by ARN too.
	must(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: "web", PolicyArn: awsPolicy}))
	out := must(e.s.ListEntitiesForPolicy(e.ctx, &gen.ListEntitiesForPolicyRequest{PolicyArn: awsPolicy, EntityFilter: "AWSManagedPolicy"}))
	if len(out.PolicyRoles) != 1 || out.PolicyRoles[0].RoleName != "web" {
		t.Fatalf("%+v", out)
	}
	if out := must(e.s.ListEntitiesForPolicy(e.ctx, &gen.ListEntitiesForPolicyRequest{PolicyArn: awsPolicy, EntityFilter: "LocalManagedPolicy"})); len(out.PolicyRoles) != 0 {
		t.Fatalf("%+v", out)
	}

	for _, in := range []gen.ListEntitiesForPolicyRequest{{PolicyArn: arn, EntityFilter: "Bucket"}, {PolicyArn: arn, PolicyUsageFilter: "Both"}, {PolicyArn: arn, Marker: "x"}} {
		wantCode(t, second(e.s.ListEntitiesForPolicy(e.ctx, &in)), "InvalidInput")
	}
	wantCode(t, second(e.s.ListEntitiesForPolicy(e.ctx, &gen.ListEntitiesForPolicyRequest{PolicyArn: "arn:aws:iam::111111111111:policy/missing"})), "NoSuchEntity")
	execAll(t, e.s.db, "DROP TABLE users")
	wantInternal(t, second(e.s.ListEntitiesForPolicy(e.ctx, &gen.ListEntitiesForPolicyRequest{PolicyArn: awsPolicy})))
}

// TestUpgrade checks that a policy created before versions were
// kept separately gets its document as v1.
func TestUpgrade(t *testing.T) {
	dir := t.TempDir()
	m := store.New(dir, store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	db, err := m.Open("iam")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background(), db, migrations[:1]); err != nil {
		t.Fatal(err)
	}
	execAll(t, db, `INSERT INTO policies (account, name, arn, data, document) VALUES ('111111111111', 'old', 'arn:aws:iam::111111111111:policy/old',
		'{"PolicyName":"old","Arn":"arn:aws:iam::111111111111:policy/old","DefaultVersionId":"v1","CreateDate":"2025-06-01T12:00:00Z"}', '`+readDoc+`')`)
	s := New()
	if err := s.Start(context.Background(), kernel.Kernel{Store: m, Clock: clock.NewFake(start)}); err != nil {
		t.Fatal(err)
	}
	ctx := as("111111111111")
	v := must(s.GetPolicyVersion(ctx, &gen.GetPolicyVersionRequest{PolicyArn: "arn:aws:iam::111111111111:policy/old", VersionId: "v1"})).PolicyVersion
	if decode(t, v.Document) != readDoc || v.CreateDate.Format("2006-01-02T15:04:05Z") != "2025-06-01T12:00:00Z" || !*v.IsDefaultVersion {
		t.Fatalf("%+v", v)
	}
	if n := must(s.CreatePolicyVersion(ctx, &gen.CreatePolicyVersionRequest{PolicyArn: "arn:aws:iam::111111111111:policy/old", PolicyDocument: writeDoc})).PolicyVersion; n.VersionId != "v2" {
		t.Fatalf("%+v", n)
	}
}
