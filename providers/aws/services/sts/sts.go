// Package sts implements AWS Security Token Service: identifying the caller and issuing
// temporary credentials. Credentials it issues work across every NexusStack service, expire
// on time, and act as the assumed role in that role's account.
//
// Without emulated IAM, roles aren't checked: any well-formed role ARN can be assumed, and
// session policies, tags and MFA codes are accepted but not enforced.
package sts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed" // For conformance.json.
	"encoding/base32"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsquery"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sts/api"
)

// SessionKeyPrefix starts every access key this service issues, as on AWS.
const SessionKeyPrefix = "ASIA"

const (
	minDuration          = 15 * time.Minute
	defaultRoleDuration  = time.Hour
	maxRoleDuration      = 12 * time.Hour
	maxChainedDuration   = time.Hour // AWS limits a role assumed with role credentials to one hour.
	defaultTokenDuration = 12 * time.Hour
	maxTokenDuration     = 36 * time.Hour
	// Expired sessions are kept a while, so callers get "expired" rather than "unknown".
	expiredRetention = 24 * time.Hour
	cleanupEvery     = time.Hour
	cleanupKind      = "sts.remove-expired-sessions"
)

const (
	kindRole    = "role"
	kindSession = "session"
)

var (
	roleARN     = regexp.MustCompile(`^arn:aws:iam::(\d{12}):role/(?:[\x21-\x7e]+/)?([\w+=,.@-]{1,64})$`)
	sessionName = regexp.MustCompile(`^[\w+=,.@-]{2,64}$`)
)

var migrations = []string{scheduler.Migration + `
CREATE TABLE sessions (
	access_key TEXT PRIMARY KEY,
	secret TEXT NOT NULL,
	token TEXT NOT NULL,
	account TEXT NOT NULL,
	arn TEXT NOT NULL,
	user_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX sessions_expiry ON sessions (expires_at);
`}

//go:embed conformance.json
var conformanceJSON []byte

var implemented = kernel.MustLevels(conformanceJSON)

// Session is a set of temporary credentials this service issued.
type Session struct {
	AccessKey string
	Secret    string
	Token     string
	Account   string
	Arn       string
	UserID    string
	Kind      string
	Expires   time.Time
}

// Service is the STS service.
type Service struct {
	gen.Unimplemented
	db    *sql.DB
	clock clock.Clock
	ops   map[string]awsquery.Operation
}

// New returns an STS service, ready to be started.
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

// Start opens this service's database and schedules removal of old sessions.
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
	k.Scheduler.Handle(cleanupKind, s.removeExpired)
	return store.InTx(ctx, db, func(tx *sql.Tx) error {
		return scheduler.Ensure(ctx, tx, scheduler.Timer{Kind: cleanupKind, Key: "all", At: k.Clock.Now().Add(cleanupEvery), Every: cleanupEvery})
	})
}

// Stop has nothing to release, because the kernel owns the database.
func (s *Service) Stop(context.Context) error { return nil }

// Health reports whether the database is reachable.
func (s *Service) Health(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	awsquery.Serve(w, r, gen.Version, gen.XMLNamespace, s.ops)
}

func (s *Service) removeExpired(ctx context.Context, _ scheduler.Timer) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, s.clock.Now().Add(-expiredRetention).UnixMilli())
	return err
}

// Lookup finds credentials this service issued, whether or not they've expired.
func (s *Service) Lookup(ctx context.Context, accessKey string) (Session, bool, error) {
	var sess Session
	var expires int64
	err := s.db.QueryRowContext(ctx,
		`SELECT access_key, secret, token, account, arn, user_id, kind, expires_at FROM sessions WHERE access_key = ?`, accessKey).
		Scan(&sess.AccessKey, &sess.Secret, &sess.Token, &sess.Account, &sess.Arn, &sess.UserID, &sess.Kind, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return sess, false, nil
	}
	if err != nil {
		return sess, false, err
	}
	sess.Expires = time.UnixMilli(expires).UTC()
	return sess, true, nil
}

// caller describes who made a request. Long-term credentials act as the account root,
// because there are no IAM users yet.
func (s *Service) caller(ctx context.Context) (Session, error) {
	p := kernel.PrincipalFrom(ctx)
	sess, found, err := s.Lookup(ctx, p.ID)
	if err != nil || found {
		return sess, err
	}
	account := p.Scope.Get("account")
	return Session{Account: account, Arn: "arn:aws:iam::" + account + ":root", UserID: account}, nil
}

// GetCallerIdentity reports who is calling.
func (s *Service) GetCallerIdentity(ctx context.Context, _ *gen.GetCallerIdentityRequest) (*gen.GetCallerIdentityResponse, error) {
	c, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	return &gen.GetCallerIdentityResponse{Account: c.Account, Arn: c.Arn, UserId: c.UserID}, nil
}

func validation(message string) error {
	return &awserr.Error{Type: "ValidationError", Status: http.StatusBadRequest, Message: message}
}

func randomString(n int) string {
	var b strings.Builder
	for b.Len() < n {
		b.WriteString(rand.Text())
	}
	return b.String()[:n]
}

// stableID returns a role ID that's the same every time a role is assumed, as on AWS.
func stableID(prefix, of string) string {
	sum := sha256.Sum256([]byte(of))
	return prefix + base32.StdEncoding.EncodeToString(sum[:])[:17]
}

func duration(seconds *int32, fallback, limit time.Duration) (time.Duration, error) {
	if seconds == nil {
		return fallback, nil
	}
	d := time.Duration(*seconds) * time.Second
	if d < minDuration || d > limit {
		return 0, validation("DurationSeconds must be between " + strconv.Itoa(int(minDuration.Seconds())) + " and " + strconv.Itoa(int(limit.Seconds())))
	}
	return d, nil
}

// issue stores new credentials and returns them.
func (s *Service) issue(ctx context.Context, sess Session, lifetime time.Duration) (*gen.Credentials, error) {
	sess.AccessKey = SessionKeyPrefix + randomString(16)
	sess.Secret = randomString(40)
	sess.Token = randomString(356)
	sess.Expires = s.clock.Now().Add(lifetime).Truncate(time.Second).UTC()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (access_key, secret, token, account, arn, user_id, kind, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.AccessKey, sess.Secret, sess.Token, sess.Account, sess.Arn, sess.UserID, sess.Kind, sess.Expires.UnixMilli())
	if err != nil {
		return nil, err
	}
	return &gen.Credentials{AccessKeyId: sess.AccessKey, SecretAccessKey: sess.Secret, SessionToken: sess.Token, Expiration: &sess.Expires}, nil
}

// AssumeRole issues credentials that act as a role, in the role's own account.
func (s *Service) AssumeRole(ctx context.Context, in *gen.AssumeRoleRequest) (*gen.AssumeRoleResponse, error) {
	match := roleARN.FindStringSubmatch(in.RoleArn)
	if match == nil {
		return nil, validation("RoleArn must be a role ARN, such as arn:aws:iam::123456789012:role/name")
	}
	if !sessionName.MatchString(in.RoleSessionName) {
		return nil, validation("RoleSessionName must be 2 to 64 letters, numbers or the characters +=,.@-_")
	}
	c, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	limit := maxRoleDuration
	if c.Kind == kindRole {
		limit = maxChainedDuration
	}
	lifetime, err := duration(in.DurationSeconds, defaultRoleDuration, limit)
	if err != nil {
		return nil, err
	}
	account, role := match[1], match[2]
	userID := stableID("AROA", in.RoleArn) + ":" + in.RoleSessionName
	arn := "arn:aws:sts::" + account + ":assumed-role/" + role + "/" + in.RoleSessionName
	creds, err := s.issue(ctx, Session{Account: account, Arn: arn, UserID: userID, Kind: kindRole}, lifetime)
	if err != nil {
		return nil, err
	}
	return &gen.AssumeRoleResponse{
		Credentials:     creds,
		AssumedRoleUser: &gen.AssumedRoleUser{AssumedRoleId: userID, Arn: arn},
		SourceIdentity:  in.SourceIdentity,
	}, nil
}

// GetSessionToken issues temporary credentials for the caller's own identity. As on AWS, it
// refuses callers that are already using temporary credentials.
func (s *Service) GetSessionToken(ctx context.Context, in *gen.GetSessionTokenRequest) (*gen.GetSessionTokenResponse, error) {
	c, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if c.Kind != "" {
		return nil, &awserr.Error{Type: "AccessDenied", Status: http.StatusForbidden, Message: "Cannot call GetSessionToken with session credentials"}
	}
	lifetime, err := duration(in.DurationSeconds, defaultTokenDuration, maxTokenDuration)
	if err != nil {
		return nil, err
	}
	c.Kind = kindSession
	creds, err := s.issue(ctx, c, lifetime)
	if err != nil {
		return nil, err
	}
	return &gen.GetSessionTokenResponse{Credentials: creds}, nil
}
