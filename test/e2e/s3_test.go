package e2e

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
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

func TestSDKS3Objects(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatal(err)
	}

	put, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("photos"), Key: aws.String("albums/cat.txt"), Body: strings.NewReader("meow meow"),
		ContentType: aws.String("text/plain"), Metadata: map[string]string{"Color": "black"}, ChecksumAlgorithm: s3types.ChecksumAlgorithmSha256,
		Tagging: aws.String("kind=cat")})
	if err != nil || aws.ToString(put.ETag) == "" || aws.ToString(put.ChecksumSHA256) == "" {
		t.Fatalf("%+v %v", put, err)
	}
	// The SDK checks the checksum it asked for against the contents it reads.
	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("albums/cat.txt"), ChecksumMode: s3types.ChecksumModeEnabled})
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(got.Body)
	if err != nil || string(data) != "meow meow" || aws.ToString(got.ContentType) != "text/plain" || got.Metadata["color"] != "black" ||
		aws.ToInt32(got.TagCount) != 1 || aws.ToString(got.ChecksumSHA256) != aws.ToString(put.ChecksumSHA256) {
		t.Fatalf("%q %+v %v", data, got, err)
	}
	ranged, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("albums/cat.txt"), Range: aws.String("bytes=5-")})
	if err != nil {
		t.Fatal(err)
	}
	if part, _ := io.ReadAll(ranged.Body); string(part) != "meow" || aws.ToString(ranged.ContentRange) != "bytes 5-8/9" {
		t.Fatalf("%q %+v", part, ranged)
	}
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("albums/cat.txt")})
	if err != nil || aws.ToInt64(head.ContentLength) != 9 || aws.ToString(head.ETag) != aws.ToString(put.ETag) {
		t.Fatalf("%+v %v", head, err)
	}
	_, err = c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("missing")})
	var notFound *s3types.NotFound
	if !errors.As(err, &notFound) {
		t.Fatalf("err = %v, want NotFound", err)
	}
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("missing")})
	var noKey *s3types.NoSuchKey
	if !errors.As(err, &noKey) {
		t.Fatalf("err = %v, want NoSuchKey", err)
	}
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("albums/cat.txt"), IfNoneMatch: put.ETag})
	wantStatus(t, err, http.StatusNotModified)

	copied, err := c.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("photos"), Key: aws.String("albums/kitten.txt"), CopySource: aws.String("photos/albums/cat.txt")})
	if err != nil || aws.ToString(copied.CopyObjectResult.ETag) != aws.ToString(put.ETag) {
		t.Fatalf("%+v %v", copied, err)
	}
	for _, key := range []string{"a.txt", "b.txt", "albums/dog.txt"} {
		if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("photos"), Key: aws.String(key), Body: strings.NewReader(key)}); err != nil {
			t.Fatal(err)
		}
	}

	var keys []string
	pages := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String("photos"), MaxKeys: aws.Int32(2)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	if strings.Join(keys, " ") != "a.txt albums/cat.txt albums/dog.txt albums/kitten.txt b.txt" {
		t.Fatalf("keys %v", keys)
	}
	tree, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("photos"), Delimiter: aws.String("/")})
	if err != nil || len(tree.Contents) != 2 || len(tree.CommonPrefixes) != 1 || aws.ToString(tree.CommonPrefixes[0].Prefix) != "albums/" {
		t.Fatalf("%+v %v", tree, err)
	}
	v1, err := c.ListObjects(ctx, &s3.ListObjectsInput{Bucket: aws.String("photos"), Prefix: aws.String("albums/")})
	if err != nil || len(v1.Contents) != 3 || aws.ToString(v1.Contents[0].Owner.ID) == "" {
		t.Fatalf("%+v %v", v1, err)
	}

	// A bucket with objects can't be deleted.
	_, err = c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("photos")})
	wantAPICode(t, err, "BucketNotEmpty")
	deleted, err := c.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String("photos"), Delete: &s3types.Delete{Objects: []s3types.ObjectIdentifier{
		{Key: aws.String("a.txt")}, {Key: aws.String("b.txt")}, {Key: aws.String("albums/cat.txt")}, {Key: aws.String("albums/dog.txt")},
	}}})
	if err != nil || len(deleted.Deleted) != 4 || len(deleted.Errors) != 0 {
		t.Fatalf("%+v %v", deleted, err)
	}
	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("albums/kitten.txt")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatal(err)
	}
}

func TestSDKS3MultipartUploads(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("videos")}); err != nil {
		t.Fatal(err)
	}
	created, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("videos"), Key: aws.String("movie.mp4"),
		ContentType: aws.String("video/mp4"), ChecksumAlgorithm: s3types.ChecksumAlgorithmCrc32})
	if err != nil {
		t.Fatal(err)
	}
	first := strings.Repeat("a", 5<<20)
	var parts []s3types.CompletedPart
	for i, contents := range []string{first, "the end"} {
		out, err := c.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("videos"), Key: aws.String("movie.mp4"), UploadId: created.UploadId,
			PartNumber: aws.Int32(int32(i + 1)), Body: strings.NewReader(contents), ChecksumAlgorithm: s3types.ChecksumAlgorithmCrc32})
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, s3types.CompletedPart{PartNumber: aws.Int32(int32(i + 1)), ETag: out.ETag, ChecksumCRC32: out.ChecksumCRC32})
	}
	uploads, err := c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String("videos")})
	if err != nil || len(uploads.Uploads) != 1 {
		t.Fatalf("%+v %v", uploads, err)
	}
	listed, err := c.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("videos"), Key: aws.String("movie.mp4"), UploadId: created.UploadId})
	if err != nil || len(listed.Parts) != 2 {
		t.Fatalf("%+v %v", listed, err)
	}
	done, err := c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("videos"), Key: aws.String("movie.mp4"),
		UploadId: created.UploadId, MultipartUpload: &s3types.CompletedMultipartUpload{Parts: parts}})
	if err != nil || !strings.HasSuffix(aws.ToString(done.ETag), `-2"`) {
		t.Fatalf("%+v %v", done, err)
	}
	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("videos"), Key: aws.String("movie.mp4"), PartNumber: aws.Int32(2)})
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(got.Body); string(data) != "the end" || aws.ToInt32(got.PartsCount) != 2 || aws.ToString(got.ContentType) != "video/mp4" {
		t.Fatalf("%q %+v", data, got)
	}

	// An upload can be copied into from an existing object, and abandoned.
	again, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("videos"), Key: aws.String("trailer.mp4")})
	if err != nil {
		t.Fatal(err)
	}
	copied, err := c.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: aws.String("videos"), Key: aws.String("trailer.mp4"), UploadId: again.UploadId,
		PartNumber: aws.Int32(1), CopySource: aws.String("videos/movie.mp4"), CopySourceRange: aws.String("bytes=5242880-5242886")})
	if err != nil || aws.ToString(copied.CopyPartResult.ETag) == "" {
		t.Fatalf("%+v %v", copied, err)
	}
	if _, err := c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String("videos"), Key: aws.String("trailer.mp4"), UploadId: again.UploadId}); err != nil {
		t.Fatal(err)
	}
	_, err = c.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("videos"), Key: aws.String("trailer.mp4"), UploadId: again.UploadId})
	wantAPICode(t, err, "NoSuchUpload") // ListParts' model doesn't list the error, so only its code arrives.
}

func TestSDKS3Versioning(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("docs")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String("docs"),
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	state, err := c.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String("docs")})
	if err != nil || state.Status != s3types.BucketVersioningStatusEnabled {
		t.Fatalf("%+v %v", state, err)
	}
	var ids []string
	for _, body := range []string{"draft", "final"} {
		out, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("docs"), Key: aws.String("report.txt"), Body: strings.NewReader(body)})
		if err != nil || aws.ToString(out.VersionId) == "" {
			t.Fatalf("%+v %v", out, err)
		}
		ids = append(ids, aws.ToString(out.VersionId))
	}
	old, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("docs"), Key: aws.String("report.txt"), VersionId: aws.String(ids[0])})
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(old.Body); string(data) != "draft" || aws.ToString(old.VersionId) != ids[0] {
		t.Fatalf("%q %+v", data, old)
	}
	deleted, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("docs"), Key: aws.String("report.txt")})
	if err != nil || !aws.ToBool(deleted.DeleteMarker) {
		t.Fatalf("%+v %v", deleted, err)
	}
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("docs"), Key: aws.String("report.txt")})
	var noKey *s3types.NoSuchKey
	if !errors.As(err, &noKey) {
		t.Fatalf("err = %v, want NoSuchKey", err)
	}
	versions, err := c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String("docs")})
	if err != nil || len(versions.Versions) != 2 || len(versions.DeleteMarkers) != 1 || !aws.ToBool(versions.DeleteMarkers[0].IsLatest) ||
		aws.ToString(versions.Versions[0].VersionId) != ids[1] {
		t.Fatalf("%+v %v", versions, err)
	}
	// Removing the delete marker brings the object back.
	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("docs"), Key: aws.String("report.txt"), VersionId: deleted.VersionId}); err != nil {
		t.Fatal(err)
	}
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("docs"), Key: aws.String("report.txt")})
	if err != nil || aws.ToString(head.VersionId) != ids[1] {
		t.Fatalf("%+v %v", head, err)
	}
}

func TestSDKS3Tagging(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("tagged")}); err != nil {
		t.Fatal(err)
	}
	_, err := c.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String("tagged")})
	wantAPICode(t, err, "NoSuchTagSet")
	// The SDK adds the checksum header these operations require.
	if _, err := c.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: aws.String("tagged"), Tagging: &s3types.Tagging{TagSet: []s3types.Tag{
		{Key: aws.String("team"), Value: aws.String("data")},
	}}}); err != nil {
		t.Fatal(err)
	}
	bucketTags, err := c.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String("tagged")})
	if err != nil || len(bucketTags.TagSet) != 1 || aws.ToString(bucketTags.TagSet[0].Value) != "data" {
		t.Fatalf("%+v %v", bucketTags, err)
	}
	if _, err := c.DeleteBucketTagging(ctx, &s3.DeleteBucketTaggingInput{Bucket: aws.String("tagged")}); err != nil {
		t.Fatal(err)
	}

	if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("tagged"), Key: aws.String("k"), Body: strings.NewReader("x"),
		Tagging: aws.String("color=red&size=s")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{Bucket: aws.String("tagged"), Key: aws.String("k"), Tagging: &s3types.Tagging{TagSet: []s3types.Tag{
		{Key: aws.String("color"), Value: aws.String("blue")},
	}}}); err != nil {
		t.Fatal(err)
	}
	objectTags, err := c.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("tagged"), Key: aws.String("k")})
	if err != nil || len(objectTags.TagSet) != 1 || aws.ToString(objectTags.TagSet[0].Value) != "blue" {
		t.Fatalf("%+v %v", objectTags, err)
	}
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("tagged"), Key: aws.String("k")})
	if err != nil {
		t.Fatal(err)
	}
	// The object is unchanged, so reading it doesn't hit the tagging route by mistake.
	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("tagged"), Key: aws.String("k")})
	if err != nil || aws.ToInt32(got.TagCount) != 1 || aws.ToString(got.ETag) != aws.ToString(head.ETag) {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := c.DeleteObjectTagging(ctx, &s3.DeleteObjectTaggingInput{Bucket: aws.String("tagged"), Key: aws.String("k")}); err != nil {
		t.Fatal(err)
	}
	objectTags, err = c.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("tagged"), Key: aws.String("k")})
	if err != nil || len(objectTags.TagSet) != 0 {
		t.Fatalf("%+v %v", objectTags, err)
	}
	_, err = c.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("tagged"), Key: aws.String("missing")})
	wantAPICode(t, err, "NoSuchKey")
}

func TestSDKS3BucketPolicy(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("site")}); err != nil {
		t.Fatal(err)
	}
	_, err := c.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String("site")})
	wantAPICode(t, err, "NoSuchBucketPolicy")
	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::site/*"}]}`
	// A new bucket blocks public policies, as on AWS, until its public access block is removed.
	_, err = c.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("site"), Policy: aws.String(doc)})
	wantAPICode(t, err, "AccessDenied")
	if _, err := c.DeletePublicAccessBlock(ctx, &s3.DeletePublicAccessBlockInput{Bucket: aws.String("site")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("site"), Policy: aws.String(doc)}); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String("site")})
	if err != nil || aws.ToString(got.Policy) != doc {
		t.Fatalf("%+v %v", got, err)
	}
	status, err := c.GetBucketPolicyStatus(ctx, &s3.GetBucketPolicyStatusInput{Bucket: aws.String("site")})
	if err != nil || !aws.ToBool(status.PolicyStatus.IsPublic) {
		t.Fatalf("%+v %v", status, err)
	}
	_, err = c.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("site"), Policy: aws.String(strings.ReplaceAll(doc, "site/*", "other/*"))})
	wantAPICode(t, err, "MalformedPolicy")
	if _, err := c.DeleteBucketPolicy(ctx, &s3.DeleteBucketPolicyInput{Bucket: aws.String("site")}); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetBucketPolicyStatus(ctx, &s3.GetBucketPolicyStatusInput{Bucket: aws.String("site")})
	wantAPICode(t, err, "NoSuchBucketPolicy")
}

func TestSDKS3Cors(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("uploads")}); err != nil {
		t.Fatal(err)
	}
	_, err := c.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: aws.String("uploads")})
	wantAPICode(t, err, "NoSuchCORSConfiguration")
	if _, err := c.PutBucketCors(ctx, &s3.PutBucketCorsInput{Bucket: aws.String("uploads"), CORSConfiguration: &s3types.CORSConfiguration{
		CORSRules: []s3types.CORSRule{{AllowedOrigins: []string{"http://localhost:3000"}, AllowedMethods: []string{"GET", "PUT"},
			AllowedHeaders: []string{"*"}, ExposeHeaders: []string{"ETag"}, MaxAgeSeconds: aws.Int32(300)}},
	}}); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetBucketCors(ctx, &s3.GetBucketCorsInput{Bucket: aws.String("uploads")})
	if err != nil || len(got.CORSRules) != 1 || aws.ToInt32(got.CORSRules[0].MaxAgeSeconds) != 300 {
		t.Fatalf("%+v %v", got, err)
	}

	// A browser's preflight carries no credentials, and still reaches the bucket's rules.
	preflight := func(origin string) *http.Response {
		r, _ := http.NewRequestWithContext(ctx, "OPTIONS", nx.Endpoint+"/uploads/photo.jpg", nil)
		r.Header.Set("Origin", origin)
		r.Header.Set("Access-Control-Request-Method", "PUT")
		r.Header.Set("Access-Control-Request-Headers", "content-type,x-amz-date")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if resp := preflight("http://localhost:3000"); resp.StatusCode != 200 || resp.Header.Get("Access-Control-Allow-Origin") != "http://localhost:3000" ||
		resp.Header.Get("Access-Control-Allow-Headers") != "content-type, x-amz-date" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
	if resp := preflight("http://localhost:4000"); resp.StatusCode != 403 {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
	if _, err := c.DeleteBucketCors(ctx, &s3.DeleteBucketCorsInput{Bucket: aws.String("uploads")}); err != nil {
		t.Fatal(err)
	}
	if resp := preflight("http://localhost:3000"); resp.StatusCode != 403 {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
}

func TestSDKS3BucketSettings(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("vault")}); err != nil {
		t.Fatal(err)
	}
	enc, err := c.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: aws.String("vault")})
	if err != nil || enc.ServerSideEncryptionConfiguration.Rules[0].ApplyServerSideEncryptionByDefault.SSEAlgorithm != s3types.ServerSideEncryptionAes256 {
		t.Fatalf("%+v %v", enc, err)
	}
	const key = "arn:aws:kms:us-east-1:000000000000:key/vault"
	if _, err := c.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{Bucket: aws.String("vault"), ServerSideEncryptionConfiguration: &s3types.ServerSideEncryptionConfiguration{
		Rules: []s3types.ServerSideEncryptionRule{{ApplyServerSideEncryptionByDefault: &s3types.ServerSideEncryptionByDefault{
			SSEAlgorithm: s3types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(key)}, BucketKeyEnabled: aws.Bool(true)}},
	}}); err != nil {
		t.Fatal(err)
	}
	put, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("vault"), Key: aws.String("secret.txt"), Body: strings.NewReader("x")})
	if err != nil || put.ServerSideEncryption != s3types.ServerSideEncryptionAwsKms || aws.ToString(put.SSEKMSKeyId) != key {
		t.Fatalf("%+v %v", put, err)
	}
	if _, err := c.DeleteBucketEncryption(ctx, &s3.DeleteBucketEncryptionInput{Bucket: aws.String("vault")}); err != nil {
		t.Fatal(err)
	}

	own, err := c.GetBucketOwnershipControls(ctx, &s3.GetBucketOwnershipControlsInput{Bucket: aws.String("vault")})
	if err != nil || own.OwnershipControls.Rules[0].ObjectOwnership != s3types.ObjectOwnershipBucketOwnerEnforced {
		t.Fatalf("%+v %v", own, err)
	}
	if _, err := c.PutBucketOwnershipControls(ctx, &s3.PutBucketOwnershipControlsInput{Bucket: aws.String("vault"), OwnershipControls: &s3types.OwnershipControls{
		Rules: []s3types.OwnershipControlsRule{{ObjectOwnership: s3types.ObjectOwnershipObjectWriter}},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteBucketOwnershipControls(ctx, &s3.DeleteBucketOwnershipControlsInput{Bucket: aws.String("vault")}); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetBucketOwnershipControls(ctx, &s3.GetBucketOwnershipControlsInput{Bucket: aws.String("vault")})
	wantAPICode(t, err, "OwnershipControlsNotFoundError")

	block, err := c.GetPublicAccessBlock(ctx, &s3.GetPublicAccessBlockInput{Bucket: aws.String("vault")})
	if err != nil || !aws.ToBool(block.PublicAccessBlockConfiguration.BlockPublicAcls) || !aws.ToBool(block.PublicAccessBlockConfiguration.RestrictPublicBuckets) {
		t.Fatalf("%+v %v", block, err)
	}
	_, err = c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("vault"), Key: aws.String("open.txt"), Body: strings.NewReader("x"), ACL: s3types.ObjectCannedACLPublicRead})
	wantAPICode(t, err, "AccessDenied")
	if _, err := c.PutPublicAccessBlock(ctx, &s3.PutPublicAccessBlockInput{Bucket: aws.String("vault"), PublicAccessBlockConfiguration: &s3types.PublicAccessBlockConfiguration{
		BlockPublicPolicy: aws.Bool(true),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("vault"), Key: aws.String("open.txt"), Body: strings.NewReader("x"), ACL: s3types.ObjectCannedACLPublicRead}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeletePublicAccessBlock(ctx, &s3.DeletePublicAccessBlockInput{Bucket: aws.String("vault")}); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetPublicAccessBlock(ctx, &s3.GetPublicAccessBlockInput{Bucket: aws.String("vault")})
	wantAPICode(t, err, "NoSuchPublicAccessBlockConfiguration")
}

func TestSDKS3Lifecycle(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("logs")}); err != nil {
		t.Fatal(err)
	}
	_, err := c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("logs")})
	wantAPICode(t, err, "NoSuchLifecycleConfiguration")
	put, err := c.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{Bucket: aws.String("logs"), LifecycleConfiguration: &s3types.BucketLifecycleConfiguration{
		Rules: []s3types.LifecycleRule{
			{ID: aws.String("expire-logs"), Status: s3types.ExpirationStatusEnabled, Filter: &s3types.LifecycleRuleFilter{Prefix: aws.String("app/")},
				Expiration:                     &s3types.LifecycleExpiration{Days: aws.Int32(30)},
				Transitions:                    []s3types.Transition{{Days: aws.Int32(7), StorageClass: s3types.TransitionStorageClassGlacierIr}},
				AbortIncompleteMultipartUpload: &s3types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(2)}},
			{ID: aws.String("old-versions"), Status: s3types.ExpirationStatusEnabled, Filter: &s3types.LifecycleRuleFilter{},
				NoncurrentVersionExpiration: &s3types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(90), NewerNoncurrentVersions: aws.Int32(3)}},
		},
	}})
	if err != nil || put.TransitionDefaultMinimumObjectSize != s3types.TransitionDefaultMinimumObjectSizeAllStorageClasses128k {
		t.Fatalf("%+v %v", put, err)
	}
	got, err := c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("logs")})
	if err != nil || len(got.Rules) != 2 || aws.ToInt32(got.Rules[0].Expiration.Days) != 30 || aws.ToString(got.Rules[0].Filter.Prefix) != "app/" ||
		aws.ToInt32(got.Rules[1].NoncurrentVersionExpiration.NewerNoncurrentVersions) != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	_, err = c.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{Bucket: aws.String("logs"), LifecycleConfiguration: &s3types.BucketLifecycleConfiguration{
		Rules: []s3types.LifecycleRule{{Status: s3types.ExpirationStatusEnabled, Filter: &s3types.LifecycleRuleFilter{},
			Transitions: []s3types.Transition{{Days: aws.Int32(1), StorageClass: s3types.TransitionStorageClassStandardIa}}}},
	}})
	wantAPICode(t, err, "InvalidArgument")
	if _, err := c.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: aws.String("logs")}); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("logs")})
	wantAPICode(t, err, "NoSuchLifecycleConfiguration")
}

func TestSDKS3Acl(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("shared"), ObjectOwnership: s3types.ObjectOwnershipObjectWriter}); err != nil {
		t.Fatal(err)
	}
	acl, err := c.GetBucketAcl(ctx, &s3.GetBucketAclInput{Bucket: aws.String("shared")})
	if err != nil || len(acl.Grants) != 1 || acl.Grants[0].Permission != s3types.PermissionFullControl ||
		acl.Grants[0].Grantee.Type != s3types.TypeCanonicalUser || aws.ToString(acl.Grants[0].Grantee.ID) != aws.ToString(acl.Owner.ID) {
		t.Fatalf("%+v %v", acl, err)
	}
	owner := aws.ToString(acl.Owner.ID)
	_, err = c.PutBucketAcl(ctx, &s3.PutBucketAclInput{Bucket: aws.String("shared"), ACL: s3types.BucketCannedACLPublicRead})
	wantAPICode(t, err, "AccessDenied") // The public access block is on.
	if _, err := c.DeletePublicAccessBlock(ctx, &s3.DeletePublicAccessBlockInput{Bucket: aws.String("shared")}); err != nil {
		t.Fatal(err)
	}
	// An ACL sent as XML, with each grantee's xsi:type.
	if _, err := c.PutBucketAcl(ctx, &s3.PutBucketAclInput{Bucket: aws.String("shared"), AccessControlPolicy: &s3types.AccessControlPolicy{
		Owner: &s3types.Owner{ID: aws.String(owner)},
		Grants: []s3types.Grant{
			{Grantee: &s3types.Grantee{Type: s3types.TypeCanonicalUser, ID: aws.String(owner)}, Permission: s3types.PermissionFullControl},
			{Grantee: &s3types.Grantee{Type: s3types.TypeGroup, URI: aws.String("http://acs.amazonaws.com/groups/global/AllUsers")}, Permission: s3types.PermissionRead},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	acl, err = c.GetBucketAcl(ctx, &s3.GetBucketAclInput{Bucket: aws.String("shared")})
	if err != nil || len(acl.Grants) != 2 || acl.Grants[1].Grantee.Type != s3types.TypeGroup || acl.Grants[1].Permission != s3types.PermissionRead {
		t.Fatalf("%+v %v", acl, err)
	}

	if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("shared"), Key: aws.String("k"), Body: strings.NewReader("x")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutObjectAcl(ctx, &s3.PutObjectAclInput{Bucket: aws.String("shared"), Key: aws.String("k"), GrantRead: aws.String(`uri="http://acs.amazonaws.com/groups/global/AuthenticatedUsers"`)}); err != nil {
		t.Fatal(err)
	}
	objACL, err := c.GetObjectAcl(ctx, &s3.GetObjectAclInput{Bucket: aws.String("shared"), Key: aws.String("k")})
	if err != nil || len(objACL.Grants) != 1 || aws.ToString(objACL.Grants[0].Grantee.URI) != "http://acs.amazonaws.com/groups/global/AuthenticatedUsers" {
		t.Fatalf("%+v %v", objACL, err)
	}
	_, err = c.PutObjectAcl(ctx, &s3.PutObjectAclInput{Bucket: aws.String("shared"), Key: aws.String("k"), GrantRead: aws.String(`id="not-an-id"`)})
	wantAPICode(t, err, "InvalidArgument")
}

func TestSDKS3BucketConfig(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	for _, name := range []string{"site", "site-logs"} {
		if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.PutBucketAccelerateConfiguration(ctx, &s3.PutBucketAccelerateConfigurationInput{Bucket: aws.String("site"),
		AccelerateConfiguration: &s3types.AccelerateConfiguration{Status: s3types.BucketAccelerateStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	accel, err := c.GetBucketAccelerateConfiguration(ctx, &s3.GetBucketAccelerateConfigurationInput{Bucket: aws.String("site")})
	if err != nil || accel.Status != s3types.BucketAccelerateStatusEnabled {
		t.Fatalf("%+v %v", accel, err)
	}
	if _, err := c.PutBucketRequestPayment(ctx, &s3.PutBucketRequestPaymentInput{Bucket: aws.String("site"),
		RequestPaymentConfiguration: &s3types.RequestPaymentConfiguration{Payer: s3types.PayerRequester}}); err != nil {
		t.Fatal(err)
	}
	payment, err := c.GetBucketRequestPayment(ctx, &s3.GetBucketRequestPaymentInput{Bucket: aws.String("site")})
	if err != nil || payment.Payer != s3types.PayerRequester {
		t.Fatalf("%+v %v", payment, err)
	}
	if _, err := c.PutBucketLogging(ctx, &s3.PutBucketLoggingInput{Bucket: aws.String("site"), BucketLoggingStatus: &s3types.BucketLoggingStatus{
		LoggingEnabled: &s3types.LoggingEnabled{TargetBucket: aws.String("site-logs"), TargetPrefix: aws.String("site/")},
	}}); err != nil {
		t.Fatal(err)
	}
	logging, err := c.GetBucketLogging(ctx, &s3.GetBucketLoggingInput{Bucket: aws.String("site")})
	if err != nil || aws.ToString(logging.LoggingEnabled.TargetBucket) != "site-logs" || aws.ToString(logging.LoggingEnabled.TargetPrefix) != "site/" {
		t.Fatalf("%+v %v", logging, err)
	}
	_, err = c.PutBucketLogging(ctx, &s3.PutBucketLoggingInput{Bucket: aws.String("site"), BucketLoggingStatus: &s3types.BucketLoggingStatus{
		LoggingEnabled: &s3types.LoggingEnabled{TargetBucket: aws.String("nowhere"), TargetPrefix: aws.String("")},
	}})
	wantAPICode(t, err, "InvalidTargetBucketForLogging")
	if _, err := c.PutBucketLogging(ctx, &s3.PutBucketLoggingInput{Bucket: aws.String("site"), BucketLoggingStatus: &s3types.BucketLoggingStatus{}}); err != nil {
		t.Fatal(err)
	}
	if logging, _ := c.GetBucketLogging(ctx, &s3.GetBucketLoggingInput{Bucket: aws.String("site")}); logging.LoggingEnabled != nil {
		t.Fatalf("%+v", logging.LoggingEnabled)
	}
}

func TestSDKS3Website(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("www")}); err != nil {
		t.Fatal(err)
	}
	_, err := c.GetBucketWebsite(ctx, &s3.GetBucketWebsiteInput{Bucket: aws.String("www")})
	wantAPICode(t, err, "NoSuchWebsiteConfiguration")
	if _, err := c.PutBucketWebsite(ctx, &s3.PutBucketWebsiteInput{Bucket: aws.String("www"), WebsiteConfiguration: &s3types.WebsiteConfiguration{
		IndexDocument: &s3types.IndexDocument{Suffix: aws.String("index.html")}, ErrorDocument: &s3types.ErrorDocument{Key: aws.String("404.html")},
	}}); err != nil {
		t.Fatal(err)
	}
	site, err := c.GetBucketWebsite(ctx, &s3.GetBucketWebsiteInput{Bucket: aws.String("www")})
	if err != nil || aws.ToString(site.IndexDocument.Suffix) != "index.html" || aws.ToString(site.ErrorDocument.Key) != "404.html" {
		t.Fatalf("%+v %v", site, err)
	}
	if _, err := c.DeletePublicAccessBlock(ctx, &s3.DeletePublicAccessBlockInput{Bucket: aws.String("www")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("www"), Policy: aws.String(
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::www/*"}]}`)}); err != nil {
		t.Fatal(err)
	}
	for key, body := range map[string]string{"index.html": "<h1>home</h1>", "404.html": "not here"} {
		if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("www"), Key: aws.String(key), Body: strings.NewReader(body),
			ContentType: aws.String("text/html")}); err != nil {
			t.Fatal(err)
		}
	}
	// A browser visits anonymously, naming the bucket in the website host.
	visit := func(path string) (int, string, string) {
		r, _ := http.NewRequestWithContext(ctx, "GET", nx.Endpoint+path, nil)
		r.Host = "www.s3-website.nexus.localhost"
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), string(data)
	}
	if status, typ, body := visit("/"); status != 200 || typ != "text/html" || body != "<h1>home</h1>" {
		t.Fatalf("%d %s %q", status, typ, body)
	}
	if status, _, body := visit("/nowhere"); status != 404 || body != "not here" {
		t.Fatalf("%d %q", status, body)
	}
	if _, err := c.DeleteBucketWebsite(ctx, &s3.DeleteBucketWebsiteInput{Bucket: aws.String("www")}); err != nil {
		t.Fatal(err)
	}
	if status, _, body := visit("/"); status != 404 || !strings.Contains(body, "NoSuchWebsiteConfiguration") {
		t.Fatalf("%d %q", status, body)
	}
}

func TestSDKS3ObjectLock(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("vault"), ObjectLockEnabledForBucket: aws.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{Bucket: aws.String("vault"), ObjectLockConfiguration: &s3types.ObjectLockConfiguration{
		ObjectLockEnabled: s3types.ObjectLockEnabledEnabled,
		Rule:              &s3types.ObjectLockRule{DefaultRetention: &s3types.DefaultRetention{Mode: s3types.ObjectLockRetentionModeGovernance, Days: aws.Int32(1)}},
	}}); err != nil {
		t.Fatal(err)
	}
	lock, err := c.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String("vault")})
	if err != nil || aws.ToInt32(lock.ObjectLockConfiguration.Rule.DefaultRetention.Days) != 1 {
		t.Fatalf("%+v %v", lock, err)
	}
	put, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("vault"), Key: aws.String("record"), Body: strings.NewReader("x"),
		ObjectLockLegalHoldStatus: s3types.ObjectLockLegalHoldStatusOn, ChecksumAlgorithm: s3types.ChecksumAlgorithmCrc32})
	if err != nil {
		t.Fatal(err)
	}
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("vault"), Key: aws.String("record")})
	if err != nil || head.ObjectLockMode != s3types.ObjectLockModeGovernance || head.ObjectLockLegalHoldStatus != s3types.ObjectLockLegalHoldStatusOn ||
		head.ObjectLockRetainUntilDate == nil {
		t.Fatalf("%+v %v", head, err)
	}
	retention, err := c.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{Bucket: aws.String("vault"), Key: aws.String("record")})
	if err != nil || retention.Retention.Mode != s3types.ObjectLockRetentionModeGovernance {
		t.Fatalf("%+v %v", retention, err)
	}
	hold, err := c.GetObjectLegalHold(ctx, &s3.GetObjectLegalHoldInput{Bucket: aws.String("vault"), Key: aws.String("record")})
	if err != nil || hold.LegalHold.Status != s3types.ObjectLockLegalHoldStatusOn {
		t.Fatalf("%+v %v", hold, err)
	}
	// The legal hold stops deletion even with a bypass, until it's lifted.
	_, err = c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("vault"), Key: aws.String("record"), VersionId: put.VersionId, BypassGovernanceRetention: aws.Bool(true)})
	wantAPICode(t, err, "AccessDenied")
	if _, err := c.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{Bucket: aws.String("vault"), Key: aws.String("record"),
		LegalHold: &s3types.ObjectLockLegalHold{Status: s3types.ObjectLockLegalHoldStatusOff}}); err != nil {
		t.Fatal(err)
	}
	_, err = c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("vault"), Key: aws.String("record"), VersionId: put.VersionId})
	wantAPICode(t, err, "AccessDenied") // Governance retention still applies.
	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("vault"), Key: aws.String("record"), VersionId: put.VersionId,
		BypassGovernanceRetention: aws.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	again, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("vault"), Key: aws.String("record"), Body: strings.NewReader("y"),
		ObjectLockMode: s3types.ObjectLockModeCompliance, ObjectLockRetainUntilDate: &until, ChecksumAlgorithm: s3types.ChecksumAlgorithmCrc32})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{Bucket: aws.String("vault"), Key: aws.String("record"), BypassGovernanceRetention: aws.Bool(true),
		Retention: &s3types.ObjectLockRetention{Mode: s3types.ObjectLockRetentionModeGovernance, RetainUntilDate: &until}})
	wantAPICode(t, err, "AccessDenied") // Compliance mode can't be weakened.
	_, err = c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("vault"), Key: aws.String("record"), VersionId: again.VersionId, BypassGovernanceRetention: aws.Bool(true)})
	wantAPICode(t, err, "AccessDenied")
}

func TestSDKS3Notifications(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c, q := s3ClientIn(nx.Endpoint, "us-east-1"), client(nx.Endpoint)
	queue, err := q.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("uploads")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("inbox")}); err != nil {
		t.Fatal(err)
	}
	// A queue that doesn't exist isn't a valid destination.
	config := func(arn string) *s3types.NotificationConfiguration {
		return &s3types.NotificationConfiguration{QueueConfigurations: []s3types.QueueConfiguration{{
			Id: aws.String("new-uploads"), QueueArn: aws.String(arn), Events: []s3types.Event{"s3:ObjectCreated:*"},
			Filter: &s3types.NotificationConfigurationFilter{Key: &s3types.S3KeyFilter{FilterRules: []s3types.FilterRule{{Name: s3types.FilterRuleNamePrefix, Value: aws.String("in/")}}}},
		}}}
	}
	_, err = c.PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{Bucket: aws.String("inbox"),
		NotificationConfiguration: config("arn:aws:sqs:us-east-1:000000000000:missing")})
	wantAPICode(t, err, "InvalidArgument")
	if _, err := c.PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{Bucket: aws.String("inbox"),
		NotificationConfiguration: config("arn:aws:sqs:us-east-1:000000000000:uploads")}); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetBucketNotificationConfiguration(ctx, &s3.GetBucketNotificationConfigurationInput{Bucket: aws.String("inbox")})
	if err != nil || len(got.QueueConfigurations) != 1 || aws.ToString(got.QueueConfigurations[0].Id) != "new-uploads" {
		t.Fatalf("%+v %v", got, err)
	}
	for _, key := range []string{"in/report.csv", "elsewhere.csv"} {
		if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("inbox"), Key: aws.String(key), Body: strings.NewReader("a,b")}); err != nil {
			t.Fatal(err)
		}
	}
	// The queue gets S3's test event, then the upload's event, through the event bus.
	var bodies []string
	for deadline := time.Now().Add(5 * time.Second); len(bodies) < 2 && time.Now().Before(deadline); {
		out, err := q.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: queue.QueueUrl, MaxNumberOfMessages: 10, WaitTimeSeconds: 1})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range out.Messages {
			bodies = append(bodies, aws.ToString(m.Body))
		}
	}
	if len(bodies) != 2 || !strings.Contains(bodies[0], `"Event":"s3:TestEvent"`) || !strings.Contains(bodies[1], `"eventName":"ObjectCreated:Put"`) ||
		!strings.Contains(bodies[1], `"key":"in/report.csv"`) || !strings.Contains(bodies[1], `"configurationId":"new-uploads"`) {
		t.Fatalf("%q", bodies)
	}
}

func TestSDKS3Replication(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	for _, name := range []string{"primary", "backup"} {
		if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(name),
			VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.PutBucketReplication(ctx, &s3.PutBucketReplicationInput{Bucket: aws.String("primary"), ReplicationConfiguration: &s3types.ReplicationConfiguration{
		Role: aws.String("arn:aws:iam::000000000000:role/replication"),
		Rules: []s3types.ReplicationRule{{ID: aws.String("all"), Status: s3types.ReplicationRuleStatusEnabled, Priority: aws.Int32(1),
			Filter:                  &s3types.ReplicationRuleFilter{Prefix: aws.String("")},
			DeleteMarkerReplication: &s3types.DeleteMarkerReplication{Status: s3types.DeleteMarkerReplicationStatusEnabled},
			Destination:             &s3types.Destination{Bucket: aws.String("arn:aws:s3:::backup")}}},
	}}); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetBucketReplication(ctx, &s3.GetBucketReplicationInput{Bucket: aws.String("primary")})
	if err != nil || aws.ToString(got.ReplicationConfiguration.Rules[0].ID) != "all" {
		t.Fatalf("%+v %v", got, err)
	}
	put, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("primary"), Key: aws.String("doc.txt"), Body: strings.NewReader("copy me")})
	if err != nil {
		t.Fatal(err)
	}
	// Replication is asynchronous: the event bus copies the version shortly after.
	var replica *s3.GetObjectOutput
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if replica, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("backup"), Key: aws.String("doc.txt")}); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(replica.Body)
	if string(data) != "copy me" || aws.ToString(replica.VersionId) != aws.ToString(put.VersionId) || replica.ReplicationStatus != s3types.ReplicationStatusReplica {
		t.Fatalf("%q %+v", data, replica)
	}
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("primary"), Key: aws.String("doc.txt")})
	if err != nil || head.ReplicationStatus != s3types.ReplicationStatusCompleted {
		t.Fatalf("%+v %v", head, err)
	}
	if _, err := c.DeleteBucketReplication(ctx, &s3.DeleteBucketReplicationInput{Bucket: aws.String("primary")}); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetBucketReplication(ctx, &s3.GetBucketReplicationInput{Bucket: aws.String("primary")})
	wantAPICode(t, err, "ReplicationConfigurationNotFoundError")
}

func TestSDKS3ObjectAttributesAndRestore(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("archive")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("archive"), Key: aws.String("2019.tar"), Body: strings.NewReader("old data"),
		StorageClass: s3types.StorageClassGlacier}); err != nil {
		t.Fatal(err)
	}
	attrs, err := c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{Bucket: aws.String("archive"), Key: aws.String("2019.tar"),
		ObjectAttributes: []s3types.ObjectAttributes{s3types.ObjectAttributesObjectSize, s3types.ObjectAttributesStorageClass, s3types.ObjectAttributesEtag}})
	if err != nil || aws.ToInt64(attrs.ObjectSize) != 8 || attrs.StorageClass != s3types.StorageClassGlacier || aws.ToString(attrs.ETag) == "" {
		t.Fatalf("%+v %v", attrs, err)
	}
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("archive"), Key: aws.String("2019.tar")})
	wantAPICode(t, err, "InvalidObjectState")
	// A restore starts, and finishes later, as on AWS.
	if _, err := c.RestoreObject(ctx, &s3.RestoreObjectInput{Bucket: aws.String("archive"), Key: aws.String("2019.tar"), RestoreRequest: &s3types.RestoreRequest{
		Days: aws.Int32(1), GlacierJobParameters: &s3types.GlacierJobParameters{Tier: s3types.TierExpedited}}}); err != nil {
		t.Fatal(err)
	}
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("archive"), Key: aws.String("2019.tar")})
	if err != nil || aws.ToString(head.Restore) != `ongoing-request="true"` {
		t.Fatalf("%+v %v", head, err)
	}
	_, err = c.RestoreObject(ctx, &s3.RestoreObjectInput{Bucket: aws.String("archive"), Key: aws.String("2019.tar"), RestoreRequest: &s3types.RestoreRequest{Days: aws.Int32(1)}})
	wantAPICode(t, err, "RestoreAlreadyInProgress")
}

func TestSDKS3BucketConfigurations(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	b := aws.String("insights")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: b}); err != nil {
		t.Fatal(err)
	}
	id := aws.String("weekly")
	steps := []func() error{
		func() error {
			_, err := c.PutBucketAnalyticsConfiguration(ctx, &s3.PutBucketAnalyticsConfigurationInput{Bucket: b, Id: id, AnalyticsConfiguration: &s3types.AnalyticsConfiguration{
				Id: id, StorageClassAnalysis: &s3types.StorageClassAnalysis{}}})
			return err
		},
		func() error {
			_, err := c.PutBucketInventoryConfiguration(ctx, &s3.PutBucketInventoryConfigurationInput{Bucket: b, Id: id, InventoryConfiguration: &s3types.InventoryConfiguration{
				Id: id, IsEnabled: aws.Bool(true), IncludedObjectVersions: s3types.InventoryIncludedObjectVersionsCurrent,
				Schedule:    &s3types.InventorySchedule{Frequency: s3types.InventoryFrequencyWeekly},
				Destination: &s3types.InventoryDestination{S3BucketDestination: &s3types.InventoryS3BucketDestination{Bucket: aws.String("arn:aws:s3:::insights"), Format: s3types.InventoryFormatCsv}},
			}})
			return err
		},
		func() error {
			_, err := c.PutBucketMetricsConfiguration(ctx, &s3.PutBucketMetricsConfigurationInput{Bucket: b, Id: id, MetricsConfiguration: &s3types.MetricsConfiguration{Id: id}})
			return err
		},
		func() error {
			_, err := c.PutBucketIntelligentTieringConfiguration(ctx, &s3.PutBucketIntelligentTieringConfigurationInput{Bucket: b, Id: id,
				IntelligentTieringConfiguration: &s3types.IntelligentTieringConfiguration{Id: id, Status: s3types.IntelligentTieringStatusEnabled,
					Tierings: []s3types.Tiering{{AccessTier: s3types.IntelligentTieringAccessTierArchiveAccess, Days: aws.Int32(90)}}}})
			return err
		},
	}
	for _, step := range steps {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	analytics, err := c.GetBucketAnalyticsConfiguration(ctx, &s3.GetBucketAnalyticsConfigurationInput{Bucket: b, Id: id})
	if err != nil || aws.ToString(analytics.AnalyticsConfiguration.Id) != "weekly" {
		t.Fatalf("%+v %v", analytics, err)
	}
	inventory, err := c.GetBucketInventoryConfiguration(ctx, &s3.GetBucketInventoryConfigurationInput{Bucket: b, Id: id})
	if err != nil || inventory.InventoryConfiguration.Schedule.Frequency != s3types.InventoryFrequencyWeekly {
		t.Fatalf("%+v %v", inventory, err)
	}
	metrics, err := c.GetBucketMetricsConfiguration(ctx, &s3.GetBucketMetricsConfigurationInput{Bucket: b, Id: id})
	if err != nil || aws.ToString(metrics.MetricsConfiguration.Id) != "weekly" {
		t.Fatalf("%+v %v", metrics, err)
	}
	tiering, err := c.GetBucketIntelligentTieringConfiguration(ctx, &s3.GetBucketIntelligentTieringConfigurationInput{Bucket: b, Id: id})
	if err != nil || aws.ToInt32(tiering.IntelligentTieringConfiguration.Tierings[0].Days) != 90 {
		t.Fatalf("%+v %v", tiering, err)
	}
	la, err := c.ListBucketAnalyticsConfigurations(ctx, &s3.ListBucketAnalyticsConfigurationsInput{Bucket: b})
	if err != nil || len(la.AnalyticsConfigurationList) != 1 {
		t.Fatalf("%+v %v", la, err)
	}
	li, err := c.ListBucketInventoryConfigurations(ctx, &s3.ListBucketInventoryConfigurationsInput{Bucket: b})
	if err != nil || len(li.InventoryConfigurationList) != 1 {
		t.Fatalf("%+v %v", li, err)
	}
	lm, err := c.ListBucketMetricsConfigurations(ctx, &s3.ListBucketMetricsConfigurationsInput{Bucket: b})
	if err != nil || len(lm.MetricsConfigurationList) != 1 {
		t.Fatalf("%+v %v", lm, err)
	}
	lt, err := c.ListBucketIntelligentTieringConfigurations(ctx, &s3.ListBucketIntelligentTieringConfigurationsInput{Bucket: b})
	if err != nil || len(lt.IntelligentTieringConfigurationList) != 1 {
		t.Fatalf("%+v %v", lt, err)
	}
	if _, err := c.DeleteBucketAnalyticsConfiguration(ctx, &s3.DeleteBucketAnalyticsConfigurationInput{Bucket: b, Id: id}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteBucketInventoryConfiguration(ctx, &s3.DeleteBucketInventoryConfigurationInput{Bucket: b, Id: id}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteBucketMetricsConfiguration(ctx, &s3.DeleteBucketMetricsConfigurationInput{Bucket: b, Id: id}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteBucketIntelligentTieringConfiguration(ctx, &s3.DeleteBucketIntelligentTieringConfigurationInput{Bucket: b, Id: id}); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetBucketMetricsConfiguration(ctx, &s3.GetBucketMetricsConfigurationInput{Bucket: b, Id: id})
	wantAPICode(t, err, "NoSuchConfiguration")
}

func TestSDKS3Annotations(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	b, k := aws.String("labelled"), aws.String("photo.jpg")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: b}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: b, Key: k, Body: strings.NewReader("jpeg")}); err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string]string{"caption": "A lighthouse at dusk", "labels": `["sea","sky"]`} {
		out, err := c.PutObjectAnnotation(ctx, &s3.PutObjectAnnotationInput{Bucket: b, Key: k, AnnotationName: aws.String(name),
			AnnotationPayload: strings.NewReader(payload)})
		if err != nil || aws.ToString(out.AnnotationName) != name || aws.ToString(out.ETag) == "" {
			t.Fatalf("%+v %v", out, err)
		}
	}
	got, err := c.GetObjectAnnotation(ctx, &s3.GetObjectAnnotationInput{Bucket: b, Key: k, AnnotationName: aws.String("caption"), ChecksumMode: s3types.ChecksumModeEnabled})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(got.AnnotationPayload)
	if string(data) != "A lighthouse at dusk" || aws.ToString(got.ChecksumCRC64NVME) == "" {
		t.Fatalf("%q %+v", data, got)
	}
	list, err := c.ListObjectAnnotations(ctx, &s3.ListObjectAnnotationsInput{Bucket: b, Key: k, MaxAnnotationResults: aws.Int32(1)})
	if err != nil || len(list.Annotations) != 1 || aws.ToString(list.Annotations[0].AnnotationName) != "caption" || aws.ToString(list.NextContinuationToken) == "" {
		t.Fatalf("%+v %v", list, err)
	}
	list, err = c.ListObjectAnnotations(ctx, &s3.ListObjectAnnotationsInput{Bucket: b, Key: k, ContinuationToken: list.NextContinuationToken})
	if err != nil || len(list.Annotations) != 1 || aws.ToString(list.Annotations[0].AnnotationName) != "labels" || aws.ToInt64(list.Annotations[0].Size) != 13 {
		t.Fatalf("%+v %v", list, err)
	}
	if _, err := c.DeleteObjectAnnotation(ctx, &s3.DeleteObjectAnnotationInput{Bucket: b, Key: k, AnnotationName: aws.String("labels")}); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetObjectAnnotation(ctx, &s3.GetObjectAnnotationInput{Bucket: b, Key: k, AnnotationName: aws.String("labels")})
	wantAPICode(t, err, "NoSuchAnnotation")
	_, err = c.PutObjectAnnotation(ctx, &s3.PutObjectAnnotationInput{Bucket: b, Key: k, AnnotationName: aws.String("aws-reserved"), AnnotationPayload: strings.NewReader("x")})
	wantAPICode(t, err, "InvalidAnnotationName")
}

func TestSDKS3AbacEncryptionAndTorrent(t *testing.T) {
	nx := nexustest.Start(t)
	ctx := context.Background()
	c := s3ClientIn(nx.Endpoint, "us-east-1")
	b, k := aws.String("governed"), aws.String("dataset.csv")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: b}); err != nil {
		t.Fatal(err)
	}
	// With ABAC on, bucket tags can't be changed through the bucket tagging API.
	if _, err := c.PutBucketAbac(ctx, &s3.PutBucketAbacInput{Bucket: b, AbacStatus: &s3types.AbacStatus{Status: s3types.BucketAbacStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	abac, err := c.GetBucketAbac(ctx, &s3.GetBucketAbacInput{Bucket: b})
	if err != nil || abac.AbacStatus.Status != s3types.BucketAbacStatusEnabled {
		t.Fatalf("%+v %v", abac, err)
	}
	_, err = c.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: b, Tagging: &s3types.Tagging{TagSet: []s3types.Tag{{Key: aws.String("team"), Value: aws.String("a")}}}})
	wantAPICode(t, err, "InvalidRequest")

	// An SSE-S3 object moves to a KMS key without being rewritten.
	put, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: b, Key: k, Body: strings.NewReader("id,value\n1,2\n")})
	if err != nil {
		t.Fatal(err)
	}
	const key = "arn:aws:kms:us-east-1:000000000000:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	if _, err := c.UpdateObjectEncryption(ctx, &s3.UpdateObjectEncryptionInput{Bucket: b, Key: k,
		ObjectEncryption: &s3types.ObjectEncryptionMemberSSEKMS{Value: s3types.SSEKMSEncryption{KMSKeyArn: aws.String(key)}}}); err != nil {
		t.Fatal(err)
	}
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: b, Key: k})
	if err != nil || head.ServerSideEncryption != s3types.ServerSideEncryptionAwsKms || aws.ToString(head.SSEKMSKeyId) != key || aws.ToString(head.ETag) != aws.ToString(put.ETag) {
		t.Fatalf("%+v %v", head, err)
	}

	// The torrent describes the object as one file in 256 KiB pieces.
	torrent, err := c.GetObjectTorrent(ctx, &s3.GetObjectTorrentInput{Bucket: b, Key: k})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(torrent.Body)
	if !strings.HasPrefix(string(data), "d4:infod6:lengthi13e4:name11:dataset.csv12:piece lengthi262144e6:pieces20:") {
		t.Fatalf("%q", data)
	}
}
