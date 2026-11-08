// Package dynamodbstreams implements the DynamoDB Streams API. It reads the change records
// the DynamoDB service writes, so it keeps no data of its own.
//
// Known gaps, so the level for these operations is partial: each stream has a single shard
// that never splits, and the 1 MB limit on a GetRecords response isn't applied.
package dynamodbstreams

import (
	"context"
	_ "embed" // For conformance.json.
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodbstreams/api"
)

const (
	// Name is how this service reports itself. It differs from the signing name, which it
	// shares with DynamoDB.
	Name             = "dynamodbstreams"
	iteratorLifetime = 15 * time.Minute
	maxRecords       = 1000
	maxList          = 100
)

//go:embed conformance.json
var conformanceJSON []byte

var implemented = kernel.MustLevels(conformanceJSON)

// Service is the DynamoDB Streams service.
type Service struct {
	gen.Unimplemented
	tables *dynamodb.Service
	clock  clock.Clock
	ops    map[string]awsjson.Operation
}

// New returns a DynamoDB Streams service that reads the streams of tables.
func New(tables *dynamodb.Service) *Service { return &Service{tables: tables} }

// Descriptor reports the conformance level of every operation in the API.
func (s *Service) Descriptor() kernel.ServiceDescriptor {
	levels := map[string]kernel.Level{}
	for name := range gen.Operations(s) {
		levels[name] = kernel.LevelNone
		if level, ok := implemented[name]; ok {
			levels[name] = level
		}
	}
	return kernel.ServiceDescriptor{Name: Name, Operations: levels}
}

// Start keeps the clock. DynamoDB owns the data.
func (s *Service) Start(_ context.Context, k kernel.Kernel) error {
	s.clock, s.ops = k.Clock, gen.Operations(s)
	return nil
}

// Stop has nothing to release.
func (s *Service) Stop(context.Context) error { return nil }

// Health reports DynamoDB's health, because this service reads its data.
func (s *Service) Health(ctx context.Context) error { return s.tables.Health(ctx) }

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	awsjson.Serve(w, r, gen.TargetPrefix, s.ops)
}

func validation(format string, args ...any) *awserr.Error {
	return &awserr.Error{Type: "com.amazon.coral.validate#ValidationException", Status: http.StatusBadRequest, Message: fmt.Sprintf(format, args...)}
}

// sequence formats a sequence number the way DynamoDB Streams does: a long run of digits.
func sequence(n int64) string { return fmt.Sprintf("%021d", n) }

// shardID names a stream's one shard.
func shardID(st dynamodb.Stream) string {
	return fmt.Sprintf("shardId-%020d-%08x", st.Created.UnixMilli(), st.ID)
}

func (s *Service) stream(ctx context.Context, arn string) (dynamodb.Stream, error) {
	st, err := s.tables.StreamByARN(ctx, arn)
	if errors.Is(err, dynamodb.ErrNoStream) {
		return st, gen.NewResourceNotFoundExceptionError("Requested resource not found: Stream: " + arn + " not found")
	}
	return st, err
}

func checkLimit(limit *int32, max int) (int, error) {
	if limit == nil {
		return max, nil
	}
	if *limit < 1 || int(*limit) > max {
		return 0, validation("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value less than or equal to %d and greater than or equal to 1", *limit, max)
	}
	return int(*limit), nil
}

// ListStreams lists the caller's streams, optionally only one table's, in creation order.
func (s *Service) ListStreams(ctx context.Context, in *gen.ListStreamsInput) (*gen.ListStreamsOutput, error) {
	limit, err := checkLimit(in.Limit, maxList)
	if err != nil {
		return nil, err
	}
	var after int64
	if in.ExclusiveStartStreamArn != "" {
		st, err := s.stream(ctx, in.ExclusiveStartStreamArn)
		if err != nil {
			return nil, err
		}
		after = st.ID
	}
	streams, err := s.tables.StreamsOf(ctx, in.TableName, after, limit+1)
	if err != nil {
		return nil, err
	}
	out := &gen.ListStreamsOutput{}
	for i, st := range streams {
		if i == limit {
			out.LastEvaluatedStreamArn = streams[i-1].ARN
			break
		}
		out.Streams = append(out.Streams, gen.Stream{StreamArn: st.ARN, StreamLabel: st.Label, TableName: st.TableName})
	}
	return out, nil
}

// DescribeStream describes a stream and its shard.
func (s *Service) DescribeStream(ctx context.Context, in *gen.DescribeStreamInput) (*gen.DescribeStreamOutput, error) {
	if _, err := checkLimit(in.Limit, maxList); err != nil {
		return nil, err
	}
	st, err := s.stream(ctx, in.StreamArn)
	if err != nil {
		return nil, err
	}
	first, last, err := s.tables.StreamBounds(ctx, st.ID)
	if err != nil {
		return nil, err
	}
	created := awsjson.Time{Time: st.Created}
	d := &gen.StreamDescription{
		StreamArn: st.ARN, StreamLabel: st.Label, StreamViewType: st.ViewType, TableName: st.TableName,
		StreamStatus: "ENABLED", CreationRequestDateTime: &created,
	}
	_ = json.Unmarshal(st.KeySchema, &d.KeySchema) // DynamoDB wrote it from the same shape.
	if !st.Enabled {
		d.StreamStatus = "DISABLED"
	}
	id := shardID(st)
	if in.ExclusiveStartShardId != id {
		r := &gen.SequenceNumberRange{StartingSequenceNumber: sequence(max(first, 1))}
		if !st.Enabled {
			r.EndingSequenceNumber = sequence(last)
		}
		d.Shards = []gen.Shard{{ShardId: id, SequenceNumberRange: r}}
	}
	return &gen.DescribeStreamOutput{StreamDescription: d}, nil
}

// iterator is a position in a shard. It's handed to clients as an opaque token.
type iterator struct {
	stream  string // The stream's ARN.
	after   int64  // Records after this sequence number come next.
	expires int64  // When the iterator stops working, in milliseconds since 1970.
}

func (it iterator) token() string {
	raw := it.stream + "|" + strconv.FormatInt(it.after, 10) + "|" + strconv.FormatInt(it.expires, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func parseIterator(token string) (iterator, error) {
	invalid := validation("Invalid ShardIterator")
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return iterator{}, invalid
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 3 {
		return iterator{}, invalid
	}
	after, err1 := strconv.ParseInt(parts[1], 10, 64)
	expires, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil {
		return iterator{}, invalid
	}
	return iterator{stream: parts[0], after: after, expires: expires}, nil
}

// GetShardIterator returns a position in a stream's shard to read from.
func (s *Service) GetShardIterator(ctx context.Context, in *gen.GetShardIteratorInput) (*gen.GetShardIteratorOutput, error) {
	st, err := s.stream(ctx, in.StreamArn)
	if err != nil {
		return nil, err
	}
	if in.ShardId != shardID(st) {
		return nil, gen.NewResourceNotFoundExceptionError("Requested resource not found: Shard does not exist")
	}
	first, last, err := s.tables.StreamBounds(ctx, st.ID)
	if err != nil {
		return nil, err
	}
	it := iterator{stream: st.ARN, expires: s.clock.Now().Add(iteratorLifetime).UnixMilli()}
	switch in.ShardIteratorType {
	case "TRIM_HORIZON":
		it.after = max(first-1, 0)
	case "LATEST":
		it.after = last
	case "AT_SEQUENCE_NUMBER", "AFTER_SEQUENCE_NUMBER":
		n, err := strconv.ParseInt(in.SequenceNumber, 10, 64)
		if err != nil || n < 1 {
			return nil, validation("Invalid SequenceNumber: %s", in.SequenceNumber)
		}
		if first > 0 && n < first {
			return nil, gen.NewTrimmedDataAccessExceptionError("The operation attempted to read past the oldest stream record in a shard.")
		}
		it.after = n
		if in.ShardIteratorType == "AT_SEQUENCE_NUMBER" {
			it.after = n - 1
		}
	default:
		return nil, validation("1 validation error detected: Value '%s' at 'shardIteratorType' failed to satisfy constraint: Member must satisfy enum value set: [AFTER_SEQUENCE_NUMBER, LATEST, AT_SEQUENCE_NUMBER, TRIM_HORIZON]", in.ShardIteratorType)
	}
	return &gen.GetShardIteratorOutput{ShardIterator: it.token()}, nil
}

// GetRecords reads records from a shard position and returns the next position. Once a
// turned-off stream has been read to its end, there's no next position.
func (s *Service) GetRecords(ctx context.Context, in *gen.GetRecordsInput) (*gen.GetRecordsOutput, error) {
	limit, err := checkLimit(in.Limit, maxRecords)
	if err != nil {
		return nil, err
	}
	it, err := parseIterator(in.ShardIterator)
	if err != nil {
		return nil, err
	}
	now := s.clock.Now()
	if now.UnixMilli() >= it.expires {
		return nil, gen.NewExpiredIteratorExceptionError(fmt.Sprintf("Iterator expired. The iterator was created at time %s while right now it is %s.",
			time.UnixMilli(it.expires).Add(-iteratorLifetime).UTC().Format(time.RFC1123), now.UTC().Format(time.RFC1123)))
	}
	st, err := s.stream(ctx, it.stream)
	if err != nil {
		return nil, err
	}
	events, err := s.tables.StreamEvents(ctx, st.ID, it.after, limit)
	if err != nil {
		return nil, err
	}
	out := &gen.GetRecordsOutput{}
	for _, e := range events {
		var r gen.Record
		_ = json.Unmarshal(e.Record, &r) // DynamoDB wrote it in this shape.
		r.Dynamodb.SequenceNumber = sequence(e.Seq)
		out.Records = append(out.Records, r)
		it.after = e.Seq
	}
	// Fewer records than asked for means the reader is at the end. A stream that's turned off
	// gets nothing new, so its shard is then closed.
	if st.Enabled || len(events) == limit {
		it.expires = now.Add(iteratorLifetime).UnixMilli()
		out.NextShardIterator = it.token()
	}
	return out, nil
}
