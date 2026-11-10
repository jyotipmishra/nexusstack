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
	_, err := iamClient(nx.Endpoint).ListAccountAliases(context.Background(), &iam.ListAccountAliasesInput{})
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "NotImplemented" || !strings.Contains(api.ErrorMessage(), "isn't implemented in NexusStack") {
		t.Fatalf("err = %v", err)
	}
}
