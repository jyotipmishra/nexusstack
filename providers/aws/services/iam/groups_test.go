package iam

import (
	"strconv"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

func (e *env) group(t *testing.T, name string) *gen.Group {
	t.Helper()
	return must(e.s.CreateGroup(e.ctx, &gen.CreateGroupRequest{GroupName: name})).Group
}

func (e *env) join(t *testing.T, group, user string) {
	t.Helper()
	must(e.s.AddUserToGroup(e.ctx, &gen.AddUserToGroupRequest{GroupName: group, UserName: user}))
}

func groupNames(groups []gen.Group) string {
	var names []string
	for _, g := range groups {
		names = append(names, g.GroupName)
	}
	return strings.Join(names, ",")
}

func TestGroupLifecycle(t *testing.T) {
	e := newEnv(t)
	g := must(e.s.CreateGroup(e.ctx, &gen.CreateGroupRequest{GroupName: "Admins", Path: "/ops/"})).Group
	if g.Arn != "arn:aws:iam::111111111111:group/ops/Admins" || !strings.HasPrefix(g.GroupId, "AGPA") || len(g.GroupId) != 21 || !g.CreateDate.Equal(start) {
		t.Fatalf("%+v", g)
	}
	e.group(t, "devs")
	for _, u := range []string{"ana", "bo", "cy"} {
		e.user(t, u)
		e.join(t, "admins", u) // Names match without regard to case.
	}
	e.join(t, "Admins", "ana") // Joining again changes nothing.
	got := must(e.s.GetGroup(e.ctx, &gen.GetGroupRequest{GroupName: "Admins", MaxItems: ptr(int32(2))}))
	if got.Group.GroupId != g.GroupId || len(got.Users) != 2 || got.Users[0].UserName != "ana" || !*got.IsTruncated {
		t.Fatalf("%+v", got)
	}
	if rest := must(e.s.GetGroup(e.ctx, &gen.GetGroupRequest{GroupName: "Admins", Marker: got.Marker})); len(rest.Users) != 1 || rest.Users[0].UserName != "cy" {
		t.Fatalf("%+v", rest)
	}
	if all := must(e.s.ListGroups(e.ctx, &gen.ListGroupsRequest{})); groupNames(all.Groups) != "Admins,devs" {
		t.Fatalf("%+v", all.Groups)
	}
	if ops := must(e.s.ListGroups(e.ctx, &gen.ListGroupsRequest{PathPrefix: "/ops/"})); groupNames(ops.Groups) != "Admins" {
		t.Fatalf("%+v", ops.Groups)
	}

	// Renaming carries the group's members and policies with it.
	must(e.s.AttachGroupPolicy(e.ctx, &gen.AttachGroupPolicyRequest{GroupName: "Admins", PolicyArn: awsPolicy}))
	must(e.s.PutGroupPolicy(e.ctx, &gen.PutGroupPolicyRequest{GroupName: "Admins", PolicyName: "inline", PolicyDocument: readDoc}))
	must(e.s.UpdateGroup(e.ctx, &gen.UpdateGroupRequest{GroupName: "Admins", NewGroupName: "platform", NewPath: "/"}))
	renamed := must(e.s.GetGroup(e.ctx, &gen.GetGroupRequest{GroupName: "platform"}))
	if renamed.Group.Arn != "arn:aws:iam::111111111111:group/platform" || len(renamed.Users) != 3 {
		t.Fatalf("%+v", renamed)
	}
	if got := must(e.s.ListAttachedGroupPolicies(e.ctx, &gen.ListAttachedGroupPoliciesRequest{GroupName: "platform"})); len(got.AttachedPolicies) != 1 {
		t.Fatalf("%+v", got)
	}
	if got := must(e.s.GetGroupPolicy(e.ctx, &gen.GetGroupPolicyRequest{GroupName: "platform", PolicyName: "inline"})); decode(t, got.PolicyDocument) != readDoc {
		t.Fatalf("%+v", got)
	}
	must(e.s.UpdateGroup(e.ctx, &gen.UpdateGroupRequest{GroupName: "platform", NewPath: "/team/"}))
	wantCode(t, second(e.s.GetGroup(e.ctx, &gen.GetGroupRequest{GroupName: "Admins"})), "NoSuchEntity")

	// A group with members or policies can't be deleted.
	wantCode(t, second(e.s.DeleteGroup(e.ctx, &gen.DeleteGroupRequest{GroupName: "platform"})), "DeleteConflict")
	for _, u := range []string{"ana", "bo", "cy"} {
		must(e.s.RemoveUserFromGroup(e.ctx, &gen.RemoveUserFromGroupRequest{GroupName: "platform", UserName: u}))
	}
	must(e.s.DetachGroupPolicy(e.ctx, &gen.DetachGroupPolicyRequest{GroupName: "platform", PolicyArn: awsPolicy}))
	if names := must(e.s.ListGroupPolicies(e.ctx, &gen.ListGroupPoliciesRequest{GroupName: "platform"})); len(names.PolicyNames) != 1 {
		t.Fatalf("%+v", names)
	}
	must(e.s.DeleteGroupPolicy(e.ctx, &gen.DeleteGroupPolicyRequest{GroupName: "platform", PolicyName: "inline"}))
	must(e.s.DeleteGroup(e.ctx, &gen.DeleteGroupRequest{GroupName: "platform"}))
	wantCode(t, second(e.s.GetGroup(e.ctx, &gen.GetGroupRequest{GroupName: "platform"})), "NoSuchEntity")
}

func TestGroupMembership(t *testing.T) {
	e := newEnv(t)
	e.user(t, "ana")
	for i := range 10 {
		e.group(t, "g"+strconv.Itoa(i))
		e.join(t, "g"+strconv.Itoa(i), "ana")
	}
	e.group(t, "extra")
	// A user can be in 10 groups. Rejoining one at the limit is still allowed.
	wantCode(t, second(e.s.AddUserToGroup(e.ctx, &gen.AddUserToGroupRequest{GroupName: "extra", UserName: "ana"})), "LimitExceeded")
	e.join(t, "g0", "ana")
	mine := must(e.s.ListGroupsForUser(e.ctx, &gen.ListGroupsForUserRequest{UserName: "ana", MaxItems: ptr(int32(3))}))
	if groupNames(mine.Groups) != "g0,g1,g2" || !*mine.IsTruncated {
		t.Fatalf("%+v", mine)
	}
	// A user in groups can't be deleted, and a renamed user stays a member.
	wantCode(t, second(e.s.DeleteUser(e.ctx, &gen.DeleteUserRequest{UserName: "ana"})), "DeleteConflict")
	must(e.s.UpdateUser(e.ctx, &gen.UpdateUserRequest{UserName: "ana", NewUserName: "ana.lopez"}))
	if got := must(e.s.GetGroup(e.ctx, &gen.GetGroupRequest{GroupName: "g5"})); len(got.Users) != 1 || got.Users[0].UserName != "ana.lopez" {
		t.Fatalf("%+v", got)
	}
	if all := must(e.s.ListGroupsForUser(e.ctx, &gen.ListGroupsForUserRequest{UserName: "ana.lopez"})); len(all.Groups) != 10 {
		t.Fatalf("%+v", all)
	}
	wantCode(t, second(e.s.RemoveUserFromGroup(e.ctx, &gen.RemoveUserFromGroupRequest{GroupName: "extra", UserName: "ana.lopez"})), "NoSuchEntity")
}

func TestGroupsInPolicyEntities(t *testing.T) {
	e := newEnv(t)
	arn := e.policy(t, "shared").Arn
	e.group(t, "devs")
	e.role(t, "app")
	must(e.s.AttachGroupPolicy(e.ctx, &gen.AttachGroupPolicyRequest{GroupName: "devs", PolicyArn: arn}))
	must(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: "app", PolicyArn: arn}))
	all := must(e.s.ListEntitiesForPolicy(e.ctx, &gen.ListEntitiesForPolicyRequest{PolicyArn: arn}))
	if len(all.PolicyGroups) != 1 || all.PolicyGroups[0].GroupName != "devs" || !strings.HasPrefix(all.PolicyGroups[0].GroupId, "AGPA") || len(all.PolicyRoles) != 1 {
		t.Fatalf("%+v", all)
	}
	if groups := must(e.s.ListEntitiesForPolicy(e.ctx, &gen.ListEntitiesForPolicyRequest{PolicyArn: arn, EntityFilter: "Group"})); len(groups.PolicyGroups) != 1 || len(groups.PolicyRoles) != 0 {
		t.Fatalf("%+v", groups)
	}
	// Groups can't have boundaries, so they're never listed for that use.
	if bounds := must(e.s.ListEntitiesForPolicy(e.ctx, &gen.ListEntitiesForPolicyRequest{PolicyArn: arn, PolicyUsageFilter: "PermissionsBoundary"})); len(bounds.PolicyGroups) != 0 {
		t.Fatalf("%+v", bounds)
	}
	if p := must(e.s.GetPolicy(e.ctx, &gen.GetPolicyRequest{PolicyArn: arn})).Policy; *p.AttachmentCount != 2 {
		t.Fatalf("%+v", p)
	}
	wantCode(t, second(e.s.DeletePolicy(e.ctx, &gen.DeletePolicyRequest{PolicyArn: arn})), "DeleteConflict")
}

func TestGroupErrors(t *testing.T) {
	e := newEnv(t)
	e.group(t, "devs")
	e.group(t, "ops")
	e.user(t, "ana")
	wantCode(t, second(e.s.CreateGroup(e.ctx, &gen.CreateGroupRequest{GroupName: "DEVS"})), "EntityAlreadyExists")
	wantCode(t, second(e.s.UpdateGroup(e.ctx, &gen.UpdateGroupRequest{GroupName: "ops", NewGroupName: "devs"})), "EntityAlreadyExists")
	for _, err := range []error{
		second(e.s.CreateGroup(e.ctx, &gen.CreateGroupRequest{GroupName: "bad name"})),
		second(e.s.CreateGroup(e.ctx, &gen.CreateGroupRequest{GroupName: "g", Path: "nope"})),
		second(e.s.UpdateGroup(e.ctx, &gen.UpdateGroupRequest{GroupName: "devs", NewGroupName: "bad name"})),
		second(e.s.UpdateGroup(e.ctx, &gen.UpdateGroupRequest{GroupName: "devs", NewPath: "nope"})),
		second(e.s.GetGroup(e.ctx, &gen.GetGroupRequest{GroupName: "devs", Marker: "x"})),
		second(e.s.ListGroups(e.ctx, &gen.ListGroupsRequest{Marker: "x"})),
		second(e.s.ListGroupsForUser(e.ctx, &gen.ListGroupsForUserRequest{UserName: "ana", Marker: "x"})),
		second(e.s.ListGroupPolicies(e.ctx, &gen.ListGroupPoliciesRequest{GroupName: "devs", Marker: "x"})),
	} {
		wantCode(t, err, "InvalidInput")
	}
	for _, err := range []error{
		second(e.s.GetGroup(e.ctx, &gen.GetGroupRequest{GroupName: "missing"})),
		second(e.s.UpdateGroup(e.ctx, &gen.UpdateGroupRequest{GroupName: "missing"})),
		second(e.s.DeleteGroup(e.ctx, &gen.DeleteGroupRequest{GroupName: "missing"})),
		second(e.s.AddUserToGroup(e.ctx, &gen.AddUserToGroupRequest{GroupName: "missing", UserName: "ana"})),
		second(e.s.AddUserToGroup(e.ctx, &gen.AddUserToGroupRequest{GroupName: "devs", UserName: "missing"})),
		second(e.s.RemoveUserFromGroup(e.ctx, &gen.RemoveUserFromGroupRequest{GroupName: "missing", UserName: "ana"})),
		second(e.s.ListGroupsForUser(e.ctx, &gen.ListGroupsForUserRequest{UserName: "missing"})),
		second(e.s.AttachGroupPolicy(e.ctx, &gen.AttachGroupPolicyRequest{GroupName: "missing", PolicyArn: awsPolicy})),
		second(e.s.AttachGroupPolicy(e.ctx, &gen.AttachGroupPolicyRequest{GroupName: "devs", PolicyArn: "arn:aws:iam::111111111111:policy/missing"})),
		second(e.s.DetachGroupPolicy(e.ctx, &gen.DetachGroupPolicyRequest{GroupName: "missing", PolicyArn: awsPolicy})),
		second(e.s.DetachGroupPolicy(e.ctx, &gen.DetachGroupPolicyRequest{GroupName: "devs", PolicyArn: awsPolicy})),
		second(e.s.ListAttachedGroupPolicies(e.ctx, &gen.ListAttachedGroupPoliciesRequest{GroupName: "missing"})),
		second(e.s.PutGroupPolicy(e.ctx, &gen.PutGroupPolicyRequest{GroupName: "missing", PolicyName: "p", PolicyDocument: readDoc})),
		second(e.s.GetGroupPolicy(e.ctx, &gen.GetGroupPolicyRequest{GroupName: "devs", PolicyName: "p"})),
		second(e.s.ListGroupPolicies(e.ctx, &gen.ListGroupPoliciesRequest{GroupName: "missing"})),
		second(e.s.DeleteGroupPolicy(e.ctx, &gen.DeleteGroupPolicyRequest{GroupName: "devs", PolicyName: "p"})),
	} {
		wantCode(t, err, "NoSuchEntity")
	}
	wantCode(t, second(e.s.ListAttachedGroupPolicies(e.ctx, &gen.ListAttachedGroupPoliciesRequest{GroupName: "devs", Marker: "x"})), "InvalidInput")
}

func TestGroupDatabaseFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *env)
		inject  string
		call    func(*env) error
	}{
		{"insert group", nil, fail("INSERT", "groups"), func(e *env) error { return second(e.s.CreateGroup(e.ctx, &gen.CreateGroupRequest{GroupName: "g"})) }},
		{"list groups", nil, "DROP TABLE groups", func(e *env) error { return second(e.s.ListGroups(e.ctx, &gen.ListGroupsRequest{})) }},
		{"read members", func(t *testing.T, e *env) { e.group(t, "g") }, "DROP TABLE group_members", func(e *env) error {
			return second(e.s.GetGroup(e.ctx, &gen.GetGroupRequest{GroupName: "g"}))
		}},
		{"rename group", func(t *testing.T, e *env) { e.group(t, "g") }, fail("UPDATE", "groups"), func(e *env) error {
			return second(e.s.UpdateGroup(e.ctx, &gen.UpdateGroupRequest{GroupName: "g", NewGroupName: "h"}))
		}},
		{"move members", func(t *testing.T, e *env) { e.group(t, "g"); e.user(t, "u"); e.join(t, "g", "u") }, fail("UPDATE", "group_members"), func(e *env) error {
			return second(e.s.UpdateGroup(e.ctx, &gen.UpdateGroupRequest{GroupName: "g", NewGroupName: "h"}))
		}},
		{"count memberships", func(t *testing.T, e *env) { e.group(t, "g"); e.user(t, "u") }, "DROP TABLE group_members", func(e *env) error {
			return second(e.s.AddUserToGroup(e.ctx, &gen.AddUserToGroupRequest{GroupName: "g", UserName: "u"}))
		}},
		{"add member", func(t *testing.T, e *env) { e.group(t, "g"); e.user(t, "u") }, fail("INSERT", "group_members"), func(e *env) error {
			return second(e.s.AddUserToGroup(e.ctx, &gen.AddUserToGroupRequest{GroupName: "g", UserName: "u"}))
		}},
		{"remove member", func(t *testing.T, e *env) { e.group(t, "g"); e.user(t, "u"); e.join(t, "g", "u") }, fail("DELETE", "group_members"), func(e *env) error {
			return second(e.s.RemoveUserFromGroup(e.ctx, &gen.RemoveUserFromGroupRequest{GroupName: "g", UserName: "u"}))
		}},
		{"groups for user", func(t *testing.T, e *env) { e.user(t, "u") }, "DROP TABLE group_members", func(e *env) error {
			return second(e.s.ListGroupsForUser(e.ctx, &gen.ListGroupsForUserRequest{UserName: "u"}))
		}},
		{"attach to group", func(t *testing.T, e *env) { e.group(t, "g") }, fail("INSERT", "attachments"), func(e *env) error {
			return second(e.s.AttachGroupPolicy(e.ctx, &gen.AttachGroupPolicyRequest{GroupName: "g", PolicyArn: awsPolicy}))
		}},
		{"detach from group", func(t *testing.T, e *env) { e.group(t, "g") }, "DROP TABLE attachments", func(e *env) error {
			return second(e.s.DetachGroupPolicy(e.ctx, &gen.DetachGroupPolicyRequest{GroupName: "g", PolicyArn: awsPolicy}))
		}},
		{"list attached to group", func(t *testing.T, e *env) { e.group(t, "g") }, "DROP TABLE attachments", func(e *env) error {
			return second(e.s.ListAttachedGroupPolicies(e.ctx, &gen.ListAttachedGroupPoliciesRequest{GroupName: "g"}))
		}},
		{"delete group", func(t *testing.T, e *env) { e.group(t, "g") }, fail("DELETE", "groups"), func(e *env) error {
			return second(e.s.DeleteGroup(e.ctx, &gen.DeleteGroupRequest{GroupName: "g"}))
		}},
		{"put group inline", func(t *testing.T, e *env) { e.group(t, "g") }, fail("INSERT", "inline_policies"), func(e *env) error {
			return second(e.s.PutGroupPolicy(e.ctx, &gen.PutGroupPolicyRequest{GroupName: "g", PolicyName: "p", PolicyDocument: readDoc}))
		}},
		{"get group inline", func(t *testing.T, e *env) { e.group(t, "g") }, "DROP TABLE inline_policies", func(e *env) error {
			return second(e.s.GetGroupPolicy(e.ctx, &gen.GetGroupPolicyRequest{GroupName: "g", PolicyName: "p"}))
		}},
		{"list group inline", func(t *testing.T, e *env) { e.group(t, "g") }, "DROP TABLE inline_policies", func(e *env) error {
			return second(e.s.ListGroupPolicies(e.ctx, &gen.ListGroupPoliciesRequest{GroupName: "g"}))
		}},
		{"delete group inline", func(t *testing.T, e *env) { e.group(t, "g") }, "DROP TABLE inline_policies", func(e *env) error {
			return second(e.s.DeleteGroupPolicy(e.ctx, &gen.DeleteGroupPolicyRequest{GroupName: "g", PolicyName: "p"}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.prepare != nil {
				tc.prepare(t, e)
			}
			execAll(t, e.s.db, tc.inject)
			wantInternal(t, tc.call(e))
		})
	}
}
