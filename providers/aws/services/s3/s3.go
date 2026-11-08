// Package s3 implements the behavior of Amazon S3 on top of the shared kernel.
//
// Bucket names are global, as on AWS: one account's bucket name can't be used by another,
// in any region. Each bucket lives in one region, and requests for it through another region
// are redirected, as AWS does.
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
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/restxml"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// virtualHostSuffix is the host suffix of virtual-hosted-style requests, which name the
// bucket in the host: photos.s3.nexus.localhost.
const virtualHostSuffix = ".s3.nexus.localhost"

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
	router *restxml.Router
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
	s.db, s.clock, s.router = db, k.Clock, restxml.NewRouter(gen.XMLNamespace, gen.Operations(s))
	return nil
}

// Stop has nothing to release, because the kernel owns the database.
func (s *Service) Stop(context.Context) error { return nil }

// Health reports whether the database is reachable.
func (s *Service) Health(ctx context.Context) error { return s.db.PingContext(ctx) }

// ServeHTTP runs a request. A virtual-hosted-style request names its bucket in the host, so
// it's rewritten to the path style the routes expect.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if bucket, ok := strings.CutSuffix(strings.ToLower(host), virtualHostSuffix); ok && bucket != "" {
		r = r.Clone(r.Context())
		r.URL.Path = "/" + bucket + r.URL.Path
		if r.URL.RawPath != "" {
			r.URL.RawPath = "/" + bucket + r.URL.RawPath
		}
	}
	s.router.ServeHTTP(w, r)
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
	name, account, region, location string
	created                         int64
}

// findBucket looks up a bucket the caller owns. Another account's bucket is denied, and
// expectedOwner, if set, must name the owner. A bucket in another region is redirected
// unless anyRegion is set, because AWS serves a bucket only from its own region.
func (s *Service) findBucket(ctx context.Context, name, expectedOwner string, anyRegion bool) (bucket, error) {
	b := bucket{name: name}
	err := s.db.QueryRowContext(ctx, `SELECT account, region, location, created FROM buckets WHERE name = ?`, name).
		Scan(&b.account, &b.region, &b.location, &b.created)
	if errors.Is(err, sql.ErrNoRows) {
		return b, noSuchBucket(name)
	}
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
