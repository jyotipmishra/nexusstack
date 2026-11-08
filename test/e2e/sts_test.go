package e2e

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"

	"github.com/jyotipmishra/nexusstack/internal/nexustest"
)

func stsClient(endpoint string, creds aws.CredentialsProvider) *sts.Client {
	return sts.New(sts.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), Credentials: creds, Retryer: aws.NopRetryer{}})
}

func sqsWith(endpoint string, creds aws.CredentialsProvider) *sqs.Client {
	return sqs.New(sqs.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), Credentials: creds, Retryer: aws.NopRetryer{}})
}

func issuedCreds(c *ststypes.Credentials) aws.CredentialsProvider {
	return credentials.NewStaticCredentialsProvider(*c.AccessKeyId, *c.SecretAccessKey, *c.SessionToken)
}

// TestSDKAssumeRoleActsInTheRolesAccount checks that credentials from AssumeRole work across
// services, and act in the role's account: they don't see the caller's queues.
func TestSDKAssumeRoleActsInTheRolesAccount(t *testing.T) {
	nx := nexustest.Start(t)
	ctx, rootCreds := context.Background(), credentials.NewStaticCredentialsProvider("test", "test", "")
	who, err := stsClient(nx.Endpoint, rootCreds).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		t.Fatal(err)
	}
	if *who.Account != "000000000000" || *who.Arn != "arn:aws:iam::000000000000:root" {
		t.Fatalf("%s %s", *who.Account, *who.Arn)
	}
	if _, err := sqsWith(nx.Endpoint, rootCreds).CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("in-home-account")}); err != nil {
		t.Fatal(err)
	}

	out, err := stsClient(nx.Endpoint, rootCreds).AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn: aws.String("arn:aws:iam::222222222222:role/Deployer"), RoleSessionName: aws.String("pipeline"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if *out.AssumedRoleUser.Arn != "arn:aws:sts::222222222222:assumed-role/Deployer/pipeline" || out.Credentials.Expiration == nil {
		t.Fatalf("%+v", out.AssumedRoleUser)
	}
	role := issuedCreds(out.Credentials)
	who, err = stsClient(nx.Endpoint, role).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		t.Fatal(err)
	}
	if *who.Account != "222222222222" || *who.Arn != *out.AssumedRoleUser.Arn {
		t.Fatalf("%s %s", *who.Account, *who.Arn)
	}
	listed, err := sqsWith(nx.Endpoint, role).ListQueues(ctx, &sqs.ListQueuesInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.QueueUrls) != 0 {
		t.Fatalf("the role's account sees the caller's queues: %v", listed.QueueUrls)
	}
	created, err := sqsWith(nx.Endpoint, role).CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("in-role-account")})
	if err != nil || !strings.Contains(*created.QueueUrl, "/222222222222/") {
		t.Fatalf("%+v, %v", created, err)
	}
}

// TestSDKSessionTokensExpire checks that issued credentials stop working on time, and that the
// SDKs see the same error codes as on AWS.
func TestSDKSessionTokensExpire(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	out, err := stsClient(nx.Endpoint, credentials.NewStaticCredentialsProvider("test", "test", "")).GetSessionToken(ctx, &sts.GetSessionTokenInput{DurationSeconds: aws.Int32(900)})
	if err != nil {
		t.Fatal(err)
	}
	session := issuedCreds(out.Credentials)
	if _, err := sqsWith(nx.Endpoint, session).ListQueues(ctx, &sqs.ListQueuesInput{}); err != nil {
		t.Fatalf("fresh credentials were refused: %v", err)
	}
	wrongToken := credentials.NewStaticCredentialsProvider(*out.Credentials.AccessKeyId, *out.Credentials.SecretAccessKey, "forged")
	_, err = sqsWith(nx.Endpoint, wrongToken).ListQueues(ctx, &sqs.ListQueuesInput{})
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "InvalidClientTokenId" {
		t.Fatalf("a forged token: %v", err)
	}
	nx.Clock.Advance(15 * time.Minute)
	for name, call := range map[string]func() error{
		"SQS, a JSON service": func() error {
			_, err := sqsWith(nx.Endpoint, session).ListQueues(ctx, &sqs.ListQueuesInput{})
			return err
		},
		"STS, a query service": func() error {
			_, err := stsClient(nx.Endpoint, session).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
			return err
		},
	} {
		err := call()
		if !errors.As(err, &api) || api.ErrorCode() != "ExpiredToken" {
			t.Errorf("%s: err = %v, want ExpiredToken", name, err)
		}
	}
}
