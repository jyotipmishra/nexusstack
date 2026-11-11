package iam

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

const (
	trustDoc  = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	readDoc   = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::bucket/*"}]}`
	awsPolicy = "arn:aws:iam::aws:policy/ReadOnlyAccess"
)

var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

type env struct {
	s   *Service
	ctx context.Context
}

func as(account string) context.Context {
	return kernel.WithPrincipal(context.Background(), kernel.Principal{ID: "AKIDROOT", Scope: kernel.Scope{Provider: "aws", Path: []kernel.ScopeSegment{{Key: "account", Value: account}}}})
}

func newEnv(t *testing.T) *env {
	t.Helper()
	m := store.New(t.TempDir(), store.Normal)
	t.Cleanup(func() { _ = m.Close() })
	s := New()
	if err := s.Start(context.Background(), kernel.Kernel{Store: m, Clock: clock.NewFake(start)}); err != nil {
		t.Fatal(err)
	}
	s.db.SetMaxOpenConns(1) // Keeps test-only triggers visible to every call.
	return &env{s: s, ctx: as("111111111111")}
}

func ptr[T any](v T) *T { return &v }

// must returns v, and fails the test by panicking on an error. It can't take t, because Go
// doesn't let a call returning two values share an argument list.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func wantCode(t *testing.T, err error, want string) {
	t.Helper()
	var e *awserr.Error
	if !errors.As(err, &e) || e.Code() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

func (e *env) role(t *testing.T, name string) *gen.Role {
	t.Helper()
	return must(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: name, AssumeRolePolicyDocument: trustDoc})).Role
}

func (e *env) policy(t *testing.T, name string) *gen.Policy {
	t.Helper()
	return must(e.s.CreatePolicy(e.ctx, &gen.CreatePolicyRequest{PolicyName: name, PolicyDocument: readDoc})).Policy
}

func (e *env) user(t *testing.T, name string) *gen.User {
	t.Helper()
	return must(e.s.CreateUser(e.ctx, &gen.CreateUserRequest{UserName: name})).User
}

func decode(t *testing.T, s string) string {
	t.Helper()
	return must(url.QueryUnescape(s))
}

func TestRoleLifecycle(t *testing.T) {
	e := newEnv(t)
	e.policy(t, "Boundary")
	created := must(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{
		RoleName: "Deployer", Path: "/ci/", Description: "Deploys", MaxSessionDuration: ptr(int32(7200)), AssumeRolePolicyDocument: trustDoc,
		PermissionsBoundary: "arn:aws:iam::111111111111:policy/Boundary", Tags: []gen.Tag{{Key: "team", Value: "platform"}},
	})).Role
	if created.Arn != "arn:aws:iam::111111111111:role/ci/Deployer" || !strings.HasPrefix(created.RoleId, "AROA") || len(created.RoleId) != 21 {
		t.Fatalf("%+v", created)
	}
	if *created.MaxSessionDuration != 7200 || !created.CreateDate.Equal(start) || created.PermissionsBoundary.PermissionsBoundaryType != "PermissionsBoundaryPolicy" {
		t.Fatalf("%+v", created)
	}
	got := must(e.s.GetRole(e.ctx, &gen.GetRoleRequest{RoleName: "deployer"})).Role
	if got.RoleId != created.RoleId || got.Tags[0].Value != "platform" || got.Description != "Deploys" {
		t.Fatalf("names should match without regard to case: %+v", got)
	}
	// IAM returns documents URL-encoded, with spaces as %20, as AWS does.
	if strings.Contains(got.AssumeRolePolicyDocument, "{") || decode(t, got.AssumeRolePolicyDocument) != trustDoc {
		t.Fatalf("document = %q", got.AssumeRolePolicyDocument)
	}
	newTrust := `{"Version":"2012-10-17","Statement":{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::1:root"},"Action":"sts:AssumeRole"}}`
	must(e.s.UpdateAssumeRolePolicy(e.ctx, &gen.UpdateAssumeRolePolicyRequest{RoleName: "Deployer", PolicyDocument: newTrust}))
	if got := must(e.s.GetRole(e.ctx, &gen.GetRoleRequest{RoleName: "Deployer"})).Role; decode(t, got.AssumeRolePolicyDocument) != newTrust {
		t.Fatal("the trust policy wasn't updated")
	}
	must(e.s.DeleteRole(e.ctx, &gen.DeleteRoleRequest{RoleName: "Deployer"}))
	_, err := e.s.GetRole(e.ctx, &gen.GetRoleRequest{RoleName: "Deployer"})
	wantCode(t, err, "NoSuchEntity")
}

func TestRoleDefaults(t *testing.T) {
	e := newEnv(t)
	r := e.role(t, "Plain")
	if r.Path != "/" || *r.MaxSessionDuration != 3600 || r.PermissionsBoundary != nil || r.Arn != "arn:aws:iam::111111111111:role/Plain" {
		t.Fatalf("%+v", r)
	}
}

func TestSpacesAreEncodedAsPercent20(t *testing.T) {
	if got := encodeDocument(`{"a": "b c"}`); strings.Contains(got, "+") || !strings.Contains(got, "%20") {
		t.Fatalf("got %s", got)
	}
}

func TestAccountsAreSeparate(t *testing.T) {
	e := newEnv(t)
	e.role(t, "Shared")
	other := as("222222222222")
	if _, err := e.s.GetRole(other, &gen.GetRoleRequest{RoleName: "Shared"}); err == nil {
		t.Fatal("another account saw the role")
	}
	if _, err := e.s.CreateRole(other, &gen.CreateRoleRequest{RoleName: "Shared", AssumeRolePolicyDocument: trustDoc}); err != nil {
		t.Fatalf("the same name should be free in another account: %v", err)
	}
	p := e.policy(t, "Read")
	if _, err := e.s.GetPolicy(other, &gen.GetPolicyRequest{PolicyArn: p.Arn}); err == nil {
		t.Fatal("another account read the policy")
	}
	if _, err := e.s.AttachRolePolicy(other, &gen.AttachRolePolicyRequest{RoleName: "Shared", PolicyArn: p.Arn}); err == nil {
		t.Fatal("another account attached the policy")
	}
}

func TestListRolesPagingAndPaths(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"c", "a", "b"} {
		e.role(t, name)
	}
	must(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "d", Path: "/team/", AssumeRolePolicyDocument: trustDoc}))
	first := must(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{MaxItems: ptr(int32(2))}))
	if len(first.Roles) != 2 || first.Roles[0].RoleName != "a" || !*first.IsTruncated || first.Marker == "" {
		t.Fatalf("%+v", first)
	}
	if strings.Contains(first.Roles[0].AssumeRolePolicyDocument, "{") {
		t.Fatal("listed documents should be URL-encoded too")
	}
	rest := must(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{Marker: first.Marker}))
	if len(rest.Roles) != 2 || *rest.IsTruncated || rest.Marker != "" {
		t.Fatalf("%+v", rest)
	}
	team := must(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{PathPrefix: "/team/"}))
	if len(team.Roles) != 1 || team.Roles[0].RoleName != "d" {
		t.Fatalf("%+v", team)
	}
	exact := must(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{MaxItems: ptr(int32(4))}))
	if len(exact.Roles) != 4 || *exact.IsTruncated {
		t.Fatalf("an exactly full page shouldn't be truncated: %+v", exact)
	}
	if got := must(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{Marker: "4"})); len(got.Roles) != 0 {
		t.Fatalf("a marker at the end should give an empty page: %+v", got)
	}
	if got := must(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{MaxItems: ptr(int32(1000))})); len(got.Roles) != 4 {
		t.Fatal("MaxItems 1000 should be accepted")
	}
}

func TestManagedPolicyLifecycle(t *testing.T) {
	e := newEnv(t)
	p := must(e.s.CreatePolicy(e.ctx, &gen.CreatePolicyRequest{PolicyName: "Read", Path: "/app/", Description: "d", PolicyDocument: readDoc})).Policy
	if p.Arn != "arn:aws:iam::111111111111:policy/app/Read" || p.DefaultVersionId != "v1" || !*p.IsAttachable || *p.AttachmentCount != 0 || !strings.HasPrefix(p.PolicyId, "ANPA") {
		t.Fatalf("%+v", p)
	}
	v := must(e.s.GetPolicyVersion(e.ctx, &gen.GetPolicyVersionRequest{PolicyArn: p.Arn, VersionId: "v1"})).PolicyVersion
	if decode(t, v.Document) != readDoc || !*v.IsDefaultVersion {
		t.Fatalf("%+v", v)
	}
	e.role(t, "R")
	must(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: "R", PolicyArn: p.Arn}))
	must(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: "R", PolicyArn: p.Arn})) // Attaching twice is harmless.
	if got := must(e.s.GetPolicy(e.ctx, &gen.GetPolicyRequest{PolicyArn: p.Arn})).Policy; *got.AttachmentCount != 1 {
		t.Fatalf("attachment count = %d", *got.AttachmentCount)
	}
	_, err := e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: p.Arn})
	wantCode(t, err, "DeleteConflict")
	must(e.s.DetachRolePolicy(e.ctx, &gen.DetachRolePolicyRequest{RoleName: "R", PolicyArn: p.Arn}))
	must(e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: p.Arn}))
	listed := must(e.s.ListPolicies(e.ctx, &gen.ListPoliciesRequest{}))
	if len(listed.Policies) != 0 {
		t.Fatalf("%+v", listed)
	}
}

func TestListPoliciesPaths(t *testing.T) {
	e := newEnv(t)
	e.policy(t, "Root")
	must(e.s.CreatePolicy(e.ctx, &gen.CreatePolicyRequest{PolicyName: "App", Path: "/app/", PolicyDocument: readDoc}))
	got := must(e.s.ListPolicies(e.ctx, &gen.ListPoliciesRequest{PathPrefix: "/app/", Scope: "Local"}))
	if len(got.Policies) != 1 || got.Policies[0].PolicyName != "App" {
		t.Fatalf("%+v", got)
	}
}

func TestAttachmentsAndAWSManagedPolicies(t *testing.T) {
	e := newEnv(t)
	e.role(t, "R")
	p := e.policy(t, "Mine")
	for _, arn := range []string{p.Arn, awsPolicy} {
		must(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: "R", PolicyArn: arn}))
	}
	listed := must(e.s.ListAttachedRolePolicies(e.ctx, &gen.ListAttachedRolePoliciesRequest{RoleName: "R"}))
	if len(listed.AttachedPolicies) != 2 || listed.AttachedPolicies[0].PolicyName != "Mine" || listed.AttachedPolicies[1].PolicyName != "ReadOnlyAccess" {
		t.Fatalf("%+v", listed)
	}
	_, err := e.s.DeleteRole(e.ctx, &gen.DeleteRoleRequest{RoleName: "R"})
	wantCode(t, err, "DeleteConflict")
}

func TestInlineRolePolicies(t *testing.T) {
	e := newEnv(t)
	e.role(t, "R")
	must(e.s.PutRolePolicy(e.ctx, &gen.PutRolePolicyRequest{RoleName: "R", PolicyName: "b", PolicyDocument: readDoc}))
	must(e.s.PutRolePolicy(e.ctx, &gen.PutRolePolicyRequest{RoleName: "R", PolicyName: "a", PolicyDocument: readDoc}))
	replaced := strings.Replace(readDoc, "GetObject", "PutObject", 1)
	must(e.s.PutRolePolicy(e.ctx, &gen.PutRolePolicyRequest{RoleName: "R", PolicyName: "A", PolicyDocument: replaced}))
	got := must(e.s.GetRolePolicy(e.ctx, &gen.GetRolePolicyRequest{RoleName: "R", PolicyName: "a"}))
	if decode(t, got.PolicyDocument) != replaced || got.RoleName != "R" || got.PolicyName != "a" {
		t.Fatalf("a put with different case should replace the policy: %+v", got)
	}
	names := must(e.s.ListRolePolicies(e.ctx, &gen.ListRolePoliciesRequest{RoleName: "R"}))
	if strings.Join(names.PolicyNames, ",") != "a,b" {
		t.Fatalf("%+v", names)
	}
	_, err := e.s.DeleteRole(e.ctx, &gen.DeleteRoleRequest{RoleName: "R"})
	wantCode(t, err, "DeleteConflict")
	for _, name := range []string{"a", "b"} {
		must(e.s.DeleteRolePolicy(e.ctx, &gen.DeleteRolePolicyRequest{RoleName: "R", PolicyName: name}))
	}
	must(e.s.DeleteRole(e.ctx, &gen.DeleteRoleRequest{RoleName: "R"}))
}

func TestUsersAndAccessKeys(t *testing.T) {
	e := newEnv(t)
	e.policy(t, "B")
	u := must(e.s.CreateUser(e.ctx, &gen.CreateUserRequest{UserName: "alice", Path: "/dev/", PermissionsBoundary: "arn:aws:iam::111111111111:policy/B"})).User
	if u.Arn != "arn:aws:iam::111111111111:user/dev/alice" || !strings.HasPrefix(u.UserId, "AIDA") || u.PermissionsBoundary == nil {
		t.Fatalf("%+v", u)
	}
	if got := must(e.s.GetUser(e.ctx, &gen.GetUserRequest{UserName: "ALICE"})).User; got.UserId != u.UserId {
		t.Fatalf("%+v", got)
	}
	root := must(e.s.GetUser(e.ctx, &gen.GetUserRequest{})).User
	if root.Arn != "arn:aws:iam::111111111111:root" || root.UserId != "111111111111" {
		t.Fatalf("%+v", root)
	}
	e.user(t, "bob")
	if got := must(e.s.ListUsers(e.ctx, &gen.ListUsersRequest{PathPrefix: "/dev/"})); len(got.Users) != 1 || got.Users[0].UserName != "alice" {
		t.Fatalf("%+v", got)
	}

	k1 := must(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: "alice"})).AccessKey
	k2 := must(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: "alice"})).AccessKey
	if !strings.HasPrefix(k1.AccessKeyId, "AKIA") || len(k1.AccessKeyId) != 20 || len(k1.SecretAccessKey) != 40 || k1.Status != "Active" || k1.AccessKeyId == k2.AccessKeyId {
		t.Fatalf("%+v %+v", k1, k2)
	}
	_, err := e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: "alice"})
	wantCode(t, err, "LimitExceeded")
	listed := must(e.s.ListAccessKeys(e.ctx, &gen.ListAccessKeysRequest{UserName: "alice"}))
	if len(listed.AccessKeyMetadata) != 2 {
		t.Fatalf("%+v", listed)
	}

	p := e.policy(t, "P")
	must(e.s.AttachUserPolicy(e.ctx, &gen.AttachUserPolicyRequest{UserName: "alice", PolicyArn: p.Arn}))
	if got := must(e.s.ListAttachedUserPolicies(e.ctx, &gen.ListAttachedUserPoliciesRequest{UserName: "alice"})); len(got.AttachedPolicies) != 1 {
		t.Fatalf("%+v", got)
	}
	_, err = e.s.DeleteUser(e.ctx, &gen.DeleteUserRequest{UserName: "alice"})
	wantCode(t, err, "DeleteConflict")
	must(e.s.DetachUserPolicy(e.ctx, &gen.DetachUserPolicyRequest{UserName: "alice", PolicyArn: p.Arn}))
	_, err = e.s.DeleteUser(e.ctx, &gen.DeleteUserRequest{UserName: "alice"})
	wantCode(t, err, "DeleteConflict") // The access keys are still there.
	for _, k := range []*gen.AccessKey{k1, k2} {
		must(e.s.DeleteAccessKey(e.ctx, &gen.DeleteAccessKeyRequest{UserName: "alice", AccessKeyId: k.AccessKeyId}))
	}
	must(e.s.DeleteUser(e.ctx, &gen.DeleteUserRequest{UserName: "alice"}))
}

func wantInvalid(t *testing.T, name string, err error, code string) {
	t.Helper()
	var e *awserr.Error
	if !errors.As(err, &e) || e.Code() != code {
		t.Errorf("%s: err = %v, want %s", name, err, code)
	}
}

// TestRoleAndPolicyErrors covers the error cases of the role and policy operations.
func TestRoleAndPolicyErrors(t *testing.T) {
	e := newEnv(t)
	e.role(t, "R")
	p := e.policy(t, "P")
	badDoc := `{"Statement":{"Effect":"Maybe"}}`
	for name, tc := range map[string]struct {
		err  error
		code string
	}{
		"CreateRole bad name":         {second(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "has space", AssumeRolePolicyDocument: trustDoc})), "InvalidInput"},
		"CreateRole bad path":         {second(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "x", Path: "nope", AssumeRolePolicyDocument: trustDoc})), "InvalidInput"},
		"CreateRole long description": {second(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "x", Description: strings.Repeat("d", 1001), AssumeRolePolicyDocument: trustDoc})), "InvalidInput"},
		"CreateRole too many tags":    {second(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "x", Tags: make([]gen.Tag, 51), AssumeRolePolicyDocument: trustDoc})), "InvalidInput"},
		"CreateRole short session":    {second(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "x", MaxSessionDuration: ptr(int32(3599)), AssumeRolePolicyDocument: trustDoc})), "InvalidInput"},
		"CreateRole long session":     {second(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "x", MaxSessionDuration: ptr(int32(43201)), AssumeRolePolicyDocument: trustDoc})), "InvalidInput"},
		"CreateRole bad trust":        {second(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "x", AssumeRolePolicyDocument: readDoc})), "MalformedPolicyDocument"},
		"CreateRole duplicate":        {second(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "r", AssumeRolePolicyDocument: trustDoc})), "EntityAlreadyExists"},
		"GetRole missing":             {second(e.s.GetRole(e.ctx, &gen.GetRoleRequest{RoleName: "none"})), "NoSuchEntity"},
		"UpdateAssumeRolePolicy bad":  {second(e.s.UpdateAssumeRolePolicy(e.ctx, &gen.UpdateAssumeRolePolicyRequest{RoleName: "R", PolicyDocument: badDoc})), "MalformedPolicyDocument"},
		"UpdateAssumeRolePolicy none": {second(e.s.UpdateAssumeRolePolicy(e.ctx, &gen.UpdateAssumeRolePolicyRequest{RoleName: "none", PolicyDocument: trustDoc})), "NoSuchEntity"},
		"DeleteRole missing":          {second(e.s.DeleteRole(e.ctx, &gen.DeleteRoleRequest{RoleName: "none"})), "NoSuchEntity"},
		"ListRoles bad marker":        {second(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{Marker: "x"})), "InvalidInput"},
		"ListRoles marker past end":   {second(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{Marker: "2"})), "InvalidInput"},
		"ListRoles negative marker":   {second(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{Marker: "-1"})), "InvalidInput"},
		"ListRoles zero items":        {second(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{MaxItems: ptr(int32(0))})), "InvalidInput"},
		"ListRoles too many items":    {second(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{MaxItems: ptr(int32(1001))})), "InvalidInput"},
		"CreatePolicy bad name":       {second(e.s.CreatePolicy(e.ctx, &gen.CreatePolicyRequest{PolicyName: "a b", PolicyDocument: readDoc})), "InvalidInput"},
		"CreatePolicy bad path":       {second(e.s.CreatePolicy(e.ctx, &gen.CreatePolicyRequest{PolicyName: "x", Path: "x", PolicyDocument: readDoc})), "InvalidInput"},
		"CreatePolicy bad document":   {second(e.s.CreatePolicy(e.ctx, &gen.CreatePolicyRequest{PolicyName: "x", PolicyDocument: trustDoc})), "MalformedPolicyDocument"},
		"CreatePolicy duplicate":      {second(e.s.CreatePolicy(e.ctx, &gen.CreatePolicyRequest{PolicyName: "p", PolicyDocument: readDoc})), "EntityAlreadyExists"},
		"GetPolicy missing":           {second(e.s.GetPolicy(e.ctx, &gen.GetPolicyRequest{PolicyArn: "arn:aws:iam::111111111111:policy/none"})), "NoSuchEntity"},
		"GetPolicyVersion missing":    {second(e.s.GetPolicyVersion(e.ctx, &gen.GetPolicyVersionRequest{PolicyArn: "arn:aws:iam::111111111111:policy/none", VersionId: "v1"})), "NoSuchEntity"},
		"GetPolicyVersion v2":         {second(e.s.GetPolicyVersion(e.ctx, &gen.GetPolicyVersionRequest{PolicyArn: p.Arn, VersionId: "v2"})), "NoSuchEntity"},
		"ListPolicies AWS scope":      {second(e.s.ListPolicies(e.ctx, &gen.ListPoliciesRequest{Scope: "AWS"})), "NotImplemented"},
		"ListPolicies bad marker":     {second(e.s.ListPolicies(e.ctx, &gen.ListPoliciesRequest{Marker: "x"})), "InvalidInput"},
		"DeletePolicy missing":        {second(e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: "arn:aws:iam::111111111111:policy/none"})), "NoSuchEntity"},
		"AttachRolePolicy no role":    {second(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: "none", PolicyArn: p.Arn})), "NoSuchEntity"},
		"AttachRolePolicy no policy":  {second(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: "R", PolicyArn: "arn:aws:iam::111111111111:policy/none"})), "NoSuchEntity"},
		"DetachRolePolicy no role":    {second(e.s.DetachRolePolicy(e.ctx, &gen.DetachRolePolicyRequest{RoleName: "none", PolicyArn: p.Arn})), "NoSuchEntity"},
		"DetachRolePolicy not there":  {second(e.s.DetachRolePolicy(e.ctx, &gen.DetachRolePolicyRequest{RoleName: "R", PolicyArn: p.Arn})), "NoSuchEntity"},
		"ListAttachedRolePolicies":    {second(e.s.ListAttachedRolePolicies(e.ctx, &gen.ListAttachedRolePoliciesRequest{RoleName: "none"})), "NoSuchEntity"},
		"ListAttached bad items":      {second(e.s.ListAttachedRolePolicies(e.ctx, &gen.ListAttachedRolePoliciesRequest{RoleName: "R", MaxItems: ptr(int32(0))})), "InvalidInput"},
		"PutRolePolicy bad name":      {second(e.s.PutRolePolicy(e.ctx, &gen.PutRolePolicyRequest{RoleName: "R", PolicyName: "a b", PolicyDocument: readDoc})), "InvalidInput"},
		"PutRolePolicy bad document":  {second(e.s.PutRolePolicy(e.ctx, &gen.PutRolePolicyRequest{RoleName: "R", PolicyName: "x", PolicyDocument: badDoc})), "MalformedPolicyDocument"},
		"PutRolePolicy no role":       {second(e.s.PutRolePolicy(e.ctx, &gen.PutRolePolicyRequest{RoleName: "none", PolicyName: "x", PolicyDocument: readDoc})), "NoSuchEntity"},
		"GetRolePolicy no role":       {second(e.s.GetRolePolicy(e.ctx, &gen.GetRolePolicyRequest{RoleName: "none", PolicyName: "x"})), "NoSuchEntity"},
		"GetRolePolicy no policy":     {second(e.s.GetRolePolicy(e.ctx, &gen.GetRolePolicyRequest{RoleName: "R", PolicyName: "x"})), "NoSuchEntity"},
		"ListRolePolicies no role":    {second(e.s.ListRolePolicies(e.ctx, &gen.ListRolePoliciesRequest{RoleName: "none"})), "NoSuchEntity"},
		"ListRolePolicies bad marker": {second(e.s.ListRolePolicies(e.ctx, &gen.ListRolePoliciesRequest{RoleName: "R", Marker: "x"})), "InvalidInput"},
		"DeleteRolePolicy no role":    {second(e.s.DeleteRolePolicy(e.ctx, &gen.DeleteRolePolicyRequest{RoleName: "none", PolicyName: "x"})), "NoSuchEntity"},
		"DeleteRolePolicy no policy":  {second(e.s.DeleteRolePolicy(e.ctx, &gen.DeleteRolePolicyRequest{RoleName: "R", PolicyName: "x"})), "NoSuchEntity"},
	} {
		wantInvalid(t, name, tc.err, tc.code)
	}
}

// TestUserAndKeyErrors covers the error cases of the user and access key operations.
func TestUserAndKeyErrors(t *testing.T) {
	e := newEnv(t)
	e.user(t, "u")
	p := e.policy(t, "P")
	for name, tc := range map[string]struct {
		err  error
		code string
	}{
		"CreateUser bad name":         {second(e.s.CreateUser(e.ctx, &gen.CreateUserRequest{UserName: "a b"})), "InvalidInput"},
		"CreateUser bad path":         {second(e.s.CreateUser(e.ctx, &gen.CreateUserRequest{UserName: "x", Path: "x"})), "InvalidInput"},
		"CreateUser duplicate":        {second(e.s.CreateUser(e.ctx, &gen.CreateUserRequest{UserName: "U"})), "EntityAlreadyExists"},
		"GetUser missing":             {second(e.s.GetUser(e.ctx, &gen.GetUserRequest{UserName: "none"})), "NoSuchEntity"},
		"ListUsers bad marker":        {second(e.s.ListUsers(e.ctx, &gen.ListUsersRequest{Marker: "x"})), "InvalidInput"},
		"DeleteUser missing":          {second(e.s.DeleteUser(e.ctx, &gen.DeleteUserRequest{UserName: "none"})), "NoSuchEntity"},
		"AttachUserPolicy no user":    {second(e.s.AttachUserPolicy(e.ctx, &gen.AttachUserPolicyRequest{UserName: "none", PolicyArn: p.Arn})), "NoSuchEntity"},
		"AttachUserPolicy no policy":  {second(e.s.AttachUserPolicy(e.ctx, &gen.AttachUserPolicyRequest{UserName: "u", PolicyArn: "arn:aws:iam::111111111111:policy/none"})), "NoSuchEntity"},
		"DetachUserPolicy no user":    {second(e.s.DetachUserPolicy(e.ctx, &gen.DetachUserPolicyRequest{UserName: "none", PolicyArn: p.Arn})), "NoSuchEntity"},
		"DetachUserPolicy not there":  {second(e.s.DetachUserPolicy(e.ctx, &gen.DetachUserPolicyRequest{UserName: "u", PolicyArn: p.Arn})), "NoSuchEntity"},
		"ListAttachedUserPolicies":    {second(e.s.ListAttachedUserPolicies(e.ctx, &gen.ListAttachedUserPoliciesRequest{UserName: "none"})), "NoSuchEntity"},
		"ListAttachedUser bad marker": {second(e.s.ListAttachedUserPolicies(e.ctx, &gen.ListAttachedUserPoliciesRequest{UserName: "u", Marker: "x"})), "InvalidInput"},
		"CreateAccessKey no name":     {second(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{})), "InvalidInput"},
		"CreateAccessKey no user":     {second(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: "none"})), "NoSuchEntity"},
		"ListAccessKeys no user":      {second(e.s.ListAccessKeys(e.ctx, &gen.ListAccessKeysRequest{UserName: "none"})), "NoSuchEntity"},
		"ListAccessKeys bad marker":   {second(e.s.ListAccessKeys(e.ctx, &gen.ListAccessKeysRequest{UserName: "u", Marker: "x"})), "InvalidInput"},
		"DeleteAccessKey no user":     {second(e.s.DeleteAccessKey(e.ctx, &gen.DeleteAccessKeyRequest{UserName: "none", AccessKeyId: "AKIA"})), "NoSuchEntity"},
		"DeleteAccessKey no key":      {second(e.s.DeleteAccessKey(e.ctx, &gen.DeleteAccessKeyRequest{UserName: "u", AccessKeyId: "AKIANONE"})), "NoSuchEntity"},
	} {
		wantInvalid(t, name, tc.err, tc.code)
	}
}

func second[T any](_ T, err error) error { return err }

func execAll(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, q := range statements {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func fail(event, table string) string {
	return "CREATE TRIGGER f_" + strings.ToLower(event) + "_" + table + " BEFORE " + event + " ON " + table + " BEGIN SELECT RAISE(ABORT, 'injected'); END"
}

// TestDatabaseFailuresAreNeverSwallowed injects a failure into each query, and checks that it
// reaches the caller as an internal error rather than being hidden or misreported.
func TestDatabaseFailuresAreNeverSwallowed(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*testing.T, *env)
		inject  []string
		call    func(*env) error
	}{
		"read role": {nil, []string{"DROP TABLE roles"}, func(e *env) error { return second(e.s.GetRole(e.ctx, &gen.GetRoleRequest{RoleName: "R"})) }},
		"save role": {func(t *testing.T, e *env) { e.role(t, "R") }, []string{fail("UPDATE", "roles")}, func(e *env) error {
			return second(e.s.UpdateAssumeRolePolicy(e.ctx, &gen.UpdateAssumeRolePolicyRequest{RoleName: "R", PolicyDocument: trustDoc}))
		}},
		"insert role": {nil, []string{fail("INSERT", "roles")}, func(e *env) error {
			return second(e.s.CreateRole(e.ctx, &gen.CreateRoleRequest{RoleName: "R", AssumeRolePolicyDocument: trustDoc}))
		}},
		"list roles":  {nil, []string{"DROP TABLE roles"}, func(e *env) error { return second(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{})) }},
		"count usage": {func(t *testing.T, e *env) { e.role(t, "R") }, []string{"DROP TABLE inline_policies"}, func(e *env) error { return second(e.s.DeleteRole(e.ctx, &gen.DeleteRoleRequest{RoleName: "R"})) }},
		"delete role": {func(t *testing.T, e *env) { e.role(t, "R") }, []string{fail("DELETE", "roles")}, func(e *env) error { return second(e.s.DeleteRole(e.ctx, &gen.DeleteRoleRequest{RoleName: "R"})) }},
		"read policy": {nil, []string{"DROP TABLE policies"}, func(e *env) error {
			return second(e.s.GetPolicy(e.ctx, &gen.GetPolicyRequest{PolicyArn: "arn:aws:iam::111111111111:policy/P"}))
		}},
		"count attached": {func(t *testing.T, e *env) { e.policy(t, "P") }, []string{"DROP TABLE attachments"}, func(e *env) error {
			return second(e.s.GetPolicy(e.ctx, &gen.GetPolicyRequest{PolicyArn: "arn:aws:iam::111111111111:policy/P"}))
		}},
		"insert policy": {nil, []string{fail("INSERT", "policies")}, func(e *env) error {
			return second(e.s.CreatePolicy(e.ctx, &gen.CreatePolicyRequest{PolicyName: "P", PolicyDocument: readDoc}))
		}},
		"list policies": {nil, []string{"DROP TABLE policies"}, func(e *env) error { return second(e.s.ListPolicies(e.ctx, &gen.ListPoliciesRequest{})) }},
		"delete policy": {func(t *testing.T, e *env) { e.policy(t, "P") }, []string{fail("DELETE", "policies")}, func(e *env) error {
			return second(e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: "arn:aws:iam::111111111111:policy/P"}))
		}},
		"attach": {func(t *testing.T, e *env) { e.role(t, "R") }, []string{fail("INSERT", "attachments")}, func(e *env) error {
			return second(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: "R", PolicyArn: awsPolicy}))
		}},
		"detach": {func(t *testing.T, e *env) {
			e.role(t, "R")
			must(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: "R", PolicyArn: awsPolicy}))
		}, []string{fail("DELETE", "attachments")}, func(e *env) error {
			return second(e.s.DetachRolePolicy(e.ctx, &gen.DetachRolePolicyRequest{RoleName: "R", PolicyArn: awsPolicy}))
		}},
		"list attached": {func(t *testing.T, e *env) { e.role(t, "R") }, []string{"DROP TABLE attachments"}, func(e *env) error {
			return second(e.s.ListAttachedRolePolicies(e.ctx, &gen.ListAttachedRolePoliciesRequest{RoleName: "R"}))
		}},
		"put inline": {func(t *testing.T, e *env) { e.role(t, "R") }, []string{fail("INSERT", "inline_policies")}, func(e *env) error {
			return second(e.s.PutRolePolicy(e.ctx, &gen.PutRolePolicyRequest{RoleName: "R", PolicyName: "p", PolicyDocument: readDoc}))
		}},
		"get inline": {func(t *testing.T, e *env) { e.role(t, "R") }, []string{"DROP TABLE inline_policies"}, func(e *env) error {
			return second(e.s.GetRolePolicy(e.ctx, &gen.GetRolePolicyRequest{RoleName: "R", PolicyName: "p"}))
		}},
		"list inline": {func(t *testing.T, e *env) { e.role(t, "R") }, []string{"DROP TABLE inline_policies"}, func(e *env) error {
			return second(e.s.ListRolePolicies(e.ctx, &gen.ListRolePoliciesRequest{RoleName: "R"}))
		}},
		"delete inline": {func(t *testing.T, e *env) {
			e.role(t, "R")
			must(e.s.PutRolePolicy(e.ctx, &gen.PutRolePolicyRequest{RoleName: "R", PolicyName: "p", PolicyDocument: readDoc}))
		}, []string{fail("DELETE", "inline_policies")}, func(e *env) error {
			return second(e.s.DeleteRolePolicy(e.ctx, &gen.DeleteRolePolicyRequest{RoleName: "R", PolicyName: "p"}))
		}},
		"read user":   {nil, []string{"DROP TABLE users"}, func(e *env) error { return second(e.s.GetUser(e.ctx, &gen.GetUserRequest{UserName: "u"})) }},
		"insert user": {nil, []string{fail("INSERT", "users")}, func(e *env) error { return second(e.s.CreateUser(e.ctx, &gen.CreateUserRequest{UserName: "u"})) }},
		"list users":  {nil, []string{"DROP TABLE users"}, func(e *env) error { return second(e.s.ListUsers(e.ctx, &gen.ListUsersRequest{})) }},
		"count keys": {func(t *testing.T, e *env) { e.user(t, "u") }, []string{"DROP TABLE access_keys"}, func(e *env) error {
			return second(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: "u"}))
		}},
		"insert key": {func(t *testing.T, e *env) { e.user(t, "u") }, []string{fail("INSERT", "access_keys")}, func(e *env) error {
			return second(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: "u"}))
		}},
		"list keys": {func(t *testing.T, e *env) { e.user(t, "u") }, []string{"DROP TABLE access_keys"}, func(e *env) error {
			return second(e.s.ListAccessKeys(e.ctx, &gen.ListAccessKeysRequest{UserName: "u"}))
		}},
		"delete key": {func(t *testing.T, e *env) {
			e.user(t, "u")
			must(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: "u"}))
		}, []string{fail("DELETE", "access_keys")}, func(e *env) error {
			keys := must(e.s.ListAccessKeys(e.ctx, &gen.ListAccessKeysRequest{UserName: "u"})).AccessKeyMetadata
			return second(e.s.DeleteAccessKey(e.ctx, &gen.DeleteAccessKeyRequest{UserName: "u", AccessKeyId: keys[0].AccessKeyId}))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if tc.prepare != nil {
				tc.prepare(t, e)
			}
			execAll(t, e.s.db, tc.inject...)
			err := tc.call(e)
			var ae *awserr.Error
			if err == nil || errors.As(err, &ae) {
				t.Fatalf("want an internal error, got %v", err)
			}
		})
	}
}

func TestServeHTTPAnswersInXML(t *testing.T) {
	e := newEnv(t)
	e.role(t, "R")
	r := httptest.NewRequest("POST", "/", strings.NewReader("Action=GetRole&Version=2010-05-08&RoleName=R")).WithContext(e.ctx)
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	var got struct {
		Result gen.GetRoleResponse `xml:"GetRoleResult"`
	}
	if err := xml.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || got.Result.Role.RoleName != "R" {
		t.Fatalf("%d %s, %v", w.Code, w.Body, err)
	}
}

func TestDescriptorHealthStopAndStart(t *testing.T) {
	e := newEnv(t)
	d := e.s.Descriptor()
	if d.Name != "iam" || d.Operations["CreateRole"] != kernel.LevelPartial || d.Operations["AcceptDelegationRequest"] != kernel.LevelNone || len(d.Operations) != 180 {
		t.Fatalf("%s %d", d.Name, len(d.Operations))
	}
	if err := e.s.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := e.s.AcceptDelegationRequest(e.ctx, &gen.AcceptDelegationRequestRequest{})
	var ae *awserr.Error
	if !errors.As(err, &ae) || ae.Status != http.StatusNotImplemented {
		t.Fatalf("err = %v", err)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New().Start(context.Background(), kernel.Kernel{Store: store.New(filepath.Join(file, "x"), store.Normal)}); err == nil {
		t.Fatal("expected an error for an unusable directory")
	}
	m := store.New(t.TempDir(), store.Normal)
	defer m.Close()
	db := must(m.Open("iam"))
	execAll(t, db, "PRAGMA user_version = "+strconv.Itoa(len(migrations)+1))
	if err := New().Start(context.Background(), kernel.Kernel{Store: m}); err == nil {
		t.Fatal("expected an error for newer data")
	}
}

func TestMigrationsAreAppendOnly(t *testing.T) {
	lock := must(os.ReadFile("testdata/migrations.sum"))
	if err := store.CheckMigrationLock(string(lock), migrations); err != nil {
		t.Fatal(err)
	}
}

// TestLimitsAreInclusive checks each limit at exactly its boundary. Mutation testing showed
// the tests just outside the limits didn't catch a boundary being off by one.
func TestLimitsAreInclusive(t *testing.T) {
	e := newEnv(t)
	fifty := make([]gen.Tag, 50)
	for i := range fifty {
		fifty[i] = gen.Tag{Key: "k" + strconv.Itoa(i)}
	}
	for name, in := range map[string]*gen.CreateRoleRequest{
		"shortest session": {RoleName: "a1", MaxSessionDuration: ptr(int32(3600)), AssumeRolePolicyDocument: trustDoc},
		"longest session":  {RoleName: "a2", MaxSessionDuration: ptr(int32(43200)), AssumeRolePolicyDocument: trustDoc},
		"description":      {RoleName: "a3", Description: strings.Repeat("d", 1000), AssumeRolePolicyDocument: trustDoc},
		"tags":             {RoleName: "a4", Tags: fifty, AssumeRolePolicyDocument: trustDoc},
	} {
		if _, err := e.s.CreateRole(e.ctx, in); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := must(e.s.ListRoles(e.ctx, &gen.ListRolesRequest{Marker: "0", MaxItems: ptr(int32(1))})); len(got.Roles) != 1 || !*got.IsTruncated {
		t.Fatalf("marker 0 and MaxItems 1 should be accepted: %+v", got)
	}
}
