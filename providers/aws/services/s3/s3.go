// Package s3 implements the behavior of Amazon S3 on top of the shared kernel.
//
// Bucket names are global, as on AWS: one account's bucket name can't be used by another,
// in any region. Each bucket lives in one region, and requests for it through another region
// are redirected, as AWS does.
//
// Object contents live in the kernel's blob store, named by their hash, and the database
// holds what refers to them. A blob is written before the metadata that names it, so a
// crash can leave an unreferenced blob but never metadata without its contents. Garbage
// collection removes unreferenced blobs.
package s3

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed" // For conformance.json.
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/blob"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/restxml"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const (
	// virtualHostSuffix is the host suffix of virtual-hosted-style requests, which name the
	// bucket in the host: photos.s3.nexus.localhost.
	virtualHostSuffix = ".s3.nexus.localhost"

	// maxObjectSize is the largest object a single PutObject can upload.
	maxObjectSize = 5 << 30

	gcTimerKind = "s3.collect-blobs"
	gcEvery     = time.Hour
	// gcMinAge keeps blobs that are being uploaded, which have no metadata yet.
	gcMinAge = time.Hour
)

var migrations = []string{`
CREATE TABLE buckets (
	name TEXT PRIMARY KEY,
	account TEXT NOT NULL,
	region TEXT NOT NULL,
	location TEXT NOT NULL,
	created INTEGER NOT NULL,
	ownership TEXT NOT NULL,
	acl TEXT NOT NULL,
	tags TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX buckets_by_account ON buckets (account, name);
`, scheduler.Migration + `
CREATE TABLE objects (
	id INTEGER PRIMARY KEY,
	bucket TEXT NOT NULL,
	key TEXT NOT NULL,
	version TEXT NOT NULL DEFAULT 'null',
	blob TEXT NOT NULL,
	size INTEGER NOT NULL,
	etag TEXT NOT NULL,
	modified INTEGER NOT NULL,
	content_type TEXT NOT NULL,
	headers TEXT NOT NULL DEFAULT '{}',
	metadata TEXT NOT NULL DEFAULT '{}',
	storage_class TEXT NOT NULL,
	checksum_algorithm TEXT NOT NULL DEFAULT '',
	checksum TEXT NOT NULL DEFAULT '',
	sse TEXT NOT NULL DEFAULT 'AES256',
	kms_key TEXT NOT NULL DEFAULT '',
	acl TEXT NOT NULL DEFAULT 'private',
	tags TEXT NOT NULL DEFAULT '[]',
	UNIQUE (bucket, key, version)
);
CREATE INDEX objects_by_blob ON objects (blob);
`, `
ALTER TABLE objects ADD COLUMN checksum_type TEXT NOT NULL DEFAULT 'FULL_OBJECT';
ALTER TABLE objects ADD COLUMN parts INTEGER NOT NULL DEFAULT 0;
CREATE TABLE object_parts (
	bucket TEXT NOT NULL,
	key TEXT NOT NULL,
	version TEXT NOT NULL,
	number INTEGER NOT NULL,
	blob TEXT NOT NULL,
	size INTEGER NOT NULL,
	etag TEXT NOT NULL,
	checksum TEXT NOT NULL,
	PRIMARY KEY (bucket, key, version, number)
) WITHOUT ROWID;
CREATE INDEX object_parts_by_blob ON object_parts (blob);
CREATE TABLE uploads (
	id TEXT PRIMARY KEY,
	bucket TEXT NOT NULL,
	key TEXT NOT NULL,
	initiated INTEGER NOT NULL,
	settings TEXT NOT NULL,
	checksum_algorithm TEXT NOT NULL,
	checksum_type TEXT NOT NULL
);
CREATE INDEX uploads_by_key ON uploads (bucket, key, initiated, id);
CREATE TABLE upload_parts (
	upload TEXT NOT NULL,
	number INTEGER NOT NULL,
	blob TEXT NOT NULL,
	size INTEGER NOT NULL,
	etag TEXT NOT NULL,
	checksum TEXT NOT NULL,
	modified INTEGER NOT NULL,
	PRIMARY KEY (upload, number)
) WITHOUT ROWID;
CREATE INDEX upload_parts_by_blob ON upload_parts (blob);
`, `
ALTER TABLE buckets ADD COLUMN versioning TEXT NOT NULL DEFAULT '';
ALTER TABLE objects ADD COLUMN seq INTEGER NOT NULL DEFAULT 0;
ALTER TABLE objects ADD COLUMN delete_marker INTEGER NOT NULL DEFAULT 0;
CREATE INDEX objects_by_seq ON objects (bucket, key, seq);
`, `
ALTER TABLE buckets ADD COLUMN policy TEXT NOT NULL DEFAULT '';
`, `
ALTER TABLE buckets ADD COLUMN cors TEXT NOT NULL DEFAULT '';
`, `
ALTER TABLE buckets ADD COLUMN sse TEXT NOT NULL DEFAULT 'AES256';
ALTER TABLE buckets ADD COLUMN sse_kms_key TEXT NOT NULL DEFAULT '';
ALTER TABLE buckets ADD COLUMN bucket_key INTEGER NOT NULL DEFAULT 0;
ALTER TABLE buckets ADD COLUMN blocked_encryption TEXT NOT NULL DEFAULT '';
ALTER TABLE buckets ADD COLUMN public_access INTEGER NOT NULL DEFAULT 15;
`, `
ALTER TABLE buckets ADD COLUMN lifecycle TEXT NOT NULL DEFAULT '';
ALTER TABLE buckets ADD COLUMN lifecycle_min_size TEXT NOT NULL DEFAULT '';
`, `
ALTER TABLE buckets ADD COLUMN accelerate TEXT NOT NULL DEFAULT '';
ALTER TABLE buckets ADD COLUMN request_payer TEXT NOT NULL DEFAULT 'BucketOwner';
ALTER TABLE buckets ADD COLUMN logging TEXT NOT NULL DEFAULT '';
`, `
ALTER TABLE buckets ADD COLUMN website TEXT NOT NULL DEFAULT '';
`, `
ALTER TABLE buckets ADD COLUMN object_lock TEXT NOT NULL DEFAULT '';
CREATE TABLE object_locks (
	bucket TEXT NOT NULL,
	key TEXT NOT NULL,
	version TEXT NOT NULL,
	mode TEXT NOT NULL,
	until INTEGER NOT NULL,
	legal_hold TEXT NOT NULL,
	PRIMARY KEY (bucket, key, version)
) WITHOUT ROWID;
`, events.Migration + `
ALTER TABLE buckets ADD COLUMN notification TEXT NOT NULL DEFAULT '';
`, `
ALTER TABLE buckets ADD COLUMN replication TEXT NOT NULL DEFAULT '';
CREATE TABLE object_replication (
	bucket TEXT NOT NULL,
	key TEXT NOT NULL,
	version TEXT NOT NULL,
	status TEXT NOT NULL,
	PRIMARY KEY (bucket, key, version)
) WITHOUT ROWID;
`, `
CREATE TABLE object_restores (
	bucket TEXT NOT NULL,
	key TEXT NOT NULL,
	version TEXT NOT NULL,
	ongoing INTEGER NOT NULL,
	days INTEGER NOT NULL,
	expiry INTEGER NOT NULL,
	PRIMARY KEY (bucket, key, version)
) WITHOUT ROWID;
`, `
CREATE TABLE bucket_configs (
	bucket TEXT NOT NULL,
	kind TEXT NOT NULL,
	id TEXT NOT NULL,
	config TEXT NOT NULL,
	PRIMARY KEY (bucket, kind, id)
) WITHOUT ROWID;
`, `
ALTER TABLE buckets ADD COLUMN abac TEXT NOT NULL DEFAULT 'Disabled';
CREATE TABLE object_annotations (
	bucket TEXT NOT NULL,
	key TEXT NOT NULL,
	version TEXT NOT NULL,
	name TEXT NOT NULL,
	blob TEXT NOT NULL,
	size INTEGER NOT NULL,
	etag TEXT NOT NULL,
	checksum_algorithm TEXT NOT NULL,
	checksum TEXT NOT NULL,
	modified INTEGER NOT NULL,
	PRIMARY KEY (bucket, key, version, name)
) WITHOUT ROWID;
`}

//go:embed conformance.json
var conformanceJSON []byte

// implemented holds the operations declared in conformance.json. Every other operation answers
// with a "not implemented" error from gen.Unimplemented. CI checks the file against this code.
var implemented = kernel.MustLevels(conformanceJSON)

// Service is the S3 service.
type Service struct {
	gen.Unimplemented
	db     *sql.DB
	clock  clock.Clock
	blobs  *blob.Store
	router *restxml.Router
	ops    map[string]restxml.Operation
	bus    *events.Bus
	// queues checks that a notification's destination queue exists. Without it, no
	// destination validates.
	queues Queues
}

// New returns an S3 service, ready to be started.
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
	s.ops, s.bus = gen.Operations(s), k.Events
	k.Events.Register(db)
	k.Events.Subscribe("s3-replication", ReplicationEvent, s.replicate)
	s.db, s.clock, s.blobs, s.router = db, k.Clock, k.Blobs, restxml.NewRouter(gen.XMLNamespace, s.ops)
	k.Scheduler.Register(db)
	k.Scheduler.Handle(gcTimerKind, s.collectBlobs)
	k.Scheduler.Handle(lifecycleTimerKind, s.runLifecycle)
	k.Scheduler.Handle(restoreTimerKind, s.finishRestore)
	k.Scheduler.Handle(expireTimerKind, s.expireRestore)
	return store.InTx(ctx, db, func(tx *sql.Tx) error {
		return errors.Join(scheduler.Ensure(ctx, tx, scheduler.Timer{Kind: gcTimerKind, Key: "all", At: k.Clock.Now().Add(gcEvery), Every: gcEvery}),
			scheduler.Ensure(ctx, tx, scheduler.Timer{Kind: lifecycleTimerKind, Key: "all", At: nextMidnight(k.Clock.Now().Add(time.Nanosecond)), Every: day}))
	})
}

// collectBlobs removes object contents nothing refers to any more.
func (s *Service) collectBlobs(ctx context.Context, _ scheduler.Timer) error {
	_, err := s.blobs.GC(func(hash string) (bool, error) {
		var live bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM objects WHERE blob = ?)
			OR EXISTS (SELECT 1 FROM object_parts WHERE blob = ?) OR EXISTS (SELECT 1 FROM upload_parts WHERE blob = ?)
			OR EXISTS (SELECT 1 FROM object_annotations WHERE blob = ?)`, hash, hash, hash, hash).Scan(&live)
		return live, err
	}, gcMinAge)
	return err
}

// MaxBodyBytes raises the request size limit to the largest object a single upload can send.
func (s *Service) MaxBodyBytes() int64 { return maxObjectSize }

// Stop has nothing to release, because the kernel owns the database.
func (s *Service) Stop(context.Context) error { return nil }

// Health reports whether the database is reachable.
func (s *Service) Health(ctx context.Context) error { return s.db.PingContext(ctx) }

// ServeHTTP runs a request. A virtual-hosted-style request names its bucket in the host, so
// it's rewritten to the path style the routes expect. A request without x-id gets the one
// its other parameters imply, because some clients only send it when the SDK model has it.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if bucket, ok := WebsiteBucket(r.Host); ok {
		s.serveWebsite(w, r, bucket)
		return
	}
	r = r.Clone(r.Context())
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if bucket, ok := strings.CutSuffix(strings.ToLower(host), virtualHostSuffix); ok && bucket != "" {
		r.URL.Path = "/" + bucket + r.URL.Path
		if r.URL.RawPath != "" {
			r.URL.RawPath = "/" + bucket + r.URL.RawPath
		}
	}
	if q := r.URL.Query(); q.Get("x-id") == "" {
		// A subresource such as ?tagging names a more specific operation than the one
		// implied, so the implied one only applies where it's as specific as the best match.
		best, _, _ := s.router.Match(r)
		if id := impliedID(r, q); id != "" && len(s.ops[id].Query) >= len(s.ops[best].Query) {
			q.Set("x-id", id)
			r.URL.RawQuery = q.Encode()
		}
	}
	// Handlers see only modeled members, so the headers that describe how the body is
	// encoded, such as x-amz-decoded-content-length, travel in the context.
	status := new(int)
	r = r.WithContext(context.WithValue(context.WithValue(r.Context(), headersKey{}, r.Header), statusKey{}, status))
	bucket, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if r.Method == http.MethodOptions {
		s.preflight(w, r, bucket)
		return
	}
	s.addCORSHeaders(w, r, bucket)
	s.router.ServeHTTP(&partialWriter{ResponseWriter: w, status: status}, r)
}

type headersKey struct{}

// requestHeaders returns the headers of the request being served.
func requestHeaders(ctx context.Context) http.Header {
	h, _ := ctx.Value(headersKey{}).(http.Header)
	if h == nil {
		return http.Header{}
	}
	return h
}

// impliedID names the operation a request without x-id is for, where operations share a
// route. S3 tells them apart by their parameters, so this does too.
func impliedID(r *http.Request, q url.Values) string {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/", 2)
	hasKey := len(parts) == 2 && parts[1] != ""
	upload := q.Has("uploadId")
	copied := r.Header.Get("X-Amz-Copy-Source") != ""
	switch {
	case !hasKey && r.Method == http.MethodGet:
		for _, config := range []struct{ query, name string }{
			{"analytics", "BucketAnalyticsConfiguration"}, {"intelligent-tiering", "BucketIntelligentTieringConfiguration"},
			{"inventory", "BucketInventoryConfiguration"}, {"metrics", "BucketMetricsConfiguration"},
		} {
			switch {
			case q.Has(config.query) && q.Has("id"):
				return "Get" + config.name
			case q.Has(config.query):
				return "List" + config.name + "s"
			}
		}
	case !hasKey:
	case r.Method == http.MethodPut && copied && upload:
		return "UploadPartCopy"
	case r.Method == http.MethodPut && upload:
		return "UploadPart"
	case r.Method == http.MethodPut && copied:
		return "CopyObject"
	case r.Method == http.MethodPut:
		return "PutObject"
	case r.Method == http.MethodGet && upload:
		return "ListParts"
	case r.Method == http.MethodGet && q.Has("annotation") && q.Has("annotationName"):
		return "GetObjectAnnotation"
	case r.Method == http.MethodGet && q.Has("annotation"):
		return "ListObjectAnnotations"
	case r.Method == http.MethodGet:
		return "GetObject"
	case r.Method == http.MethodDelete && upload:
		return "AbortMultipartUpload"
	case r.Method == http.MethodDelete:
		return "DeleteObject"
	}
	return ""
}

// partialWriter sends 206 for a successful response with a Content-Range, which only a
// ranged read has. The protocol layer knows a single success status per operation.
type partialWriter struct {
	http.ResponseWriter
	status *int // A success status the operation asked for instead of its usual one.
}

func (p *partialWriter) WriteHeader(status int) {
	switch {
	case status == http.StatusOK && p.Header().Get("Content-Range") != "":
		status = http.StatusPartialContent
	case status == http.StatusOK && *p.status != 0:
		status = *p.status
	}
	p.ResponseWriter.WriteHeader(status)
}

func scope(ctx context.Context) (account, region string) {
	p := kernel.PrincipalFrom(ctx).Scope
	return p.Get("account"), p.Get("region")
}

func (s *Service) nowMillis() int64 { return s.clock.Now().UnixMilli() }

// canonicalID is the S3 canonical user ID of an account: 64 hex characters, as on AWS.
func canonicalID(account string) string {
	sum := sha256.Sum256([]byte("nexusstack canonical user " + account))
	return hex.EncodeToString(sum[:])
}

func s3Error(code string, status int, message string) *awserr.Error {
	return &awserr.Error{Type: code, Status: status, Message: message}
}

func malformedXML() *awserr.Error {
	return s3Error("MalformedXML", http.StatusBadRequest, "The XML you provided was not well-formed or did not validate against our published schema")
}

func invalidArgument(message string) *awserr.Error {
	return s3Error("InvalidArgument", http.StatusBadRequest, message)
}

func accessDenied() *awserr.Error {
	return gen.NewAccessDeniedError("Access Denied")
}

func noSuchBucket(name string) *awserr.Error {
	e := gen.NewNoSuchBucketError("The specified bucket does not exist")
	e.Fields = map[string]any{"BucketName": name}
	return e
}

type bucket struct {
	name, account, region, location, ownership, versioning, acl string
	// sse and kmsKey are the encryption new objects get when a request names none.
	sse, kmsKey  string
	publicAccess int
	// objectLock is the bucket's Object Lock configuration as JSON, or "" if it's off.
	objectLock string
	// replication is the bucket's replication configuration as JSON, or "" if it has none.
	replication string
	// abac is the bucket's attribute-based access control status: Enabled or Disabled.
	abac string
}

// findBucket looks up a bucket the caller owns. Another account's bucket is denied, and
// expectedOwner, if set, must name the owner. A bucket in another region is redirected
// unless anyRegion is set, because AWS serves a bucket only from its own region.
func (s *Service) findBucket(ctx context.Context, name, expectedOwner string, anyRegion bool) (bucket, error) {
	b, err := s.lookupBucket(ctx, name)
	if err != nil {
		return b, err
	}
	account, region := scope(ctx)
	if b.account != account || expectedOwner != "" && expectedOwner != b.account {
		return b, accessDenied()
	}
	if !anyRegion && b.region != region {
		e := s3Error("PermanentRedirect", http.StatusMovedPermanently, "The bucket you are attempting to access must be addressed using the specified endpoint. Please send all future requests to this endpoint.")
		// The region header tells clients where to send the request instead.
		e.Fields = map[string]any{"Bucket": name}
		e.Headers = map[string]string{"x-amz-bucket-region": b.region}
		return b, e
	}
	return b, nil
}

// lookupBucket reads a bucket's settings without checking who's asking.
func (s *Service) lookupBucket(ctx context.Context, name string) (bucket, error) {
	b := bucket{name: name}
	err := s.db.QueryRowContext(ctx, `SELECT account, region, location, ownership, versioning, acl, sse, sse_kms_key, public_access, object_lock, replication, abac FROM buckets WHERE name = ?`, name).
		Scan(&b.account, &b.region, &b.location, &b.ownership, &b.versioning, &b.acl, &b.sse, &b.kmsKey, &b.publicAccess, &b.objectLock, &b.replication, &b.abac)
	if errors.Is(err, sql.ErrNoRows) {
		return b, noSuchBucket(name)
	}
	return b, err
}
