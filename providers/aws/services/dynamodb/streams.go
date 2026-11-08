package dynamodb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

// Streams keep a table's changes for 24 hours. A stream belongs to its table until the table
// deletes it or turns it off, then stays readable for the rest of that time.

const (
	streamRetention = 24 * time.Hour
	viewKeys        = "KEYS_ONLY"
	viewNew         = "NEW_IMAGE"
	viewOld         = "OLD_IMAGE"
	viewBoth        = "NEW_AND_OLD_IMAGES"
)

// streamRecord is a stored change, in the JSON shape of a DynamoDB Streams record. The
// sequence number is added when the record is read, because the database assigns it.
type streamRecord struct {
	AwsRegion    string          `json:"awsRegion"`
	Dynamodb     streamData      `json:"dynamodb"`
	EventID      string          `json:"eventID"`
	EventName    string          `json:"eventName"`
	EventSource  string          `json:"eventSource"`
	EventVersion string          `json:"eventVersion"`
	UserIdentity *streamIdentity `json:"userIdentity,omitempty"`
}

type streamData struct {
	ApproximateCreationDateTime awsjson.Time `json:"ApproximateCreationDateTime"`
	Keys                        attr.Item    `json:"Keys"`
	NewImage                    attr.Item    `json:"NewImage,omitempty"`
	OldImage                    attr.Item    `json:"OldImage,omitempty"`
	SizeBytes                   int64        `json:"SizeBytes"`
	StreamViewType              string       `json:"StreamViewType"`
}

// streamIdentity marks a change DynamoDB made itself, such as a TTL deletion.
type streamIdentity struct {
	PrincipalID string `json:"PrincipalId"`
	Type        string `json:"Type"`
}

func streamLabel(ms int64) string { return timeFromMillis(ms).Format("2006-01-02T15:04:05.000") }

func (t table) streamARN(label string) string { return t.arn() + "/stream/" + label }

// checkStreamSpec validates a StreamSpecification.
func checkStreamSpec(spec *gen.StreamSpecification) (enabled bool, view string, err error) {
	if spec == nil || spec.StreamEnabled == nil || !*spec.StreamEnabled {
		if spec != nil && spec.StreamViewType != "" {
			return false, "", validation("One or more parameter values were invalid: StreamViewType can't be set when StreamEnabled is false")
		}
		return false, "", nil
	}
	switch spec.StreamViewType {
	case viewKeys, viewNew, viewOld, viewBoth:
		return true, spec.StreamViewType, nil
	case "":
		return false, "", validation("One or more parameter values were invalid: StreamViewType must be set when StreamEnabled is true")
	}
	return false, "", validation("1 validation error detected: Value '%s' at 'streamSpecification.streamViewType' failed to satisfy constraint: Member must satisfy enum value set: [NEW_IMAGE, OLD_IMAGE, NEW_AND_OLD_IMAGES, KEYS_ONLY]", spec.StreamViewType)
}

type txLike interface {
	execer
	querier
}

// createStream starts a new stream for a table.
func createStream(ctx context.Context, x txLike, t *table, view string, now int64) error {
	keys, _ := json.Marshal(schemaOf(t.hash, t.rng)) // Key schemas always encode.
	var id int64
	err := x.QueryRowContext(ctx, `
		INSERT INTO streams (account, region, table_name, table_row, label, view_type, key_schema, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		t.account, t.region, t.name, t.rowID, streamLabel(now), view, string(keys), now).Scan(&id)
	if err != nil {
		return err
	}
	t.streamID, t.streamView = id, view
	_, err = x.ExecContext(ctx, `UPDATE tables SET stream_id = ?, stream_view = ? WHERE id = ?`, id, view, t.rowID)
	return err
}

// disableStream turns off a table's stream. Its records stay readable for 24 hours.
func disableStream(ctx context.Context, x execer, t *table, now int64) error {
	if _, err := x.ExecContext(ctx, `UPDATE streams SET disabled_at = ? WHERE id = ?`, now, t.streamID); err != nil {
		return err
	}
	t.streamID, t.streamView = 0, ""
	_, err := x.ExecContext(ctx, `UPDATE tables SET stream_id = 0, stream_view = '' WHERE id = ?`, t.rowID)
	return err
}

// recordChange adds a change to the table's stream, if it has one. A write that leaves the
// item as it was isn't recorded, as on AWS.
func recordChange(ctx context.Context, x execer, t table, old, item attr.Item, now time.Time, byTTL bool) error {
	if t.streamID == 0 || old == nil && item == nil || old != nil && item != nil && attr.Equal(attr.Value{M: old}, attr.Value{M: item}) {
		return nil
	}
	rec := streamRecord{AwsRegion: t.region, EventSource: "aws:dynamodb", EventVersion: "1.1", EventID: randomHex(16)}
	switch {
	case old == nil:
		rec.EventName = "INSERT"
		rec.Dynamodb.Keys = t.keyAttributes(item)
	case item == nil:
		rec.EventName = "REMOVE"
		rec.Dynamodb.Keys = t.keyAttributes(old)
	default:
		rec.EventName = "MODIFY"
		rec.Dynamodb.Keys = t.keyAttributes(item)
	}
	if t.streamView == viewNew || t.streamView == viewBoth {
		rec.Dynamodb.NewImage = item
	}
	if t.streamView == viewOld || t.streamView == viewBoth {
		rec.Dynamodb.OldImage = old
	}
	rec.Dynamodb.StreamViewType = t.streamView
	rec.Dynamodb.ApproximateCreationDateTime = awsjson.Time{Time: now.Truncate(time.Second)}
	rec.Dynamodb.SizeBytes = int64(attr.ItemSize(rec.Dynamodb.Keys) + attr.ItemSize(rec.Dynamodb.NewImage) + attr.ItemSize(rec.Dynamodb.OldImage))
	if byTTL {
		rec.UserIdentity = &streamIdentity{PrincipalID: "dynamodb.amazonaws.com", Type: "Service"}
	}
	raw, _ := json.Marshal(rec) // Attribute values always encode.
	_, err := x.ExecContext(ctx, `INSERT INTO stream_records (stream_id, created_at, record) VALUES (?, ?, ?)`, t.streamID, now.UnixMilli(), string(raw))
	return err
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand never fails.
	return hex.EncodeToString(b)
}

// pruneStreams removes records older than 24 hours, and streams turned off more than 24
// hours ago.
func (s *Service) pruneStreams(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-streamRetention).UnixMilli()
	for _, q := range []string{
		`DELETE FROM stream_records WHERE created_at <= ?`,
		`DELETE FROM streams WHERE disabled_at IS NOT NULL AND disabled_at <= ?`,
		`DELETE FROM stream_records WHERE stream_id NOT IN (SELECT id FROM streams) AND ? IS NOT NULL`,
	} {
		if _, err := s.db.ExecContext(ctx, q, cutoff); err != nil {
			return err
		}
	}
	return nil
}

// latestStream returns a table's most recent stream label, and whether that stream is on.
func latestStream(ctx context.Context, q querier, t table) (string, error) {
	var label string
	err := q.QueryRowContext(ctx, `SELECT label FROM streams WHERE table_row = ? ORDER BY id DESC LIMIT 1`, t.rowID).Scan(&label)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return label, err
}

// Stream describes one stream, for the DynamoDB Streams API.
type Stream struct {
	ID        int64
	ARN       string
	Label     string
	TableName string
	ViewType  string
	Created   time.Time
	Enabled   bool
	KeySchema json.RawMessage // A list of KeySchemaElement, in the API's JSON shape.
}

// ErrNoStream is returned for a stream ARN that names no stream the caller can read.
var ErrNoStream = errors.New("no such stream")

const streamColumns = `id, account, region, table_name, label, view_type, key_schema, created_at, disabled_at IS NULL`

func scanStream(row scanner) (Stream, error) {
	var st Stream
	var account, region, keys string
	var created int64
	err := row.Scan(&st.ID, &account, &region, &st.TableName, &st.Label, &st.ViewType, &keys, &created, &st.Enabled)
	st.KeySchema, st.Created = json.RawMessage(keys), timeFromMillis(created)
	st.ARN = table{name: st.TableName, account: account, region: region}.streamARN(st.Label)
	return st, err
}

// StreamsOf lists the caller's streams in creation order, optionally only one table's,
// starting after the stream with ID after.
func (s *Service) StreamsOf(ctx context.Context, tableName string, after int64, limit int) ([]Stream, error) {
	account, region := scope(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT `+streamColumns+` FROM streams
		WHERE account = ? AND region = ? AND (? = '' OR table_name = ?) AND id > ? ORDER BY id LIMIT ?`,
		account, region, tableName, tableName, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Stream
	for rows.Next() {
		st, _ := scanStream(rows) // The columns always fit.
		out = append(out, st)
	}
	return out, rows.Err()
}

// StreamByARN finds a stream in the caller's account and region.
func (s *Service) StreamByARN(ctx context.Context, arn string) (Stream, error) {
	account, region := scope(ctx)
	rest, ok := strings.CutPrefix(arn, "arn:aws:dynamodb:"+region+":"+account+":table/")
	name, label, found := strings.Cut(rest, "/stream/")
	if !ok || !found {
		return Stream{}, ErrNoStream
	}
	st, err := scanStream(s.db.QueryRowContext(ctx, `SELECT `+streamColumns+` FROM streams WHERE account = ? AND region = ? AND table_name = ? AND label = ?`,
		account, region, name, label))
	if errors.Is(err, sql.ErrNoRows) {
		return Stream{}, ErrNoStream
	}
	return st, err
}

// StreamEvent is one stored stream record and its sequence number.
type StreamEvent struct {
	Seq    int64
	Record json.RawMessage
}

// StreamEvents returns up to limit records of a stream after sequence number after.
func (s *Service) StreamEvents(ctx context.Context, stream, after int64, limit int) ([]StreamEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT seq, record FROM stream_records WHERE stream_id = ? AND seq > ? ORDER BY seq LIMIT ?`, stream, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StreamEvent
	for rows.Next() {
		var e StreamEvent
		var raw string
		_ = rows.Scan(&e.Seq, &raw) // The columns are NOT NULL.
		e.Record = json.RawMessage(raw)
		out = append(out, e)
	}
	return out, rows.Err()
}

// StreamBounds returns the first and last sequence numbers a stream holds, or zeros if it
// holds none, and the oldest sequence number still kept across all streams.
func (s *Service) StreamBounds(ctx context.Context, stream int64) (first, last int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(seq), 0), COALESCE(MAX(seq), 0) FROM stream_records WHERE stream_id = ?`, stream).Scan(&first, &last)
	return first, last, err
}
