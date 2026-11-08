package e2e

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/jyotipmishra/nexusstack/internal/nexustest"
)

// s3ClientIn returns a path-style client, which needs no wildcard DNS.
func s3ClientIn(endpoint, region string) *s3.Client {
	return s3.New(s3.Options{
		Region:       region,
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
		Retryer:      aws.NopRetryer{},
	})
}

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	var re *awshttp.ResponseError
	if !errors.As(err, &re) || re.HTTPStatusCode() != status {
		t.Fatalf("err = %v, want status %d", err, status)
	}
}

func wantAPICode(t *testing.T, err error, code string) {
	t.Helper()
	var ae smithy.APIError
	if !errors.As(err, &ae) || ae.ErrorCode() != code {
		t.Fatalf("err = %v, want %s", err, code)
	}
}

func TestSDKS3Buckets(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	east, ireland := s3ClientIn(nx.Endpoint, "us-east-1"), s3ClientIn(nx.Endpoint, "eu-west-1")

	if _, err := east.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatal(err)
	}
	if _, err := east.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("tokyo-photos"),
		CreateBucketConfiguration: &s3types.CreateBucketConfiguration{LocationConstraint: s3types.BucketLocationConstraintApNortheast1}}); err != nil {
		t.Fatal(err)
	}
	created, err := ireland.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("dublin"),
		CreateBucketConfiguration: &s3types.CreateBucketConfiguration{LocationConstraint: s3types.BucketLocationConstraintEuWest1}})
	if err != nil || aws.ToString(created.Location) != "/dublin" {
		t.Fatalf("%+v %v", created, err)
	}
	if err := s3.NewBucketExistsWaiter(east).Wait(ctx, &s3.HeadBucketInput{Bucket: aws.String("photos")}, time.Second); err != nil {
		t.Fatal(err)
	}

	head, err := ireland.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("dublin"), ExpectedBucketOwner: aws.String("000000000000")})
	if err != nil || aws.ToString(head.BucketRegion) != "eu-west-1" {
		t.Fatalf("%+v %v", head, err)
	}
	// A bucket is served only from its own region.
	_, err = east.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("dublin")})
	wantStatus(t, err, http.StatusMovedPermanently)
	_, err = east.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("missing")})
	var notFound *s3types.NotFound
	if !errors.As(err, &notFound) {
		t.Fatalf("err = %v, want NotFound", err)
	}

	for bucket, want := range map[string]s3types.BucketLocationConstraint{"photos": "", "tokyo-photos": "ap-northeast-1", "dublin": "eu-west-1"} {
		loc, err := east.GetBucketLocation(ctx, &s3.GetBucketLocationInput{Bucket: aws.String(bucket)})
		if err != nil || loc.LocationConstraint != want {
			t.Fatalf("%s: %+v %v", bucket, loc, err)
		}
	}

	list, err := east.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil || len(list.Buckets) != 3 || aws.ToString(list.Buckets[0].Name) != "dublin" || len(aws.ToString(list.Owner.ID)) != 64 || list.Buckets[0].CreationDate == nil {
		t.Fatalf("%+v %v", list, err)
	}
	var paged []string
	pages := s3.NewListBucketsPaginator(east, &s3.ListBucketsInput{MaxBuckets: aws.Int32(2)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range page.Buckets {
			paged = append(paged, aws.ToString(b.Name)+"@"+aws.ToString(b.BucketRegion))
		}
	}
	if len(paged) != 3 || paged[2] != "tokyo-photos@ap-northeast-1" {
		t.Fatalf("pages: %v", paged)
	}

	// Creating a bucket you own succeeds in us-east-1 only.
	if _, err := east.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatal(err)
	}
	_, err = ireland.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("dublin"),
		CreateBucketConfiguration: &s3types.CreateBucketConfiguration{LocationConstraint: s3types.BucketLocationConstraintEuWest1}})
	var owned *s3types.BucketAlreadyOwnedByYou
	if !errors.As(err, &owned) {
		t.Fatalf("err = %v, want BucketAlreadyOwnedByYou", err)
	}
	_, err = east.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("Bad_Name")})
	wantAPICode(t, err, "InvalidBucketName")
	_, err = ireland.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("no-constraint")})
	wantAPICode(t, err, "IllegalLocationConstraintException")

	for _, c := range []struct {
		client *s3.Client
		bucket string
	}{{east, "photos"}, {s3ClientIn(nx.Endpoint, "ap-northeast-1"), "tokyo-photos"}, {ireland, "dublin"}} {
		if _, err := c.client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(c.bucket)}); err != nil {
			t.Fatalf("%s: %v", c.bucket, err)
		}
	}
	// DeleteBucket's model doesn't list NoSuchBucket, so the SDK reports only its code.
	_, err = east.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("photos")})
	wantAPICode(t, err, "NoSuchBucket")
	if list, err := east.ListBuckets(ctx, &s3.ListBucketsInput{}); err != nil || len(list.Buckets) != 0 {
		t.Fatalf("%+v %v", list, err)
	}
}
