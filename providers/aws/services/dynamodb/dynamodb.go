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
	"strconv"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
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
	return nil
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
	awsjson.Serve(c, r, gen.TargetPrefix, s.ops)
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

const tableColumns = `id, name, table_id, hash_key, hash_type, range_key, range_type, billing_mode, read_units, write_units, deletion_protection, created_at, account, region`

type scanner interface{ Scan(dest ...any) error }

func scanTable(row scanner) (table, error) {
	var t table
	err := row.Scan(&t.rowID, &t.name, &t.id, &t.hash.name, &t.hash.kind, &t.rng.name, &t.rng.kind,
		&t.billing, &t.readUnits, &t.writeUnits, &t.deletionProtection, &t.created, &t.account, &t.region)
	return t, err
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// lookup finds a table in the caller's account and region.
func lookup(ctx context.Context, q querier, name string) (table, error) {
	if err := checkTableName(name); err != nil {
		return table{}, err
	}
	account, region := scope(ctx)
	t, err := scanTable(q.QueryRowContext(ctx, `SELECT `+tableColumns+` FROM tables WHERE account = ? AND region = ? AND name = ?`, account, region, name))
	if errors.Is(err, sql.ErrNoRows) {
		return table{}, notFound(name)
	}
	return t, err
}

// checkKeySchema validates a table's key schema against its attribute definitions.
func checkKeySchema(schema []gen.KeySchemaElement, defs []gen.AttributeDefinition) (hash, rng key, err error) {
	types := map[string]string{}
	for _, d := range defs {
		switch {
		case d.AttributeType != attr.S && d.AttributeType != attr.N && d.AttributeType != attr.B:
			return key{}, key{}, validation("1 validation error detected: Value '%s' at 'attributeDefinitions.member.attributeType' failed to satisfy constraint: Member must satisfy enum value set: [B, N, S]", d.AttributeType)
		case types[d.AttributeName] != "":
			return key{}, key{}, validation("Cannot have two attributes with the same name")
		}
		types[d.AttributeName] = d.AttributeType
	}
	switch {
	case len(schema) == 0 || len(schema) > 2:
		return key{}, key{}, validation("1 validation error detected: Value at 'keySchema' failed to satisfy constraint: Member must have length less than or equal to 2 and greater than or equal to 1")
	case schema[0].KeyType != "HASH":
		return key{}, key{}, validation("Invalid KeySchema: The first KeySchemaElement is not a HASH key type")
	case len(schema) == 2 && schema[1].KeyType != "RANGE":
		return key{}, key{}, validation("Invalid KeySchema: The second KeySchemaElement is not a RANGE key type")
	case len(schema) == 2 && schema[0].AttributeName == schema[1].AttributeName:
		return key{}, key{}, validation("Both the Hash Key and the Range Key element in the KeySchema have the same name")
	}
	for _, k := range schema {
		if types[k.AttributeName] == "" {
			return key{}, key{}, validation("One or more parameter values were invalid: Some index key attributes are not defined in AttributeDefinitions. Keys: [%s], AttributeDefinitions: %v", k.AttributeName, names(defs))
		}
	}
	if len(defs) != len(schema) {
		return key{}, key{}, validation("One or more parameter values were invalid: Number of attributes in KeySchema does not exactly match number of attributes defined in AttributeDefinitions")
	}
	hash = key{schema[0].AttributeName, types[schema[0].AttributeName]}
	if len(schema) == 2 {
		rng = key{schema[1].AttributeName, types[schema[1].AttributeName]}
	}
	return hash, rng, nil
}

func names(defs []gen.AttributeDefinition) []string {
	out := make([]string, len(defs))
	for i, d := range defs {
		out[i] = d.AttributeName
	}
	return out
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
	case len(in.GlobalSecondaryIndexes) > 0 || len(in.LocalSecondaryIndexes) > 0:
		return awserr.Unsupported("Secondary indexes")
	case in.StreamSpecification != nil && in.StreamSpecification.StreamEnabled != nil && *in.StreamSpecification.StreamEnabled:
		return awserr.Unsupported("DynamoDB Streams")
	case len(in.Tags) > 0:
		return awserr.Unsupported("Table tags")
	case len(in.VectorIndexes) > 0:
		return awserr.Unsupported("Vector indexes")
	case in.ResourcePolicy != "":
		return awserr.Unsupported("Resource policies")
	case in.GlobalTableSourceArn != "" || in.GlobalTableSettingsReplicationMode != "":
		return awserr.Unsupported("Global tables")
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
	hash, rng, err := checkKeySchema(in.KeySchema, in.AttributeDefinitions)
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
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO tables (account, region, name, table_id, hash_key, hash_type, range_key, range_type, billing_mode, read_units, write_units, deletion_protection, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (account, region, name) DO NOTHING`,
		account, region, t.name, t.id, hash.name, hash.kind, rng.name, rng.kind, billing, readUnits, writeUnits, t.deletionProtection, t.created)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports this.
		return nil, gen.NewResourceInUseExceptionError("Table already exists: " + in.TableName)
	}
	return &gen.CreateTableOutput{TableDescription: describe(t, 0, 0)}, nil
}

// uuid returns a random version 4 UUID, the form of a table ID.
func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand never fails.
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func describe(t table, count, size int64) *gen.TableDescription {
	created := awsjson.Time{Time: timeFromMillis(t.created)}
	defs := []gen.AttributeDefinition{{AttributeName: t.hash.name, AttributeType: t.hash.kind}}
	schema := []gen.KeySchemaElement{{AttributeName: t.hash.name, KeyType: "HASH"}}
	if t.rng.name != "" {
		defs = append(defs, gen.AttributeDefinition{AttributeName: t.rng.name, AttributeType: t.rng.kind})
		schema = append(schema, gen.KeySchemaElement{AttributeName: t.rng.name, KeyType: "RANGE"})
	}
	out := &gen.TableDescription{
		AttributeDefinitions: defs, KeySchema: schema, CreationDateTime: &created,
		DeletionProtectionEnabled: &t.deletionProtection, ItemCount: &count, TableSizeBytes: &size,
		ProvisionedThroughput: &gen.ProvisionedThroughputDescription{
			ReadCapacityUnits: &t.readUnits, WriteCapacityUnits: &t.writeUnits, NumberOfDecreasesToday: new(int64),
		},
		TableArn: t.arn(), TableId: t.id, TableName: t.name, TableStatus: statusActive,
	}
	if t.billing == payPerRequest {
		out.BillingModeSummary = &gen.BillingModeSummary{BillingMode: payPerRequest, LastUpdateToPayPerRequestDateTime: &created}
	}
	return out
}

// DescribeTable returns a table's settings, with its current item count and size.
func (s *Service) DescribeTable(ctx context.Context, in *gen.DescribeTableInput) (*gen.DescribeTableOutput, error) {
	t, err := lookup(ctx, s.db, in.TableName)
	if err != nil {
		return nil, err
	}
	var count, size int64
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size), 0) FROM items WHERE table_id = ?`, t.rowID).Scan(&count, &size)
	if err != nil {
		return nil, err
	}
	return &gen.DescribeTableOutput{Table: describe(t, count, size)}, nil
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
		var count, size int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size), 0) FROM items WHERE table_id = ?`, t.rowID).Scan(&count, &size); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tables WHERE id = ?`, t.rowID); err != nil {
			return err
		}
		out = describe(t, count, size)
		out.TableStatus = "DELETING"
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.DeleteTableOutput{TableDescription: out}, nil
}
