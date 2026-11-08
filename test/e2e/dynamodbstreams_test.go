package e2e

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodbstreams"
	streamtypes "github.com/aws/aws-sdk-go-v2/service/dynamodbstreams/types"

	"github.com/jyotipmishra/nexusstack/internal/nexustest"
)

func TestSDKDynamoDBStreams(t *testing.T) {
	nx := nexustest.Start(t)
	c, ctx := dynamoClient(nx.Endpoint), context.Background()
	streams := dynamodbstreams.New(dynamodbstreams.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(nx.Endpoint),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), Retryer: aws.NopRetryer{},
	})
	created, err := c.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:            aws.String("orders"),
		AttributeDefinitions: []ddbtypes.AttributeDefinition{{AttributeName: aws.String("id"), AttributeType: ddbtypes.ScalarAttributeTypeS}},
		KeySchema:            []ddbtypes.KeySchemaElement{{AttributeName: aws.String("id"), KeyType: ddbtypes.KeyTypeHash}},
		BillingMode:          ddbtypes.BillingModePayPerRequest,
		StreamSpecification:  &ddbtypes.StreamSpecification{StreamEnabled: aws.Bool(true), StreamViewType: ddbtypes.StreamViewTypeNewAndOldImages},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, update := range []string{"1", "2"} {
		if _, err := c.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("orders"), Item: map[string]ddbtypes.AttributeValue{"id": s("o1"), "v": n(update)}}); err != nil {
			t.Fatal(err)
		}
	}

	list, err := streams.ListStreams(ctx, &dynamodbstreams.ListStreamsInput{TableName: aws.String("orders")})
	if err != nil || len(list.Streams) != 1 || *list.Streams[0].StreamArn != *created.TableDescription.LatestStreamArn {
		t.Fatalf("ListStreams = %+v, %v", list, err)
	}
	desc, err := streams.DescribeStream(ctx, &dynamodbstreams.DescribeStreamInput{StreamArn: list.Streams[0].StreamArn})
	if err != nil || desc.StreamDescription.StreamStatus != streamtypes.StreamStatusEnabled || len(desc.StreamDescription.Shards) != 1 {
		t.Fatalf("DescribeStream = %+v, %v", desc, err)
	}
	it, err := streams.GetShardIterator(ctx, &dynamodbstreams.GetShardIteratorInput{
		StreamArn: list.Streams[0].StreamArn, ShardId: desc.StreamDescription.Shards[0].ShardId, ShardIteratorType: streamtypes.ShardIteratorTypeTrimHorizon,
	})
	if err != nil {
		t.Fatal(err)
	}
	records, err := streams.GetRecords(ctx, &dynamodbstreams.GetRecordsInput{ShardIterator: it.ShardIterator})
	if err != nil || len(records.Records) != 2 || records.NextShardIterator == nil {
		t.Fatalf("GetRecords = %+v, %v", records, err)
	}
	insert, modify := records.Records[0], records.Records[1]
	if insert.EventName != streamtypes.OperationTypeInsert || modify.EventName != streamtypes.OperationTypeModify ||
		modify.Dynamodb.OldImage["v"].(*streamtypes.AttributeValueMemberN).Value != "1" ||
		modify.Dynamodb.NewImage["v"].(*streamtypes.AttributeValueMemberN).Value != "2" || modify.Dynamodb.ApproximateCreationDateTime == nil {
		t.Fatalf("records = %+v %+v", insert, modify.Dynamodb)
	}
}
