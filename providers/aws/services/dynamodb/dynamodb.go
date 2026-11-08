// Package dynamodb implements the behavior of Amazon DynamoDB on top of the shared kernel.
//
// Known gaps, so the level for these operations is partial: no secondary indexes, streams,
// TTL or tags yet, and the legacy parameters that predate expressions, such as Expected
// and KeyConditions, are rejected. Unsupported inputs return a clear error.
package dynamodb

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed" // For conformance.json.
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"regexp"
	"slices"
	"strconv"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

const (
	maxListTables = 100
	payPerRequest = "PAY_PER_REQUEST"
	provisioned   = "PROVISIONED"
	statusActive  = "ACTIVE"
)

var validTableName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{3,255}$`)

var migrations = []string{`
CREATE TABLE tables (
	id INTEGER PRIMARY KEY,
	account TEXT NOT NULL,
	region TEXT NOT NULL,
	name TEXT NOT NULL,
	table_id TEXT NOT NULL,
	hash_key TEXT NOT NULL,
	hash_type TEXT NOT NULL,
	range_key TEXT NOT NULL,
	range_type TEXT NOT NULL,
	billing_mode TEXT NOT NULL,
	read_units INTEGER NOT NULL,
	write_units INTEGER NOT NULL,
	deletion_protection INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	UNIQUE (account, region, name)
);
CREATE TABLE items (
	table_id INTEGER NOT NULL REFERENCES tables (id) ON DELETE CASCADE,
	hk BLOB NOT NULL,
	rk BLOB NOT NULL,
	segment INTEGER NOT NULL,
	size INTEGER NOT NULL,
	item TEXT NOT NULL,
	PRIMARY KEY (table_id, hk, rk)
) WITHOUT ROWID;
`, `
ALTER TABLE tables ADD COLUMN indexes TEXT NOT NULL DEFAULT '[]';
CREATE TABLE index_items (
	table_id INTEGER NOT NULL REFERENCES tables (id) ON DELETE CASCADE,
	idx TEXT NOT NULL,
	hk BLOB NOT NULL,
	rk BLOB NOT NULL,
	thk BLOB NOT NULL,
	trk BLOB NOT NULL,
	segment INTEGER NOT NULL,
	PRIMARY KEY (table_id, idx, hk, rk, thk, trk)
) WITHOUT ROWID;
CREATE INDEX index_items_by_item ON index_items (table_id, thk, trk);
`, `
CREATE TABLE transaction_tokens (
	account TEXT NOT NULL,
	region TEXT NOT NULL,
	token TEXT NOT NULL,
	request TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (account, region, token)
) WITHOUT ROWID;
CREATE INDEX transaction_tokens_by_age ON transaction_tokens (created_at);
`, scheduler.Migration + `
ALTER TABLE tables ADD COLUMN ttl_attribute TEXT NOT NULL DEFAULT '';
ALTER TABLE tables ADD COLUMN tags TEXT NOT NULL DEFAULT '{}';
ALTER TABLE items ADD COLUMN expires INTEGER;
CREATE INDEX items_by_expiry ON items (expires) WHERE expires IS NOT NULL;
`, `
ALTER TABLE tables ADD COLUMN stream_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tables ADD COLUMN stream_view TEXT NOT NULL DEFAULT '';
CREATE TABLE streams (
	id INTEGER PRIMARY KEY,
	account TEXT NOT NULL,
	region TEXT NOT NULL,
	table_name TEXT NOT NULL,
	table_row INTEGER NOT NULL,
	label TEXT NOT NULL,
	view_type TEXT NOT NULL,
	key_schema TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	disabled_at INTEGER
);
CREATE INDEX streams_by_table ON streams (account, region, table_name);
CREATE TABLE stream_records (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	stream_id INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	record TEXT NOT NULL
);
CREATE INDEX stream_records_by_stream ON stream_records (stream_id, seq);
CREATE INDEX stream_records_by_age ON stream_records (created_at);
`, `
CREATE TABLE backups (
	id INTEGER PRIMARY KEY,
	account TEXT NOT NULL,
	region TEXT NOT NULL,
	arn TEXT NOT NULL UNIQUE,
	name TEXT NOT NULL,
	table_name TEXT NOT NULL,
	table_uuid TEXT NOT NULL,
	settings TEXT NOT NULL,
	item_count INTEGER NOT NULL,
	size INTEGER NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX backups_by_account ON backups (account, region, created_at);
CREATE TABLE backup_items (
	backup_id INTEGER NOT NULL REFERENCES backups (id) ON DELETE CASCADE,
	item TEXT NOT NULL
);
CREATE INDEX backup_items_by_backup ON backup_items (backup_id);
ALTER TABLE tables ADD COLUMN pitr_days INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tables ADD COLUMN pitr_since INTEGER NOT NULL DEFAULT 0;
CREATE TABLE item_history (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	table_id INTEGER NOT NULL,
	hk BLOB NOT NULL,
	rk BLOB NOT NULL,
	at INTEGER NOT NULL,
	item TEXT
);
CREATE INDEX item_history_by_key ON item_history (table_id, hk, rk, seq);
CREATE INDEX item_history_by_time ON item_history (table_id, at);
`, `
ALTER TABLE tables ADD COLUMN policy TEXT NOT NULL DEFAULT '';
ALTER TABLE tables ADD COLUMN policy_revision TEXT NOT NULL DEFAULT '';
ALTER TABLE tables ADD COLUMN insights TEXT NOT NULL DEFAULT '{}';
`, `
ALTER TABLE tables ADD COLUMN global TEXT NOT NULL DEFAULT '{}';
`, `
ALTER TABLE tables ADD COLUMN vectors TEXT NOT NULL DEFAULT '[]';
`}

//go:embed conformance.json
var conformanceJSON []byte

// implemented holds the operations declared in conformance.json. Every other operation answers
// with a "not implemented" error from gen.Unimplemented. CI checks the file against this code.
var implemented = kernel.MustLevels(conformanceJSON)

// Service is the DynamoDB service.
type Service struct {
	gen.Unimplemented
	db    *sql.DB
	clock clock.Clock
	ops   map[string]awsjson.Operation
}

// New returns a DynamoDB service, ready to be started.
func New() *Service { return &Service{} }

// Descriptor reports the conformance level of every operation in the API.
func (s *Service) Descriptor() kernel.ServiceDescriptor {
	levels := map[string]kernel.Level{}
	for name := range gen.Operations(s) {
		levels[name] = kernel.LevelNone
		if level, ok := implemented[name]; ok {
			levels[name] = level
		}
	}
	return kernel.ServiceDescriptor{Name: gen.SigningName, Operations: levels}
}

// Start opens this service's database and brings its schema up to date.
func (s *Service) Start(ctx context.Context, k kernel.Kernel) error {
	db, err := k.Store.Open(gen.SigningName)
	if err != nil {
		return err
	}
	if err := store.Migrate(ctx, db, migrations); err != nil {
		return err
	}
	s.db, s.clock, s.ops = db, k.Clock, gen.Operations(s)
	k.Scheduler.Register(db)
	k.Scheduler.Handle(expireTimerKind, s.expireItems)
	return store.InTx(ctx, db, func(tx *sql.Tx) error {
		return scheduler.Ensure(ctx, tx, scheduler.Timer{Kind: expireTimerKind, Key: "all", At: k.Clock.Now().Add(expireEvery), Every: expireEvery})
	})
}

// Stop has nothing to release, because the kernel owns the database.
func (s *Service) Stop(context.Context) error { return nil }

// Health reports whether the database is reachable.
func (s *Service) Health(ctx context.Context) error { return s.db.PingContext(ctx) }

// checksummed buffers a response so its CRC32 can go in the X-Amz-Crc32 header, which
// DynamoDB sends and some SDKs check.
type checksummed struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *checksummed) Header() http.Header         { return c.header }
func (c *checksummed) WriteHeader(status int)      { c.status = status }
func (c *checksummed) Write(b []byte) (int, error) { return c.body.Write(b) }

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := &checksummed{header: w.Header(), status: http.StatusOK}
	awsjson.Serve(c, r.WithContext(context.WithValue(r.Context(), hostKey{}, r.Host)), gen.TargetPrefix, s.ops)
	w.Header().Set("X-Amz-Crc32", strconv.FormatUint(uint64(crc32.ChecksumIEEE(c.body.Bytes())), 10))
	w.WriteHeader(c.status)
	_, _ = w.Write(c.body.Bytes()) // A failed write means the client has gone away.
}

// validation returns DynamoDB's error for a request it won't accept.
func validation(format string, args ...any) *awserr.Error {
	return &awserr.Error{Type: "com.amazon.coral.validate#ValidationException", Status: http.StatusBadRequest, Message: fmt.Sprintf(format, args...)}
}

// toValidation reports attribute and expression errors as validation errors, and passes
// any other error through.
func toValidation(err error) error {
	var a *attr.Error
	if errors.As(err, &a) {
		return validation("%s", a.Message)
	}
	return err
}

func scope(ctx context.Context) (account, region string) {
	p := kernel.PrincipalFrom(ctx).Scope
	return p.Get("account"), p.Get("region")
}

// key is one key attribute of a table.
type key struct{ name, kind string }

// table is a table's settings.
type table struct {
	rowID              int64
	name, id           string
	hash, rng          key // rng.name is empty if the table has no sort key.
	billing            string
	readUnits          int64
	writeUnits         int64
	deletionProtection bool
	created            int64
	account, region    string
	indexes            []index
	ttl                string // The TTL attribute, or empty if TTL is off.
	tags               map[string]string
	streamID           int64             // The enabled stream, or 0.
	streamView         string            // Its view type.
	pitrDays           int64             // The point-in-time recovery period, or 0 if it's off.
	pitrSince          int64             // When point-in-time recovery was turned on, in milliseconds.
	policy, revision   string            // The resource policy and its revision, or empty.
	insights           map[string]string // Contributor Insights modes, by index name ("" for the table).
	global             globalGroup       // The global table the table is a replica of, if any.
	vectors            []vectorIndex
}

func (t table) arn() string {
	return "arn:aws:dynamodb:" + t.region + ":" + t.account + ":table/" + t.name
}

func checkTableName(name string) error {
	if !validTableName.MatchString(name) {
		return validation("1 validation error detected: Value '%s' at 'tableName' failed to satisfy constraint: Member must satisfy regular expression pattern: [a-zA-Z0-9_.-]+ and have length between 3 and 255", name)
	}
	return nil
}

func notFound(name string) error {
	return gen.NewResourceNotFoundExceptionError("Requested resource not found: Table: " + name + " not found")
}

const tableColumns = `id, name, table_id, hash_key, hash_type, range_key, range_type, billing_mode, read_units, write_units, deletion_protection, created_at, account, region, indexes, ttl_attribute, tags, stream_id, stream_view, pitr_days, pitr_since, policy, policy_revision, insights, global, vectors`

type scanner interface{ Scan(dest ...any) error }

func scanTable(row scanner) (table, error) {
	var t table
	var indexes, tags, insights, global, vectors string
	err := row.Scan(&t.rowID, &t.name, &t.id, &t.hash.name, &t.hash.kind, &t.rng.name, &t.rng.kind,
		&t.billing, &t.readUnits, &t.writeUnits, &t.deletionProtection, &t.created, &t.account, &t.region, &indexes, &t.ttl, &tags, &t.streamID, &t.streamView, &t.pitrDays, &t.pitrSince, &t.policy, &t.revision, &insights, &global, &vectors)
	_ = json.Unmarshal([]byte(indexes), &t.indexes) // This package wrote both.
	_ = json.Unmarshal([]byte(tags), &t.tags)
	_ = json.Unmarshal([]byte(insights), &t.insights)
	_ = json.Unmarshal([]byte(global), &t.global)
	_ = json.Unmarshal([]byte(vectors), &t.vectors)
	return t, err
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// findTable reads a table's settings.
func findTable(ctx context.Context, q querier, account, region, name string) (table, error) {
	return scanTable(q.QueryRowContext(ctx, `SELECT `+tableColumns+` FROM tables WHERE account = ? AND region = ? AND name = ?`, account, region, name))
}

// lookup finds a table in the caller's account and region.
func lookup(ctx context.Context, q querier, name string) (table, error) {
	if err := checkTableName(name); err != nil {
		return table{}, err
	}
	account, region := scope(ctx)
	t, err := findTable(ctx, q, account, region, name)
	if errors.Is(err, sql.ErrNoRows) {
		return table{}, notFound(name)
	}
	return t, err
}

// checkBilling validates the billing mode and throughput, returning the stored settings.
func checkBilling(mode string, pt *gen.ProvisionedThroughput) (string, int64, int64, error) {
	switch mode {
	case "", provisioned:
		if pt == nil || pt.ReadCapacityUnits == nil || pt.WriteCapacityUnits == nil {
			return "", 0, 0, validation("One or more parameter values were invalid: ReadCapacityUnits and WriteCapacityUnits must both be specified when BillingMode is PROVISIONED")
		}
		if *pt.ReadCapacityUnits < 1 || *pt.WriteCapacityUnits < 1 {
			return "", 0, 0, validation("One or more parameter values were invalid: ReadCapacityUnits and WriteCapacityUnits must both be at least 1")
		}
		return provisioned, *pt.ReadCapacityUnits, *pt.WriteCapacityUnits, nil
	case payPerRequest:
		if pt != nil {
			return "", 0, 0, validation("One or more parameter values were invalid: Neither ReadCapacityUnits nor WriteCapacityUnits can be specified when BillingMode is PAY_PER_REQUEST")
		}
		return payPerRequest, 0, 0, nil
	}
	return "", 0, 0, validation("1 validation error detected: Value '%s' at 'billingMode' failed to satisfy constraint: Member must satisfy enum value set: [PROVISIONED, PAY_PER_REQUEST]", mode)
}

// checkUnsupportedTableOptions rejects table features this build doesn't have, because
// accepting them silently would change how the application behaves.
func checkUnsupportedTableOptions(in *gen.CreateTableInput) error {
	switch {
	case in.GlobalTableSourceArn != "" || in.GlobalTableSettingsReplicationMode != "":
		return awserr.Unsupported("Creating replicas with CreateTable")
	}
	return nil
}

// CreateTable creates a table. It's active at once.
func (s *Service) CreateTable(ctx context.Context, in *gen.CreateTableInput) (*gen.CreateTableOutput, error) {
	if err := checkTableName(in.TableName); err != nil {
		return nil, err
	}
	if err := checkUnsupportedTableOptions(in); err != nil {
		return nil, err
	}
	types, err := attributeTypes(in.AttributeDefinitions)
	if err != nil {
		return nil, err
	}
	hash, rng, err := keySchema(in.KeySchema, types)
	if err != nil {
		return nil, err
	}
	billing, readUnits, writeUnits, err := checkBilling(in.BillingMode, in.ProvisionedThroughput)
	if err != nil {
		return nil, err
	}
	account, region := scope(ctx)
	t := table{
		name: in.TableName, id: uuid(), hash: hash, rng: rng, billing: billing, readUnits: readUnits, writeUnits: writeUnits,
		deletionProtection: in.DeletionProtectionEnabled != nil && *in.DeletionProtectionEnabled,
		created:            s.clock.Now().UnixMilli(), account: account, region: region,
	}
	if t.indexes, err = buildIndexes(t, types, in.GlobalSecondaryIndexes, in.LocalSecondaryIndexes); err != nil {
		return nil, err
	}
	if err := checkDefinitionsUsed(types, t); err != nil {
		return nil, err
	}
	if t.vectors, err = buildVectorIndexes(in.VectorIndexes); err != nil {
		return nil, err
	}
	if err := checkVectorIndexes(t); err != nil {
		return nil, err
	}
	if in.ResourcePolicy != "" {
		if err := checkPolicy(in.ResourcePolicy); err != nil {
			return nil, err
		}
	}
	if t.tags, err = addTags(nil, in.Tags); err != nil {
		return nil, err
	}
	streamOn, view, err := checkStreamSpec(in.StreamSpecification)
	if err != nil {
		return nil, err
	}
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		inserted, err := insertTable(ctx, tx, &t)
		if err == nil && !inserted {
			return gen.NewResourceInUseExceptionError("Table already exists: " + in.TableName)
		}
		if err == nil && in.ResourcePolicy != "" {
			_, err = s.storePolicy(ctx, tx, t, in.ResourcePolicy)
		}
		if err != nil || !streamOn {
			return err
		}
		return createStream(ctx, tx, &t, view, t.created)
	})
	if err != nil {
		return nil, err
	}
	st := tableStats{}
	if streamOn {
		st.streamLabel = streamLabel(t.created)
	}
	return &gen.CreateTableOutput{TableDescription: describe(t, st)}, nil
}

// insertTable stores a new table's settings and sets its row ID. It reports false, changing
// nothing, if the caller already has a table with that name.
func insertTable(ctx context.Context, tx *sql.Tx, t *table) (bool, error) {
	err := tx.QueryRowContext(ctx, `
		INSERT INTO tables (account, region, name, table_id, hash_key, hash_type, range_key, range_type, billing_mode, read_units, write_units, deletion_protection, created_at, indexes, tags, vectors)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (account, region, name) DO NOTHING RETURNING id`,
		t.account, t.region, t.name, t.id, t.hash.name, t.hash.kind, t.rng.name, t.rng.kind, t.billing, t.readUnits, t.writeUnits,
		t.deletionProtection, t.created, mustJSON(t.indexes), tagsJSON(t.tags), vectorsJSON(t.vectors)).Scan(&t.rowID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// uuid returns a random version 4 UUID, the form of a table ID.
func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand never fails.
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// mustJSON encodes index settings, which always encode.
func mustJSON(v []index) string {
	if v == nil {
		v = []index{}
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

func describe(t table, st tableStats) *gen.TableDescription {
	created := awsjson.Time{Time: timeFromMillis(t.created)}
	// The attribute definitions are every key attribute of the table and its indexes, once each.
	var defs []gen.AttributeDefinition
	keys := slices.Concat(t.keys())
	for _, ix := range t.indexes {
		keys = append(keys, ix.keys()...)
	}
	for _, k := range keys {
		if !slices.ContainsFunc(defs, func(d gen.AttributeDefinition) bool { return d.AttributeName == k.name }) {
			defs = append(defs, gen.AttributeDefinition{AttributeName: k.name, AttributeType: k.kind})
		}
	}
	out := &gen.TableDescription{
		AttributeDefinitions: defs, KeySchema: schemaOf(t.hash, t.rng), CreationDateTime: &created,
		DeletionProtectionEnabled: &t.deletionProtection, ItemCount: &st.count, TableSizeBytes: &st.size,
		ProvisionedThroughput: &gen.ProvisionedThroughputDescription{
			ReadCapacityUnits: &t.readUnits, WriteCapacityUnits: &t.writeUnits, NumberOfDecreasesToday: new(int64),
		},
		TableArn: t.arn(), TableId: t.id, TableName: t.name, TableStatus: statusActive,
	}
	if t.billing == payPerRequest {
		out.BillingModeSummary = &gen.BillingModeSummary{BillingMode: payPerRequest, LastUpdateToPayPerRequestDateTime: &created}
	}
	describeIndexes(out, t, st)
	describeVectors(out, t)
	if st.streamLabel != "" {
		out.LatestStreamLabel, out.LatestStreamArn = st.streamLabel, t.streamARN(st.streamLabel)
	}
	if t.streamID != 0 {
		enabled := true
		out.StreamSpecification = &gen.StreamSpecification{StreamEnabled: &enabled, StreamViewType: t.streamView}
	}
	if t.global.Version == versionCurrent {
		out.GlobalTableVersion = versionCurrent
		for _, region := range t.peers() {
			out.Replicas = append(out.Replicas, gen.ReplicaDescription{RegionName: region, ReplicaStatus: statusActive})
		}
	}
	return out
}

// DescribeTable returns a table's settings, with its current item count and size.
func (s *Service) DescribeTable(ctx context.Context, in *gen.DescribeTableInput) (*gen.DescribeTableOutput, error) {
	t, err := lookup(ctx, s.db, in.TableName)
	if err != nil {
		return nil, err
	}
	st, err := stats(ctx, s.db, t)
	if err != nil {
		return nil, err
	}
	return &gen.DescribeTableOutput{Table: describe(t, st)}, nil
}

// ListTables lists table names in order, in pages of at most Limit.
func (s *Service) ListTables(ctx context.Context, in *gen.ListTablesInput) (*gen.ListTablesOutput, error) {
	limit := maxListTables
	if in.Limit != nil {
		limit = int(*in.Limit)
		if limit < 1 || limit > maxListTables {
			return nil, validation("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value less than or equal to 100 and greater than or equal to 1", limit)
		}
	}
	names, err := s.tableNames(ctx, in.ExclusiveStartTableName, limit+1)
	if err != nil {
		return nil, err
	}
	out := &gen.ListTablesOutput{TableNames: names}
	if len(out.TableNames) > limit {
		out.TableNames = out.TableNames[:limit]
		out.LastEvaluatedTableName = out.TableNames[limit-1]
	}
	return out, nil
}

// tableNames returns up to limit names of the caller's tables after start, in order.
func (s *Service) tableNames(ctx context.Context, start string, limit int) ([]string, error) {
	account, region := scope(ctx)
	var encoded string
	err := s.db.QueryRowContext(ctx, `
		SELECT json_group_array(name) FROM (
			SELECT name FROM tables WHERE account = ? AND region = ? AND name > ? ORDER BY name LIMIT ?
		)`, account, region, start, limit).Scan(&encoded)
	if err != nil {
		return nil, err
	}
	var names []string
	_ = json.Unmarshal([]byte(encoded), &names) // SQLite produced this JSON from text values.
	return names, nil
}

// dropTable deletes a table and its data.
func (s *Service) dropTable(ctx context.Context, tx *sql.Tx, t table) error {
	if t.streamID != 0 {
		if err := disableStream(ctx, tx, &t, s.clock.Now().UnixMilli()); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM item_history WHERE table_id = ?`, t.rowID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM tables WHERE id = ?`, t.rowID)
	return err
}

// DeleteTable deletes a table and its items, unless deletion protection is on.
func (s *Service) DeleteTable(ctx context.Context, in *gen.DeleteTableInput) (*gen.DeleteTableOutput, error) {
	var out *gen.TableDescription
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		t, err := lookup(ctx, tx, in.TableName)
		if err != nil {
			return err
		}
		if t.deletionProtection {
			return validation("Resource cannot be deleted as it is currently protected against deletion. Disable deletion protection first.")
		}
		st, err := stats(ctx, tx, t)
		if err != nil {
			return err
		}
		if err := s.dropTable(ctx, tx, t); err != nil {
			return err
		}
		if err := leaveGroup(ctx, tx, t); err != nil {
			return err
		}
		out = describe(t, st)
		out.TableStatus = "DELETING"
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.DeleteTableOutput{TableDescription: out}, nil
}
