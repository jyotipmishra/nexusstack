package iam

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

func TestInlineUserPolicies(t *testing.T) {
	e := newEnv(t)
	e.user(t, "ana")
	for _, name := range []string{"read", "audit"} {
		must(e.s.PutUserPolicy(e.ctx, &gen.PutUserPolicyRequest{UserName: "ana", PolicyName: name, PolicyDocument: readDoc}))
	}
	got := must(e.s.GetUserPolicy(e.ctx, &gen.GetUserPolicyRequest{UserName: "ana", PolicyName: "read"}))
	if got.UserName != "ana" || got.PolicyName != "read" || decode(t, got.PolicyDocument) != readDoc {
		t.Fatalf("%+v", got)
	}
	if list := must(e.s.ListUserPolicies(e.ctx, &gen.ListUserPoliciesRequest{UserName: "ana"})); strings.Join(list.PolicyNames, ",") != "audit,read" || *list.IsTruncated {
		t.Fatalf("%+v", list)
	}
	// A user with inline policies can't be deleted until they're gone.
	wantCode(t, second(e.s.DeleteUser(e.ctx, &gen.DeleteUserRequest{UserName: "ana"})), "DeleteConflict")
	for _, name := range []string{"read", "audit"} {
		must(e.s.DeleteUserPolicy(e.ctx, &gen.DeleteUserPolicyRequest{UserName: "ana", PolicyName: name}))
	}
	wantCode(t, second(e.s.DeleteUserPolicy(e.ctx, &gen.DeleteUserPolicyRequest{UserName: "ana", PolicyName: "read"})), "NoSuchEntity")
	wantCode(t, second(e.s.GetUserPolicy(e.ctx, &gen.GetUserPolicyRequest{UserName: "ana", PolicyName: "read"})), "NoSuchEntity")
	for _, err := range []error{
		second(e.s.PutUserPolicy(e.ctx, &gen.PutUserPolicyRequest{UserName: "missing", PolicyName: "p", PolicyDocument: readDoc})),
		second(e.s.GetUserPolicy(e.ctx, &gen.GetUserPolicyRequest{UserName: "missing", PolicyName: "p"})),
		second(e.s.ListUserPolicies(e.ctx, &gen.ListUserPoliciesRequest{UserName: "missing"})),
		second(e.s.DeleteUserPolicy(e.ctx, &gen.DeleteUserPolicyRequest{UserName: "missing", PolicyName: "p"})),
	} {
		wantCode(t, err, "NoSuchEntity")
	}
	wantCode(t, second(e.s.PutUserPolicy(e.ctx, &gen.PutUserPolicyRequest{UserName: "ana", PolicyName: "bad name", PolicyDocument: readDoc})), "InvalidInput")
	wantCode(t, second(e.s.PutUserPolicy(e.ctx, &gen.PutUserPolicyRequest{UserName: "ana", PolicyName: "p", PolicyDocument: "{}"})), "MalformedPolicyDocument")
	wantCode(t, second(e.s.ListUserPolicies(e.ctx, &gen.ListUserPoliciesRequest{UserName: "ana", Marker: "x"})), "InvalidInput")
}

func TestUpdateRole(t *testing.T) {
	e := newEnv(t)
	e.role(t, "app")
	must(e.s.UpdateRole(e.ctx, &gen.UpdateRoleRequest{RoleName: "app", Description: "runs the app", MaxSessionDuration: ptr(int32(7200))}))
	// Fields left out keep their values.
	must(e.s.UpdateRole(e.ctx, &gen.UpdateRoleRequest{RoleName: "app"}))
	r := must(e.s.GetRole(e.ctx, &gen.GetRoleRequest{RoleName: "app"})).Role
	if r.Description != "runs the app" || *r.MaxSessionDuration != 7200 {
		t.Fatalf("%+v", r)
	}
	out := must(e.s.UpdateRoleDescription(e.ctx, &gen.UpdateRoleDescriptionRequest{RoleName: "app", Description: "new"}))
	if out.Role.Description != "new" || *out.Role.MaxSessionDuration != 7200 {
		t.Fatalf("%+v", out.Role)
	}
	for _, err := range []error{
		second(e.s.UpdateRole(e.ctx, &gen.UpdateRoleRequest{RoleName: "app", Description: strings.Repeat("d", 1001)})),
		second(e.s.UpdateRole(e.ctx, &gen.UpdateRoleRequest{RoleName: "app", MaxSessionDuration: ptr(int32(3599))})),
		second(e.s.UpdateRole(e.ctx, &gen.UpdateRoleRequest{RoleName: "app", MaxSessionDuration: ptr(int32(43201))})),
		second(e.s.UpdateRoleDescription(e.ctx, &gen.UpdateRoleDescriptionRequest{RoleName: "app", Description: strings.Repeat("d", 1001)})),
	} {
		wantCode(t, err, "InvalidInput")
	}
	wantCode(t, second(e.s.UpdateRole(e.ctx, &gen.UpdateRoleRequest{RoleName: "missing"})), "NoSuchEntity")
	wantCode(t, second(e.s.UpdateRoleDescription(e.ctx, &gen.UpdateRoleDescriptionRequest{RoleName: "missing"})), "NoSuchEntity")
	execAll(t, e.s.db, fail("UPDATE", "roles"))
	wantInternal(t, second(e.s.UpdateRole(e.ctx, &gen.UpdateRoleRequest{RoleName: "app"})))
	wantInternal(t, second(e.s.UpdateRoleDescription(e.ctx, &gen.UpdateRoleDescriptionRequest{RoleName: "app"})))
}

func TestUpdateUser(t *testing.T) {
	e := newEnv(t)
	e.user(t, "ana")
	must(e.s.AttachUserPolicy(e.ctx, &gen.AttachUserPolicyRequest{UserName: "ana", PolicyArn: awsPolicy}))
	must(e.s.PutUserPolicy(e.ctx, &gen.PutUserPolicyRequest{UserName: "ana", PolicyName: "read", PolicyDocument: readDoc}))
	key := must(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: "ana"})).AccessKey
	// Renaming moves the user's policies and keys with it, and the ARN follows the path.
	must(e.s.UpdateUser(e.ctx, &gen.UpdateUserRequest{UserName: "ana", NewUserName: "ana.lopez", NewPath: "/staff/"}))
	u := must(e.s.GetUser(e.ctx, &gen.GetUserRequest{UserName: "ana.lopez"})).User
	if u.UserName != "ana.lopez" || u.Path != "/staff/" || u.Arn != "arn:aws:iam::111111111111:user/staff/ana.lopez" {
		t.Fatalf("%+v", u)
	}
	wantCode(t, second(e.s.GetUser(e.ctx, &gen.GetUserRequest{UserName: "ana"})), "NoSuchEntity")
	if got := must(e.s.ListAttachedUserPolicies(e.ctx, &gen.ListAttachedUserPoliciesRequest{UserName: "ana.lopez"})); len(got.AttachedPolicies) != 1 {
		t.Fatalf("%+v", got)
	}
	must(e.s.GetUserPolicy(e.ctx, &gen.GetUserPolicyRequest{UserName: "ana.lopez", PolicyName: "read"}))
	keys := must(e.s.ListAccessKeys(e.ctx, &gen.ListAccessKeysRequest{UserName: "ana.lopez"})).AccessKeyMetadata
	if len(keys) != 1 || keys[0].AccessKeyId != key.AccessKeyId || keys[0].UserName != "ana.lopez" {
		t.Fatalf("%+v", keys)
	}
	// Only the path can change, too.
	must(e.s.UpdateUser(e.ctx, &gen.UpdateUserRequest{UserName: "ana.lopez", NewPath: "/"}))
	if u := must(e.s.GetUser(e.ctx, &gen.GetUserRequest{UserName: "ana.lopez"})).User; u.Arn != "arn:aws:iam::111111111111:user/ana.lopez" {
		t.Fatalf("%+v", u)
	}

	e.user(t, "bo")
	wantCode(t, second(e.s.UpdateUser(e.ctx, &gen.UpdateUserRequest{UserName: "bo", NewUserName: "ana.lopez"})), "EntityAlreadyExists")
	wantCode(t, second(e.s.UpdateUser(e.ctx, &gen.UpdateUserRequest{UserName: "bo", NewUserName: "bad name"})), "InvalidInput")
	wantCode(t, second(e.s.UpdateUser(e.ctx, &gen.UpdateUserRequest{UserName: "bo", NewPath: "nope"})), "InvalidInput")
	wantCode(t, second(e.s.UpdateUser(e.ctx, &gen.UpdateUserRequest{UserName: "missing", NewPath: "/"})), "NoSuchEntity")
	// Row triggers only fire for rows that change, so bo needs a key for this one to.
	must(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: "bo"}))
	execAll(t, e.s.db, fail("UPDATE", "access_keys"))
	wantInternal(t, second(e.s.UpdateUser(e.ctx, &gen.UpdateUserRequest{UserName: "bo", NewUserName: "bob"})))
}

func TestTags(t *testing.T) {
	e := newEnv(t)
	e.role(t, "app")
	e.user(t, "ana")
	arn := e.policy(t, "read").Arn
	type target struct {
		name  string
		tag   func([]gen.Tag) error
		untag func([]string) error
		list  func(marker string, max *int32) (*gen.ListRoleTagsResponse, error)
	}
	targets := []target{
		{"role", func(tags []gen.Tag) error {
			return second(e.s.TagRole(e.ctx, &gen.TagRoleRequest{RoleName: "app", Tags: tags}))
		},
			func(keys []string) error {
				return second(e.s.UntagRole(e.ctx, &gen.UntagRoleRequest{RoleName: "app", TagKeys: keys}))
			},
			func(marker string, max *int32) (*gen.ListRoleTagsResponse, error) {
				return e.s.ListRoleTags(e.ctx, &gen.ListRoleTagsRequest{RoleName: "app", Marker: marker, MaxItems: max})
			}},
		{"user", func(tags []gen.Tag) error {
			return second(e.s.TagUser(e.ctx, &gen.TagUserRequest{UserName: "ana", Tags: tags}))
		},
			func(keys []string) error {
				return second(e.s.UntagUser(e.ctx, &gen.UntagUserRequest{UserName: "ana", TagKeys: keys}))
			},
			func(marker string, max *int32) (*gen.ListRoleTagsResponse, error) {
				out, err := e.s.ListUserTags(e.ctx, &gen.ListUserTagsRequest{UserName: "ana", Marker: marker, MaxItems: max})
				if err != nil {
					return nil, err
				}
				return &gen.ListRoleTagsResponse{Tags: out.Tags, Marker: out.Marker, IsTruncated: out.IsTruncated}, nil
			}},
		{"policy", func(tags []gen.Tag) error {
			return second(e.s.TagPolicy(e.ctx, &gen.TagPolicyRequest{PolicyArn: arn, Tags: tags}))
		},
			func(keys []string) error {
				return second(e.s.UntagPolicy(e.ctx, &gen.UntagPolicyRequest{PolicyArn: arn, TagKeys: keys}))
			},
			func(marker string, max *int32) (*gen.ListRoleTagsResponse, error) {
				out, err := e.s.ListPolicyTags(e.ctx, &gen.ListPolicyTagsRequest{PolicyArn: arn, Marker: marker, MaxItems: max})
				if err != nil {
					return nil, err
				}
				return &gen.ListRoleTagsResponse{Tags: out.Tags, Marker: out.Marker, IsTruncated: out.IsTruncated}, nil
			}},
	}
	for _, tg := range targets {
		t.Run(tg.name, func(t *testing.T) {
			if err := tg.tag([]gen.Tag{{Key: "team", Value: "a"}, {Key: "env", Value: "dev"}}); err != nil {
				t.Fatal(err)
			}
			// Tagging a key again replaces its value.
			if err := tg.tag([]gen.Tag{{Key: "team", Value: "b"}}); err != nil {
				t.Fatal(err)
			}
			got := must(tg.list("", nil))
			if len(got.Tags) != 2 || got.Tags[0] != (gen.Tag{Key: "team", Value: "b"}) || *got.IsTruncated {
				t.Fatalf("%+v", got)
			}
			first := must(tg.list("", ptr(int32(1))))
			if len(first.Tags) != 1 || !*first.IsTruncated {
				t.Fatalf("%+v", first)
			}
			if rest := must(tg.list(first.Marker, nil)); len(rest.Tags) != 1 || rest.Tags[0].Key != "env" {
				t.Fatalf("%+v", rest)
			}
			if err := tg.untag([]string{"team", "absent"}); err != nil {
				t.Fatal(err)
			}
			if got := must(tg.list("", nil)); len(got.Tags) != 1 || got.Tags[0].Key != "env" {
				t.Fatalf("%+v", got)
			}
			// Keys are checked, and a resource can have 50 tags.
			for _, bad := range []gen.Tag{{Key: ""}, {Key: strings.Repeat("k", 129)}, {Key: "k", Value: strings.Repeat("v", 257)}, {Key: "AWS:x"}} {
				wantCode(t, tg.tag([]gen.Tag{bad}), "InvalidInput")
			}
			var many []gen.Tag
			for i := range 49 {
				many = append(many, gen.Tag{Key: "k" + strconv.Itoa(i)})
			}
			if err := tg.tag(many); err != nil {
				t.Fatal(err)
			}
			wantCode(t, tg.tag([]gen.Tag{{Key: "one-more"}}), "LimitExceeded")
			_, err := tg.list("bad", nil)
			wantCode(t, err, "InvalidInput")
		})
	}
	// Tags are checked when a resource is created, too.
	wantCode(t, second(e.s.CreateUser(e.ctx, &gen.CreateUserRequest{UserName: "bo", Tags: []gen.Tag{{Key: "aws:reserved"}}})), "InvalidInput")

	missing := "arn:aws:iam::111111111111:policy/missing"
	for _, err := range []error{
		second(e.s.TagRole(e.ctx, &gen.TagRoleRequest{RoleName: "missing"})),
		second(e.s.UntagRole(e.ctx, &gen.UntagRoleRequest{RoleName: "missing"})),
		second(e.s.ListRoleTags(e.ctx, &gen.ListRoleTagsRequest{RoleName: "missing"})),
		second(e.s.TagUser(e.ctx, &gen.TagUserRequest{UserName: "missing"})),
		second(e.s.UntagUser(e.ctx, &gen.UntagUserRequest{UserName: "missing"})),
		second(e.s.ListUserTags(e.ctx, &gen.ListUserTagsRequest{UserName: "missing"})),
		second(e.s.TagPolicy(e.ctx, &gen.TagPolicyRequest{PolicyArn: missing})),
		second(e.s.UntagPolicy(e.ctx, &gen.UntagPolicyRequest{PolicyArn: missing})),
		second(e.s.ListPolicyTags(e.ctx, &gen.ListPolicyTagsRequest{PolicyArn: missing})),
	} {
		wantCode(t, err, "NoSuchEntity")
	}

	// Saves that fail are internal errors.
	execAll(t, e.s.db, fail("UPDATE", "roles"), fail("UPDATE", "users"), fail("UPDATE", "policies"))
	// Each already has 50 tags, so this replaces a value rather than adding one.
	tag := []gen.Tag{{Key: "env", Value: "prod"}}
	for _, err := range []error{
		second(e.s.TagRole(e.ctx, &gen.TagRoleRequest{RoleName: "app", Tags: tag})),
		second(e.s.UntagRole(e.ctx, &gen.UntagRoleRequest{RoleName: "app"})),
		second(e.s.TagUser(e.ctx, &gen.TagUserRequest{UserName: "ana", Tags: tag})),
		second(e.s.UntagUser(e.ctx, &gen.UntagUserRequest{UserName: "ana"})),
		second(e.s.TagPolicy(e.ctx, &gen.TagPolicyRequest{PolicyArn: arn, Tags: tag})),
		second(e.s.UntagPolicy(e.ctx, &gen.UntagPolicyRequest{PolicyArn: arn})),
	} {
		wantInternal(t, err)
	}
}

func TestAccessKeyStatusAndLastUse(t *testing.T) {
	e := newEnv(t)
	e.user(t, "ana")
	e.user(t, "bo")
	key := must(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: "ana"})).AccessKey.AccessKeyId
	must(e.s.UpdateAccessKey(e.ctx, &gen.UpdateAccessKeyRequest{UserName: "ana", AccessKeyId: key, Status: "Inactive"}))
	if keys := must(e.s.ListAccessKeys(e.ctx, &gen.ListAccessKeysRequest{UserName: "ana"})).AccessKeyMetadata; keys[0].Status != "Inactive" {
		t.Fatalf("%+v", keys)
	}
	// Without a user name, the key is found in the account.
	must(e.s.UpdateAccessKey(e.ctx, &gen.UpdateAccessKeyRequest{AccessKeyId: key, Status: "Active"}))
	used := must(e.s.GetAccessKeyLastUsed(e.ctx, &gen.GetAccessKeyLastUsedRequest{AccessKeyId: key}))
	if used.UserName != "ana" || used.AccessKeyLastUsed.Region != "N/A" || used.AccessKeyLastUsed.ServiceName != "N/A" || used.AccessKeyLastUsed.LastUsedDate != nil {
		t.Fatalf("%+v", used)
	}
	wantCode(t, second(e.s.UpdateAccessKey(e.ctx, &gen.UpdateAccessKeyRequest{UserName: "ana", AccessKeyId: key, Status: "Paused"})), "InvalidInput")
	wantCode(t, second(e.s.UpdateAccessKey(e.ctx, &gen.UpdateAccessKeyRequest{UserName: "missing", AccessKeyId: key, Status: "Active"})), "NoSuchEntity")
	// A key belongs to one user, and other accounts can't see it.
	wantCode(t, second(e.s.UpdateAccessKey(e.ctx, &gen.UpdateAccessKeyRequest{UserName: "bo", AccessKeyId: key, Status: "Active"})), "NoSuchEntity")
	other := &env{s: e.s, ctx: as("222222222222")}
	wantCode(t, second(other.s.GetAccessKeyLastUsed(other.ctx, &gen.GetAccessKeyLastUsedRequest{AccessKeyId: key})), "NoSuchEntity")
	execAll(t, e.s.db, fail("UPDATE", "access_keys"))
	wantInternal(t, second(e.s.UpdateAccessKey(e.ctx, &gen.UpdateAccessKeyRequest{AccessKeyId: key, Status: "Active"})))
	execAll(t, e.s.db, "DROP TABLE access_keys")
	wantInternal(t, second(e.s.GetAccessKeyLastUsed(e.ctx, &gen.GetAccessKeyLastUsedRequest{AccessKeyId: key})))
}

// wantInternal checks for an error that isn't an AWS one: a failure inside NexusStack.
func wantInternal(t *testing.T, err error) {
	t.Helper()
	var e *awserr.Error
	if err == nil || errors.As(err, &e) {
		t.Fatalf("err = %v, want an internal error", err)
	}
}
