package e2e

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"

	"github.com/jyotipmishra/nexusstack/internal/nexustest"
)

func iamClient(endpoint string) *iam.Client {
	return iam.New(iam.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), Retryer: aws.NopRetryer{}})
}

const (
	lambdaTrust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	readObjects = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::bucket/*"}]}`
)

// TestSDKIAMRolesAndPolicies drives roles and policies through the real SDK, which decodes the
// XML independently of this project.
func TestSDKIAMRolesAndPolicies(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := iamClient(nx.Endpoint), context.Background()
	created, err := c.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("Worker"), AssumeRolePolicyDocument: aws.String(lambdaTrust), Path: aws.String("/app/")})
	if err != nil {
		t.Fatal(err)
	}
	if *created.Role.Arn != "arn:aws:iam::000000000000:role/app/Worker" || created.Role.CreateDate == nil {
		t.Fatalf("%+v", created.Role)
	}
	got, err := c.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String("Worker")})
	if err != nil {
		t.Fatal(err)
	}
	if doc, _ := url.QueryUnescape(*got.Role.AssumeRolePolicyDocument); doc != lambdaTrust {
		t.Fatalf("trust document = %q", *got.Role.AssumeRolePolicyDocument)
	}
	if _, err := c.UpdateAssumeRolePolicy(ctx, &iam.UpdateAssumeRolePolicyInput{RoleName: aws.String("Worker"), PolicyDocument: aws.String(lambdaTrust)}); err != nil {
		t.Fatal(err)
	}
	roles, err := c.ListRoles(ctx, &iam.ListRolesInput{})
	if err != nil || len(roles.Roles) != 1 {
		t.Fatalf("%+v, %v", roles, err)
	}

	p, err := c.CreatePolicy(ctx, &iam.CreatePolicyInput{PolicyName: aws.String("ReadObjects"), PolicyDocument: aws.String(readObjects)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: p.Policy.Arn}); err != nil {
		t.Fatal(err)
	}
	version, err := c.GetPolicyVersion(ctx, &iam.GetPolicyVersionInput{PolicyArn: p.Policy.Arn, VersionId: aws.String("v1")})
	if err != nil || version.PolicyVersion.Document == nil {
		t.Fatalf("%+v, %v", version, err)
	}
	if listed, err := c.ListPolicies(ctx, &iam.ListPoliciesInput{}); err != nil || len(listed.Policies) != 1 {
		t.Fatalf("%+v, %v", listed, err)
	}
	if _, err := c.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{RoleName: aws.String("Worker"), PolicyArn: p.Policy.Arn}); err != nil {
		t.Fatal(err)
	}
	attached, err := c.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String("Worker")})
	if err != nil || len(attached.AttachedPolicies) != 1 || *attached.AttachedPolicies[0].PolicyName != "ReadObjects" {
		t.Fatalf("%+v, %v", attached, err)
	}
	if _, err := c.PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: aws.String("Worker"), PolicyName: aws.String("inline"), PolicyDocument: aws.String(readObjects)}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetRolePolicy(ctx, &iam.GetRolePolicyInput{RoleName: aws.String("Worker"), PolicyName: aws.String("inline")}); err != nil {
		t.Fatal(err)
	}
	if names, err := c.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{RoleName: aws.String("Worker")}); err != nil || len(names.PolicyNames) != 1 {
		t.Fatalf("%+v, %v", names, err)
	}

	// Deleting in the wrong order fails the way it does on AWS.
	_, err = c.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String("Worker")})
	var conflict *iamtypes.DeleteConflictException
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want a typed DeleteConflictException", err)
	}
	if _, err := c.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String("Worker"), PolicyName: aws.String("inline")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String("Worker"), PolicyArn: p.Policy.Arn}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: p.Policy.Arn}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String("Worker")}); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String("Worker")})
	var missing *iamtypes.NoSuchEntityException
	if !errors.As(err, &missing) {
		t.Fatalf("err = %v, want a typed NoSuchEntityException", err)
	}
	_, err = c.CreatePolicy(ctx, &iam.CreatePolicyInput{PolicyName: aws.String("Bad"), PolicyDocument: aws.String(`{"Statement":{"Effect":"Maybe"}}`)})
	var malformed *iamtypes.MalformedPolicyDocumentException
	if !errors.As(err, &malformed) {
		t.Fatalf("err = %v, want a typed MalformedPolicyDocumentException", err)
	}
}

func TestSDKIAMUsersAndKeys(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := iamClient(nx.Endpoint), context.Background()
	if _, err := c.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String("alice")}); err != nil {
		t.Fatal(err)
	}
	if u, err := c.GetUser(ctx, &iam.GetUserInput{UserName: aws.String("alice")}); err != nil || *u.User.Arn != "arn:aws:iam::000000000000:user/alice" {
		t.Fatalf("%+v, %v", u, err)
	}
	if listed, err := c.ListUsers(ctx, &iam.ListUsersInput{}); err != nil || len(listed.Users) != 1 {
		t.Fatalf("%+v, %v", listed, err)
	}
	key, err := c.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String("alice")})
	if err != nil || !strings.HasPrefix(*key.AccessKey.AccessKeyId, "AKIA") || len(*key.AccessKey.SecretAccessKey) != 40 {
		t.Fatalf("%+v, %v", key, err)
	}
	if keys, err := c.ListAccessKeys(ctx, &iam.ListAccessKeysInput{UserName: aws.String("alice")}); err != nil || len(keys.AccessKeyMetadata) != 1 {
		t.Fatalf("%+v, %v", keys, err)
	}
	if _, err := c.AttachUserPolicy(ctx, &iam.AttachUserPolicyInput{UserName: aws.String("alice"), PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess")}); err != nil {
		t.Fatal(err)
	}
	if attached, err := c.ListAttachedUserPolicies(ctx, &iam.ListAttachedUserPoliciesInput{UserName: aws.String("alice")}); err != nil || len(attached.AttachedPolicies) != 1 {
		t.Fatalf("%+v, %v", attached, err)
	}
	if _, err := c.DetachUserPolicy(ctx, &iam.DetachUserPolicyInput{UserName: aws.String("alice"), PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{UserName: aws.String("alice"), AccessKeyId: key.AccessKey.AccessKeyId}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String("alice")}); err != nil {
		t.Fatal(err)
	}
}

// An operation NexusStack hasn't built yet fails with a clear, typed error rather than a
// confusing one.
func TestUnimplementedOperationFailsClearly(t *testing.T) {
	nx := nexustest.Start(t)
	_, err := iamClient(nx.Endpoint).AcceptDelegationRequest(context.Background(), &iam.AcceptDelegationRequestInput{DelegationRequestId: aws.String("request")})
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "NotImplemented" || !strings.Contains(api.ErrorMessage(), "isn't implemented in NexusStack") {
		t.Fatalf("err = %v", err)
	}
}

func TestSDKIAMUpdatesTagsBoundariesAndVersions(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := iamClient(nx.Endpoint), context.Background()
	const doc = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}`
	const trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	pol, err := c.CreatePolicy(ctx, &iam.CreatePolicyInput{PolicyName: aws.String("reader"), PolicyDocument: aws.String(doc)})
	if err != nil {
		t.Fatal(err)
	}
	arn := pol.Policy.Arn
	if _, err := c.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("worker"), AssumeRolePolicyDocument: aws.String(trust)}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String("ana")}); err != nil {
		t.Fatal(err)
	}
	steps := []func() error{
		// Updates.
		func() error {
			_, err := c.UpdateRole(ctx, &iam.UpdateRoleInput{RoleName: aws.String("worker"), MaxSessionDuration: aws.Int32(7200)})
			return err
		},
		func() error {
			out, err := c.UpdateRoleDescription(ctx, &iam.UpdateRoleDescriptionInput{RoleName: aws.String("worker"), Description: aws.String("batch jobs")})
			if err == nil && (aws.ToString(out.Role.Description) != "batch jobs" || aws.ToInt32(out.Role.MaxSessionDuration) != 7200) {
				t.Errorf("%+v", out.Role)
			}
			return err
		},
		func() error {
			_, err := c.UpdateUser(ctx, &iam.UpdateUserInput{UserName: aws.String("ana"), NewUserName: aws.String("ana.l"), NewPath: aws.String("/staff/")})
			return err
		},
		// Inline user policies.
		func() error {
			_, err := c.PutUserPolicy(ctx, &iam.PutUserPolicyInput{UserName: aws.String("ana.l"), PolicyName: aws.String("inline"), PolicyDocument: aws.String(doc)})
			return err
		},
		func() error {
			out, err := c.GetUserPolicy(ctx, &iam.GetUserPolicyInput{UserName: aws.String("ana.l"), PolicyName: aws.String("inline")})
			if err == nil {
				if got, _ := url.QueryUnescape(aws.ToString(out.PolicyDocument)); got != doc {
					t.Errorf("%q", got)
				}
			}
			return err
		},
		func() error {
			out, err := c.ListUserPolicies(ctx, &iam.ListUserPoliciesInput{UserName: aws.String("ana.l")})
			if err == nil && len(out.PolicyNames) != 1 {
				t.Errorf("%+v", out.PolicyNames)
			}
			return err
		},
		func() error {
			_, err := c.DeleteUserPolicy(ctx, &iam.DeleteUserPolicyInput{UserName: aws.String("ana.l"), PolicyName: aws.String("inline")})
			return err
		},
		// Access keys.
		func() error {
			key, err := c.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String("ana.l")})
			if err != nil {
				return err
			}
			if _, err := c.UpdateAccessKey(ctx, &iam.UpdateAccessKeyInput{UserName: aws.String("ana.l"), AccessKeyId: key.AccessKey.AccessKeyId,
				Status: iamtypes.StatusTypeInactive}); err != nil {
				return err
			}
			used, err := c.GetAccessKeyLastUsed(ctx, &iam.GetAccessKeyLastUsedInput{AccessKeyId: key.AccessKey.AccessKeyId})
			if err == nil && (aws.ToString(used.UserName) != "ana.l" || aws.ToString(used.AccessKeyLastUsed.ServiceName) != "N/A") {
				t.Errorf("%+v", used)
			}
			return err
		},
		// Tags.
		func() error {
			tags := []iamtypes.Tag{{Key: aws.String("team"), Value: aws.String("data")}}
			if _, err := c.TagRole(ctx, &iam.TagRoleInput{RoleName: aws.String("worker"), Tags: tags}); err != nil {
				return err
			}
			if _, err := c.TagUser(ctx, &iam.TagUserInput{UserName: aws.String("ana.l"), Tags: tags}); err != nil {
				return err
			}
			_, err := c.TagPolicy(ctx, &iam.TagPolicyInput{PolicyArn: arn, Tags: tags})
			return err
		},
		func() error {
			roles, err := c.ListRoleTags(ctx, &iam.ListRoleTagsInput{RoleName: aws.String("worker")})
			if err != nil {
				return err
			}
			users, err := c.ListUserTags(ctx, &iam.ListUserTagsInput{UserName: aws.String("ana.l")})
			if err != nil {
				return err
			}
			policies, err := c.ListPolicyTags(ctx, &iam.ListPolicyTagsInput{PolicyArn: arn})
			if err == nil && (len(roles.Tags) != 1 || len(users.Tags) != 1 || len(policies.Tags) != 1) {
				t.Errorf("%+v %+v %+v", roles.Tags, users.Tags, policies.Tags)
			}
			return err
		},
		func() error {
			keys := []string{"team"}
			if _, err := c.UntagRole(ctx, &iam.UntagRoleInput{RoleName: aws.String("worker"), TagKeys: keys}); err != nil {
				return err
			}
			if _, err := c.UntagUser(ctx, &iam.UntagUserInput{UserName: aws.String("ana.l"), TagKeys: keys}); err != nil {
				return err
			}
			_, err := c.UntagPolicy(ctx, &iam.UntagPolicyInput{PolicyArn: arn, TagKeys: keys})
			return err
		},
		// Permissions boundaries, and the entities a policy reaches.
		func() error {
			if _, err := c.PutRolePermissionsBoundary(ctx, &iam.PutRolePermissionsBoundaryInput{RoleName: aws.String("worker"), PermissionsBoundary: arn}); err != nil {
				return err
			}
			_, err := c.PutUserPermissionsBoundary(ctx, &iam.PutUserPermissionsBoundaryInput{UserName: aws.String("ana.l"), PermissionsBoundary: arn})
			return err
		},
		func() error {
			out, err := c.ListEntitiesForPolicy(ctx, &iam.ListEntitiesForPolicyInput{PolicyArn: arn, PolicyUsageFilter: iamtypes.PolicyUsageTypePermissionsBoundary})
			if err == nil && (len(out.PolicyRoles) != 1 || len(out.PolicyUsers) != 1) {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			if _, err := c.DeleteRolePermissionsBoundary(ctx, &iam.DeleteRolePermissionsBoundaryInput{RoleName: aws.String("worker")}); err != nil {
				return err
			}
			_, err := c.DeleteUserPermissionsBoundary(ctx, &iam.DeleteUserPermissionsBoundaryInput{UserName: aws.String("ana.l")})
			return err
		},
		// Policy versions.
		func() error {
			v, err := c.CreatePolicyVersion(ctx, &iam.CreatePolicyVersionInput{PolicyArn: arn, PolicyDocument: aws.String(doc), SetAsDefault: true})
			if err == nil && aws.ToString(v.PolicyVersion.VersionId) != "v2" {
				t.Errorf("%+v", v.PolicyVersion)
			}
			return err
		},
		func() error {
			_, err := c.SetDefaultPolicyVersion(ctx, &iam.SetDefaultPolicyVersionInput{PolicyArn: arn, VersionId: aws.String("v1")})
			return err
		},
		func() error {
			out, err := c.ListPolicyVersions(ctx, &iam.ListPolicyVersionsInput{PolicyArn: arn})
			if err == nil && (len(out.Versions) != 2 || aws.ToString(out.Versions[0].VersionId) != "v2" || out.Versions[0].IsDefaultVersion) {
				t.Errorf("%+v", out.Versions)
			}
			return err
		},
		func() error {
			_, err := c.DeletePolicyVersion(ctx, &iam.DeletePolicyVersionInput{PolicyArn: arn, VersionId: aws.String("v2")})
			return err
		},
	}
	for i, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	_, err = c.DeletePolicyVersion(ctx, &iam.DeletePolicyVersionInput{PolicyArn: arn, VersionId: aws.String("v1")})
	var conflict *iamtypes.DeleteConflictException
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want DeleteConflict", err)
	}
}

func TestSDKIAMGroups(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := iamClient(nx.Endpoint), context.Background()
	const doc = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:ListBucket","Resource":"*"}]}`
	g := aws.String("analysts")
	created, err := c.CreateGroup(ctx, &iam.CreateGroupInput{GroupName: g, Path: aws.String("/data/")})
	if err != nil || aws.ToString(created.Group.Arn) != "arn:aws:iam::000000000000:group/data/analysts" {
		t.Fatalf("%+v %v", created, err)
	}
	if _, err := c.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String("ana")}); err != nil {
		t.Fatal(err)
	}
	steps := []func() error{
		func() error {
			_, err := c.AddUserToGroup(ctx, &iam.AddUserToGroupInput{GroupName: g, UserName: aws.String("ana")})
			return err
		},
		func() error {
			out, err := c.GetGroup(ctx, &iam.GetGroupInput{GroupName: g})
			if err == nil && (len(out.Users) != 1 || aws.ToString(out.Users[0].UserName) != "ana") {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			out, err := c.ListGroupsForUser(ctx, &iam.ListGroupsForUserInput{UserName: aws.String("ana")})
			if err == nil && len(out.Groups) != 1 {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			_, err := c.AttachGroupPolicy(ctx, &iam.AttachGroupPolicyInput{GroupName: g, PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess")})
			return err
		},
		func() error {
			out, err := c.ListAttachedGroupPolicies(ctx, &iam.ListAttachedGroupPoliciesInput{GroupName: g})
			if err == nil && len(out.AttachedPolicies) != 1 {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			_, err := c.PutGroupPolicy(ctx, &iam.PutGroupPolicyInput{GroupName: g, PolicyName: aws.String("list"), PolicyDocument: aws.String(doc)})
			return err
		},
		func() error {
			out, err := c.GetGroupPolicy(ctx, &iam.GetGroupPolicyInput{GroupName: g, PolicyName: aws.String("list")})
			if err == nil {
				if got, _ := url.QueryUnescape(aws.ToString(out.PolicyDocument)); got != doc {
					t.Errorf("%q", got)
				}
			}
			return err
		},
		func() error {
			out, err := c.ListGroupPolicies(ctx, &iam.ListGroupPoliciesInput{GroupName: g})
			if err == nil && len(out.PolicyNames) != 1 {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			_, err := c.UpdateGroup(ctx, &iam.UpdateGroupInput{GroupName: g, NewGroupName: aws.String("data-team")})
			return err
		},
		func() error {
			out, err := c.ListGroups(ctx, &iam.ListGroupsInput{PathPrefix: aws.String("/data/")})
			if err == nil && (len(out.Groups) != 1 || aws.ToString(out.Groups[0].GroupName) != "data-team") {
				t.Errorf("%+v", out)
			}
			return err
		},
	}
	for i, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	// A group with members and policies can't be deleted until they're removed.
	team := aws.String("data-team")
	_, err = c.DeleteGroup(ctx, &iam.DeleteGroupInput{GroupName: team})
	var conflict *iamtypes.DeleteConflictException
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want DeleteConflict", err)
	}
	cleanup := []func() error{
		func() error {
			_, err := c.RemoveUserFromGroup(ctx, &iam.RemoveUserFromGroupInput{GroupName: team, UserName: aws.String("ana")})
			return err
		},
		func() error {
			_, err := c.DetachGroupPolicy(ctx, &iam.DetachGroupPolicyInput{GroupName: team, PolicyArn: aws.String("arn:aws:iam::aws:policy/ReadOnlyAccess")})
			return err
		},
		func() error {
			_, err := c.DeleteGroupPolicy(ctx, &iam.DeleteGroupPolicyInput{GroupName: team, PolicyName: aws.String("list")})
			return err
		},
		func() error {
			_, err := c.DeleteGroup(ctx, &iam.DeleteGroupInput{GroupName: team})
			return err
		},
	}
	for i, step := range cleanup {
		if err := step(); err != nil {
			t.Fatalf("cleanup %d: %v", i, err)
		}
	}
}

func TestSDKIAMInstanceProfilesAndServiceLinkedRoles(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := iamClient(nx.Endpoint), context.Background()
	const trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	p := aws.String("web-servers")
	if _, err := c.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("web"), AssumeRolePolicyDocument: aws.String(trust)}); err != nil {
		t.Fatal(err)
	}
	steps := []func() error{
		func() error {
			out, err := c.CreateInstanceProfile(ctx, &iam.CreateInstanceProfileInput{InstanceProfileName: p})
			if err == nil && aws.ToString(out.InstanceProfile.Arn) != "arn:aws:iam::000000000000:instance-profile/web-servers" {
				t.Errorf("%+v", out.InstanceProfile)
			}
			return err
		},
		func() error {
			_, err := c.AddRoleToInstanceProfile(ctx, &iam.AddRoleToInstanceProfileInput{InstanceProfileName: p, RoleName: aws.String("web")})
			return err
		},
		func() error {
			out, err := c.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: p})
			if err == nil && (len(out.InstanceProfile.Roles) != 1 || aws.ToString(out.InstanceProfile.Roles[0].RoleName) != "web") {
				t.Errorf("%+v", out.InstanceProfile)
			}
			return err
		},
		func() error {
			out, err := c.ListInstanceProfiles(ctx, &iam.ListInstanceProfilesInput{})
			if err == nil && len(out.InstanceProfiles) != 1 {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			out, err := c.ListInstanceProfilesForRole(ctx, &iam.ListInstanceProfilesForRoleInput{RoleName: aws.String("web")})
			if err == nil && len(out.InstanceProfiles) != 1 {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			_, err := c.TagInstanceProfile(ctx, &iam.TagInstanceProfileInput{InstanceProfileName: p, Tags: []iamtypes.Tag{{Key: aws.String("tier"), Value: aws.String("web")}}})
			return err
		},
		func() error {
			out, err := c.ListInstanceProfileTags(ctx, &iam.ListInstanceProfileTagsInput{InstanceProfileName: p})
			if err == nil && len(out.Tags) != 1 {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			_, err := c.UntagInstanceProfile(ctx, &iam.UntagInstanceProfileInput{InstanceProfileName: p, TagKeys: []string{"tier"}})
			return err
		},
		func() error {
			_, err := c.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{InstanceProfileName: p, RoleName: aws.String("web")})
			return err
		},
		func() error {
			_, err := c.DeleteInstanceProfile(ctx, &iam.DeleteInstanceProfileInput{InstanceProfileName: p})
			return err
		},
	}
	for i, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}

	slr, err := c.CreateServiceLinkedRole(ctx, &iam.CreateServiceLinkedRoleInput{AWSServiceName: aws.String("autoscaling.amazonaws.com")})
	if err != nil || aws.ToString(slr.Role.RoleName) != "AWSServiceRoleForAutoScaling" {
		t.Fatalf("%+v %v", slr, err)
	}
	_, err = c.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: slr.Role.RoleName})
	var protected *iamtypes.UnmodifiableEntityException
	if !errors.As(err, &protected) {
		t.Fatalf("err = %v, want UnmodifiableEntity", err)
	}
	task, err := c.DeleteServiceLinkedRole(ctx, &iam.DeleteServiceLinkedRoleInput{RoleName: slr.Role.RoleName})
	if err != nil {
		t.Fatal(err)
	}
	status, err := c.GetServiceLinkedRoleDeletionStatus(ctx, &iam.GetServiceLinkedRoleDeletionStatusInput{DeletionTaskId: task.DeletionTaskId})
	if err != nil || status.Status != iamtypes.DeletionTaskStatusTypeSucceeded {
		t.Fatalf("%+v %v", status, err)
	}
}

func TestSDKIAMIdentityProviders(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := iamClient(nx.Endpoint), context.Background()
	oidc, err := c.CreateOpenIDConnectProvider(ctx, &iam.CreateOpenIDConnectProviderInput{Url: aws.String("https://token.actions.githubusercontent.com"),
		ClientIDList: []string{"sts.amazonaws.com"}})
	if err != nil {
		t.Fatal(err)
	}
	arn := oidc.OpenIDConnectProviderArn
	metadata := `<md:EntityDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata" entityID="https://idp.example.com" validUntil="2030-01-01T00:00:00Z">` +
		`<md:IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><md:KeyDescriptor use="signing"><ds:KeyInfo xmlns:ds="http://www.w3.org/2000/09/xmldsig#">` +
		`<ds:X509Data><ds:X509Certificate>` + strings.Repeat("MIIC", 250) + `</ds:X509Certificate></ds:X509Data></ds:KeyInfo></md:KeyDescriptor></md:IDPSSODescriptor></md:EntityDescriptor>`
	saml, err := c.CreateSAMLProvider(ctx, &iam.CreateSAMLProviderInput{Name: aws.String("Okta"), SAMLMetadataDocument: aws.String(metadata)})
	if err != nil {
		t.Fatal(err)
	}
	sarn := saml.SAMLProviderArn
	tags := []iamtypes.Tag{{Key: aws.String("env"), Value: aws.String("prod")}}
	steps := []func() error{
		func() error {
			out, err := c.GetOpenIDConnectProvider(ctx, &iam.GetOpenIDConnectProviderInput{OpenIDConnectProviderArn: arn})
			if err == nil && aws.ToString(out.Url) != "token.actions.githubusercontent.com" {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			out, err := c.ListOpenIDConnectProviders(ctx, &iam.ListOpenIDConnectProvidersInput{})
			if err == nil && len(out.OpenIDConnectProviderList) != 1 {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			_, err := c.AddClientIDToOpenIDConnectProvider(ctx, &iam.AddClientIDToOpenIDConnectProviderInput{OpenIDConnectProviderArn: arn, ClientID: aws.String("app")})
			return err
		},
		func() error {
			_, err := c.RemoveClientIDFromOpenIDConnectProvider(ctx, &iam.RemoveClientIDFromOpenIDConnectProviderInput{OpenIDConnectProviderArn: arn, ClientID: aws.String("app")})
			return err
		},
		func() error {
			_, err := c.UpdateOpenIDConnectProviderThumbprint(ctx, &iam.UpdateOpenIDConnectProviderThumbprintInput{OpenIDConnectProviderArn: arn,
				ThumbprintList: []string{"6938fd4d98bab03faadb97b34396831e3780aea1"}})
			return err
		},
		func() error {
			_, err := c.TagOpenIDConnectProvider(ctx, &iam.TagOpenIDConnectProviderInput{OpenIDConnectProviderArn: arn, Tags: tags})
			return err
		},
		func() error {
			out, err := c.ListOpenIDConnectProviderTags(ctx, &iam.ListOpenIDConnectProviderTagsInput{OpenIDConnectProviderArn: arn})
			if err == nil && len(out.Tags) != 1 {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			_, err := c.UntagOpenIDConnectProvider(ctx, &iam.UntagOpenIDConnectProviderInput{OpenIDConnectProviderArn: arn, TagKeys: []string{"env"}})
			return err
		},
		func() error {
			_, err := c.DeleteOpenIDConnectProvider(ctx, &iam.DeleteOpenIDConnectProviderInput{OpenIDConnectProviderArn: arn})
			return err
		},
		func() error {
			out, err := c.GetSAMLProvider(ctx, &iam.GetSAMLProviderInput{SAMLProviderArn: sarn})
			if err == nil && (out.ValidUntil == nil || out.ValidUntil.Year() != 2030) {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			out, err := c.ListSAMLProviders(ctx, &iam.ListSAMLProvidersInput{})
			if err == nil && len(out.SAMLProviderList) != 1 {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			_, err := c.UpdateSAMLProvider(ctx, &iam.UpdateSAMLProviderInput{SAMLProviderArn: sarn, AssertionEncryptionMode: iamtypes.AssertionEncryptionModeTypeAllowed})
			return err
		},
		func() error {
			_, err := c.TagSAMLProvider(ctx, &iam.TagSAMLProviderInput{SAMLProviderArn: sarn, Tags: tags})
			return err
		},
		func() error {
			out, err := c.ListSAMLProviderTags(ctx, &iam.ListSAMLProviderTagsInput{SAMLProviderArn: sarn})
			if err == nil && len(out.Tags) != 1 {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			_, err := c.UntagSAMLProvider(ctx, &iam.UntagSAMLProviderInput{SAMLProviderArn: sarn, TagKeys: []string{"env"}})
			return err
		},
		func() error {
			_, err := c.DeleteSAMLProvider(ctx, &iam.DeleteSAMLProviderInput{SAMLProviderArn: sarn})
			return err
		},
	}
	for i, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
}

func TestSDKIAMPasswordsAndAlias(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := iamClient(nx.Endpoint), context.Background()
	if _, err := c.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String("ana")}); err != nil {
		t.Fatal(err)
	}
	ana := aws.String("ana")
	steps := []func() error{
		func() error {
			_, err := c.UpdateAccountPasswordPolicy(ctx, &iam.UpdateAccountPasswordPolicyInput{MinimumPasswordLength: aws.Int32(10), RequireNumbers: true,
				AllowUsersToChangePassword: true})
			return err
		},
		func() error {
			out, err := c.GetAccountPasswordPolicy(ctx, &iam.GetAccountPasswordPolicyInput{})
			if err == nil && (aws.ToInt32(out.PasswordPolicy.MinimumPasswordLength) != 10 || !out.PasswordPolicy.RequireNumbers) {
				t.Errorf("%+v", out.PasswordPolicy)
			}
			return err
		},
		func() error {
			_, err := c.CreateLoginProfile(ctx, &iam.CreateLoginProfileInput{UserName: ana, Password: aws.String("first-pass-1"), PasswordResetRequired: true})
			return err
		},
		func() error {
			out, err := c.GetLoginProfile(ctx, &iam.GetLoginProfileInput{UserName: ana})
			if err == nil && !out.LoginProfile.PasswordResetRequired {
				t.Errorf("%+v", out.LoginProfile)
			}
			return err
		},
		func() error {
			_, err := c.UpdateLoginProfile(ctx, &iam.UpdateLoginProfileInput{UserName: ana, Password: aws.String("second-pass-2")})
			return err
		},
		// ChangePassword works for the user whose access key signs the request.
		func() error {
			key, err := c.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: ana})
			if err != nil {
				return err
			}
			asAna := iam.New(iam.Options{Region: "us-east-1", BaseEndpoint: aws.String(nx.Endpoint), Retryer: aws.NopRetryer{},
				Credentials: credentials.NewStaticCredentialsProvider(aws.ToString(key.AccessKey.AccessKeyId), aws.ToString(key.AccessKey.SecretAccessKey), "")})
			_, err = asAna.ChangePassword(ctx, &iam.ChangePasswordInput{OldPassword: aws.String("second-pass-2"), NewPassword: aws.String("third-pass-3")})
			return err
		},
		func() error {
			_, err := c.DeleteLoginProfile(ctx, &iam.DeleteLoginProfileInput{UserName: ana})
			return err
		},
		func() error {
			_, err := c.DeleteAccountPasswordPolicy(ctx, &iam.DeleteAccountPasswordPolicyInput{})
			return err
		},
		func() error {
			_, err := c.CreateAccountAlias(ctx, &iam.CreateAccountAliasInput{AccountAlias: aws.String("acme-dev")})
			return err
		},
		func() error {
			out, err := c.ListAccountAliases(ctx, &iam.ListAccountAliasesInput{})
			if err == nil && (len(out.AccountAliases) != 1 || out.AccountAliases[0] != "acme-dev") {
				t.Errorf("%+v", out)
			}
			return err
		},
		func() error {
			_, err := c.DeleteAccountAlias(ctx, &iam.DeleteAccountAliasInput{AccountAlias: aws.String("acme-dev")})
			return err
		},
	}
	for i, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	_, err := c.CreateLoginProfile(ctx, &iam.CreateLoginProfileInput{UserName: ana, Password: aws.String("weak")})
	var weak *iamtypes.PasswordPolicyViolationException
	if !errors.As(err, &weak) {
		t.Fatalf("err = %v, want PasswordPolicyViolation", err)
	}
}
