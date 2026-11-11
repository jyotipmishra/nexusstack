package iam

import (
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

func (e *env) profile(t *testing.T, name string) *gen.InstanceProfile {
	t.Helper()
	return must(e.s.CreateInstanceProfile(e.ctx, &gen.CreateInstanceProfileRequest{InstanceProfileName: name})).InstanceProfile
}

func TestInstanceProfiles(t *testing.T) {
	e := newEnv(t)
	p := must(e.s.CreateInstanceProfile(e.ctx, &gen.CreateInstanceProfileRequest{InstanceProfileName: "web", Path: "/apps/",
		Tags: []gen.Tag{{Key: "tier", Value: "front"}}})).InstanceProfile
	if p.Arn != "arn:aws:iam::111111111111:instance-profile/apps/web" || !strings.HasPrefix(p.InstanceProfileId, "AIPA") || p.Roles == nil || len(p.Roles) != 0 {
		t.Fatalf("%+v", p)
	}
	e.profile(t, "batch")
	e.role(t, "app")
	must(e.s.AddRoleToInstanceProfile(e.ctx, &gen.AddRoleToInstanceProfileRequest{InstanceProfileName: "web", RoleName: "app"}))
	// A profile holds one role.
	e.role(t, "other")
	wantCode(t, second(e.s.AddRoleToInstanceProfile(e.ctx, &gen.AddRoleToInstanceProfileRequest{InstanceProfileName: "web", RoleName: "other"})), "LimitExceeded")
	got := must(e.s.GetInstanceProfile(e.ctx, &gen.GetInstanceProfileRequest{InstanceProfileName: "WEB"})).InstanceProfile
	if len(got.Roles) != 1 || got.Roles[0].RoleName != "app" || strings.Contains(got.Roles[0].AssumeRolePolicyDocument, "{") || got.Tags[0].Key != "tier" {
		t.Fatalf("%+v", got)
	}
	all := must(e.s.ListInstanceProfiles(e.ctx, &gen.ListInstanceProfilesRequest{}))
	if len(all.InstanceProfiles) != 2 || all.InstanceProfiles[0].InstanceProfileName != "batch" || len(all.InstanceProfiles[1].Roles) != 1 {
		t.Fatalf("%+v", all)
	}
	if apps := must(e.s.ListInstanceProfiles(e.ctx, &gen.ListInstanceProfilesRequest{PathPrefix: "/apps/"})); len(apps.InstanceProfiles) != 1 {
		t.Fatalf("%+v", apps)
	}
	if mine := must(e.s.ListInstanceProfilesForRole(e.ctx, &gen.ListInstanceProfilesForRoleRequest{RoleName: "app"})); len(mine.InstanceProfiles) != 1 ||
		mine.InstanceProfiles[0].InstanceProfileName != "web" || len(mine.InstanceProfiles[0].Roles) != 1 {
		t.Fatalf("%+v", mine)
	}
	// A role in a profile, and a profile with a role, can't be deleted.
	wantCode(t, second(e.s.DeleteRole(e.ctx, &gen.DeleteRoleRequest{RoleName: "app"})), "DeleteConflict")
	wantCode(t, second(e.s.DeleteInstanceProfile(e.ctx, &gen.DeleteInstanceProfileRequest{InstanceProfileName: "web"})), "DeleteConflict")
	must(e.s.RemoveRoleFromInstanceProfile(e.ctx, &gen.RemoveRoleFromInstanceProfileRequest{InstanceProfileName: "web", RoleName: "app"}))
	wantCode(t, second(e.s.RemoveRoleFromInstanceProfile(e.ctx, &gen.RemoveRoleFromInstanceProfileRequest{InstanceProfileName: "web", RoleName: "app"})), "NoSuchEntity")
	must(e.s.DeleteInstanceProfile(e.ctx, &gen.DeleteInstanceProfileRequest{InstanceProfileName: "web"}))
	must(e.s.DeleteRole(e.ctx, &gen.DeleteRoleRequest{RoleName: "app"}))

	// Tags.
	must(e.s.TagInstanceProfile(e.ctx, &gen.TagInstanceProfileRequest{InstanceProfileName: "batch", Tags: []gen.Tag{{Key: "a"}, {Key: "b"}}}))
	must(e.s.UntagInstanceProfile(e.ctx, &gen.UntagInstanceProfileRequest{InstanceProfileName: "batch", TagKeys: []string{"a"}}))
	if tags := must(e.s.ListInstanceProfileTags(e.ctx, &gen.ListInstanceProfileTagsRequest{InstanceProfileName: "batch"})); len(tags.Tags) != 1 || tags.Tags[0].Key != "b" {
		t.Fatalf("%+v", tags)
	}
}

func TestInstanceProfileErrors(t *testing.T) {
	e := newEnv(t)
	e.profile(t, "web")
	e.role(t, "app")
	wantCode(t, second(e.s.CreateInstanceProfile(e.ctx, &gen.CreateInstanceProfileRequest{InstanceProfileName: "WEB"})), "EntityAlreadyExists")
	for _, err := range []error{
		second(e.s.CreateInstanceProfile(e.ctx, &gen.CreateInstanceProfileRequest{InstanceProfileName: "bad name"})),
		second(e.s.CreateInstanceProfile(e.ctx, &gen.CreateInstanceProfileRequest{InstanceProfileName: "p", Path: "nope"})),
		second(e.s.ListInstanceProfiles(e.ctx, &gen.ListInstanceProfilesRequest{Marker: "x"})),
		second(e.s.ListInstanceProfilesForRole(e.ctx, &gen.ListInstanceProfilesForRoleRequest{RoleName: "app", Marker: "x"})),
		second(e.s.ListInstanceProfileTags(e.ctx, &gen.ListInstanceProfileTagsRequest{InstanceProfileName: "web", Marker: "x"})),
		second(e.s.TagInstanceProfile(e.ctx, &gen.TagInstanceProfileRequest{InstanceProfileName: "web", Tags: []gen.Tag{{Key: "aws:x"}}})),
	} {
		wantCode(t, err, "InvalidInput")
	}
	for _, err := range []error{
		second(e.s.GetInstanceProfile(e.ctx, &gen.GetInstanceProfileRequest{InstanceProfileName: "missing"})),
		second(e.s.DeleteInstanceProfile(e.ctx, &gen.DeleteInstanceProfileRequest{InstanceProfileName: "missing"})),
		second(e.s.AddRoleToInstanceProfile(e.ctx, &gen.AddRoleToInstanceProfileRequest{InstanceProfileName: "missing", RoleName: "app"})),
		second(e.s.AddRoleToInstanceProfile(e.ctx, &gen.AddRoleToInstanceProfileRequest{InstanceProfileName: "web", RoleName: "missing"})),
		second(e.s.RemoveRoleFromInstanceProfile(e.ctx, &gen.RemoveRoleFromInstanceProfileRequest{InstanceProfileName: "missing", RoleName: "app"})),
		second(e.s.RemoveRoleFromInstanceProfile(e.ctx, &gen.RemoveRoleFromInstanceProfileRequest{InstanceProfileName: "web", RoleName: "missing"})),
		second(e.s.ListInstanceProfilesForRole(e.ctx, &gen.ListInstanceProfilesForRoleRequest{RoleName: "missing"})),
		second(e.s.TagInstanceProfile(e.ctx, &gen.TagInstanceProfileRequest{InstanceProfileName: "missing"})),
		second(e.s.UntagInstanceProfile(e.ctx, &gen.UntagInstanceProfileRequest{InstanceProfileName: "missing"})),
		second(e.s.ListInstanceProfileTags(e.ctx, &gen.ListInstanceProfileTagsRequest{InstanceProfileName: "missing"})),
	} {
		wantCode(t, err, "NoSuchEntity")
	}
}

func TestServiceLinkedRoles(t *testing.T) {
	e := newEnv(t)
	r := must(e.s.CreateServiceLinkedRole(e.ctx, &gen.CreateServiceLinkedRoleRequest{AWSServiceName: "elasticbeanstalk.amazonaws.com", Description: "Beanstalk"})).Role
	if r.RoleName != "AWSServiceRoleForElasticBeanstalk" || r.Path != "/aws-service-role/elasticbeanstalk.amazonaws.com/" || r.Description != "Beanstalk" ||
		r.Arn != "arn:aws:iam::111111111111:role/aws-service-role/elasticbeanstalk.amazonaws.com/AWSServiceRoleForElasticBeanstalk" {
		t.Fatalf("%+v", r)
	}
	if trust := decode(t, r.AssumeRolePolicyDocument); !strings.Contains(trust, `"Service":["elasticbeanstalk.amazonaws.com"]`) {
		t.Fatal(trust)
	}
	// Services without a known name are named after the service, and a suffix makes another.
	if other := must(e.s.CreateServiceLinkedRole(e.ctx, &gen.CreateServiceLinkedRoleRequest{AWSServiceName: "my-service.amazonaws.com", CustomSuffix: "two"})).Role; other.RoleName != "AWSServiceRoleForMyService_two" {
		t.Fatalf("%+v", other)
	}
	wantCode(t, second(e.s.CreateServiceLinkedRole(e.ctx, &gen.CreateServiceLinkedRoleRequest{AWSServiceName: "elasticbeanstalk.amazonaws.com"})), "InvalidInput")
	for _, name := range []string{"elasticbeanstalk", ".amazonaws.com", "a b.amazonaws.com"} {
		wantCode(t, second(e.s.CreateServiceLinkedRole(e.ctx, &gen.CreateServiceLinkedRoleRequest{AWSServiceName: name})), "InvalidInput")
	}

	// Only DeleteServiceLinkedRole deletes one, along with what's attached, and the task reports success.
	wantCode(t, second(e.s.DeleteRole(e.ctx, &gen.DeleteRoleRequest{RoleName: r.RoleName})), "UnmodifiableEntity")
	must(e.s.AttachRolePolicy(e.ctx, &gen.AttachRolePolicyRequest{RoleName: r.RoleName, PolicyArn: awsPolicy}))
	must(e.s.PutRolePolicy(e.ctx, &gen.PutRolePolicyRequest{RoleName: r.RoleName, PolicyName: "p", PolicyDocument: readDoc}))
	e.profile(t, "web")
	must(e.s.AddRoleToInstanceProfile(e.ctx, &gen.AddRoleToInstanceProfileRequest{InstanceProfileName: "web", RoleName: r.RoleName}))
	task := must(e.s.DeleteServiceLinkedRole(e.ctx, &gen.DeleteServiceLinkedRoleRequest{RoleName: r.RoleName})).DeletionTaskId
	if !strings.HasPrefix(task, "task/aws-service-role/elasticbeanstalk.amazonaws.com/AWSServiceRoleForElasticBeanstalk/") {
		t.Fatal(task)
	}
	if status := must(e.s.GetServiceLinkedRoleDeletionStatus(e.ctx, &gen.GetServiceLinkedRoleDeletionStatusRequest{DeletionTaskId: task})); status.Status != "SUCCEEDED" {
		t.Fatalf("%+v", status)
	}
	wantCode(t, second(e.s.GetRole(e.ctx, &gen.GetRoleRequest{RoleName: r.RoleName})), "NoSuchEntity")
	if p := must(e.s.GetInstanceProfile(e.ctx, &gen.GetInstanceProfileRequest{InstanceProfileName: "web"})).InstanceProfile; len(p.Roles) != 0 {
		t.Fatalf("%+v", p)
	}
	// Other accounts can't see the task.
	other := &env{s: e.s, ctx: as("222222222222")}
	wantCode(t, second(other.s.GetServiceLinkedRoleDeletionStatus(other.ctx, &gen.GetServiceLinkedRoleDeletionStatusRequest{DeletionTaskId: task})), "NoSuchEntity")

	e.role(t, "plain")
	wantCode(t, second(e.s.DeleteServiceLinkedRole(e.ctx, &gen.DeleteServiceLinkedRoleRequest{RoleName: "plain"})), "InvalidInput")
	wantCode(t, second(e.s.DeleteServiceLinkedRole(e.ctx, &gen.DeleteServiceLinkedRoleRequest{RoleName: "missing"})), "NoSuchEntity")
}

func TestProfileAndServiceRoleDatabaseFailures(t *testing.T) {
	inProfile := func(t *testing.T, e *env) {
		e.profile(t, "p")
		e.role(t, "r")
		must(e.s.AddRoleToInstanceProfile(e.ctx, &gen.AddRoleToInstanceProfileRequest{InstanceProfileName: "p", RoleName: "r"}))
	}
	slr := func(e *env) string {
		return must(e.s.CreateServiceLinkedRole(e.ctx, &gen.CreateServiceLinkedRoleRequest{AWSServiceName: "ecs.amazonaws.com"})).Role.RoleName
	}
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *env)
		inject  string
		call    func(*env) error
	}{
		{"insert profile", nil, fail("INSERT", "instance_profiles"), func(e *env) error {
			return second(e.s.CreateInstanceProfile(e.ctx, &gen.CreateInstanceProfileRequest{InstanceProfileName: "p"}))
		}},
		{"read profile", nil, "DROP TABLE instance_profiles", func(e *env) error {
			return second(e.s.GetInstanceProfile(e.ctx, &gen.GetInstanceProfileRequest{InstanceProfileName: "p"}))
		}},
		{"read profile roles", func(t *testing.T, e *env) { e.profile(t, "p") }, "DROP TABLE profile_roles", func(e *env) error {
			return second(e.s.GetInstanceProfile(e.ctx, &gen.GetInstanceProfileRequest{InstanceProfileName: "p"}))
		}},
		{"list profiles", nil, "DROP TABLE instance_profiles", func(e *env) error {
			return second(e.s.ListInstanceProfiles(e.ctx, &gen.ListInstanceProfilesRequest{}))
		}},
		{"list profile roles", func(t *testing.T, e *env) { e.profile(t, "p") }, "DROP TABLE profile_roles", func(e *env) error {
			return second(e.s.ListInstanceProfiles(e.ctx, &gen.ListInstanceProfilesRequest{}))
		}},
		{"profiles for role", func(t *testing.T, e *env) { e.role(t, "r") }, "DROP TABLE profile_roles", func(e *env) error {
			return second(e.s.ListInstanceProfilesForRole(e.ctx, &gen.ListInstanceProfilesForRoleRequest{RoleName: "r"}))
		}},
		// A role record that isn't JSON passes the role lookup but fails the profile's join.
		{"roles of profiles for role", inProfile, `UPDATE roles SET data = 'x'`, func(e *env) error {
			return second(e.s.ListInstanceProfilesForRole(e.ctx, &gen.ListInstanceProfilesForRoleRequest{RoleName: "r"}))
		}},
		{"roles of listed profiles", inProfile, `UPDATE roles SET data = 'x'`, func(e *env) error {
			return second(e.s.ListInstanceProfiles(e.ctx, &gen.ListInstanceProfilesRequest{}))
		}},
		{"delete profile", func(t *testing.T, e *env) { e.profile(t, "p") }, fail("DELETE", "instance_profiles"), func(e *env) error {
			return second(e.s.DeleteInstanceProfile(e.ctx, &gen.DeleteInstanceProfileRequest{InstanceProfileName: "p"}))
		}},
		{"count profile roles", func(t *testing.T, e *env) { e.profile(t, "p"); e.role(t, "r") }, "DROP TABLE profile_roles", func(e *env) error {
			return second(e.s.AddRoleToInstanceProfile(e.ctx, &gen.AddRoleToInstanceProfileRequest{InstanceProfileName: "p", RoleName: "r"}))
		}},
		{"add role", func(t *testing.T, e *env) { e.profile(t, "p"); e.role(t, "r") }, fail("INSERT", "profile_roles"), func(e *env) error {
			return second(e.s.AddRoleToInstanceProfile(e.ctx, &gen.AddRoleToInstanceProfileRequest{InstanceProfileName: "p", RoleName: "r"}))
		}},
		{"remove role", func(t *testing.T, e *env) {
			e.profile(t, "p")
			e.role(t, "r")
			must(e.s.AddRoleToInstanceProfile(e.ctx, &gen.AddRoleToInstanceProfileRequest{InstanceProfileName: "p", RoleName: "r"}))
		}, fail("DELETE", "profile_roles"), func(e *env) error {
			return second(e.s.RemoveRoleFromInstanceProfile(e.ctx, &gen.RemoveRoleFromInstanceProfileRequest{InstanceProfileName: "p", RoleName: "r"}))
		}},
		{"tag profile", func(t *testing.T, e *env) { e.profile(t, "p") }, fail("UPDATE", "instance_profiles"), func(e *env) error {
			return second(e.s.TagInstanceProfile(e.ctx, &gen.TagInstanceProfileRequest{InstanceProfileName: "p", Tags: []gen.Tag{{Key: "k"}}}))
		}},
		{"untag profile", func(t *testing.T, e *env) { e.profile(t, "p") }, fail("UPDATE", "instance_profiles"), func(e *env) error {
			return second(e.s.UntagInstanceProfile(e.ctx, &gen.UntagInstanceProfileRequest{InstanceProfileName: "p"}))
		}},
		{"create service role", nil, fail("INSERT", "roles"), func(e *env) error {
			return second(e.s.CreateServiceLinkedRole(e.ctx,
				&gen.CreateServiceLinkedRoleRequest{AWSServiceName: "ecs.amazonaws.com"}))
		}},
		{"delete service role", func(t *testing.T, e *env) { slr(e) }, fail("DELETE", "roles"), func(e *env) error {
			return second(e.s.DeleteServiceLinkedRole(e.ctx, &gen.DeleteServiceLinkedRoleRequest{RoleName: "AWSServiceRoleForECS"}))
		}},
		{"record deletion", func(t *testing.T, e *env) { slr(e) }, fail("INSERT", "deletion_tasks"), func(e *env) error {
			return second(e.s.DeleteServiceLinkedRole(e.ctx, &gen.DeleteServiceLinkedRoleRequest{RoleName: "AWSServiceRoleForECS"}))
		}},
		{"read deletion", nil, "DROP TABLE deletion_tasks", func(e *env) error {
			return second(e.s.GetServiceLinkedRoleDeletionStatus(e.ctx, &gen.GetServiceLinkedRoleDeletionStatusRequest{DeletionTaskId: "t"}))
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
