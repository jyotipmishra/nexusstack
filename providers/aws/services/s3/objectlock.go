package s3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

var (
	lockModes       = []string{"GOVERNANCE", "COMPLIANCE"}
	legalHoldValues = []string{"ON", "OFF"}
)

// objectLock is a version's Object Lock state: its retention, if any, and its legal hold,
// which is "" until one has been set.
type objectLock struct {
	mode      string
	until     time.Time
	legalHold string
}

// protects reports whether a lock stops a version being deleted, or its retention being
// shortened or removed, now. Governance mode gives way to a request that bypasses it.
func (l objectLock) protects(now time.Time, bypass bool) bool {
	retained := l.mode != "" && now.Before(l.until)
	return l.legalHold == "ON" || retained && (l.mode == "COMPLIANCE" || !bypass)
}

func (l objectLock) isZero() bool { return l.mode == "" && l.legalHold == "" }

// headers returns the Object Lock values a read reports.
func (l objectLock) headers() (mode string, until *time.Time, legalHold string) {
	if l.mode != "" {
		u := l.until.UTC()
		until = &u
	}
	return l.mode, until, l.legalHold
}

func lockedError() error {
	return s3Error("AccessDenied", http.StatusForbidden, "Access Denied because object protected by object lock.")
}

func noLockConfig() error {
	return s3Error("NoSuchObjectLockConfiguration", http.StatusNotFound, "The specified object does not have a ObjectLock configuration")
}

func missingLockConfig() error { return invalidRequest("Bucket is missing Object Lock Configuration") }

// loadLock reads a version's lock, which is empty if it has none.
func loadLock(ctx context.Context, q querier, o *object) error {
	var until int64
	err := q.QueryRowContext(ctx, `SELECT mode, until, legal_hold FROM object_locks WHERE bucket = ? AND key = ? AND version = ?`,
		o.bucket, o.key, o.version).Scan(&o.lock.mode, &until, &o.lock.legalHold)
	if errors.Is(err, sql.ErrNoRows) {
		o.lock = objectLock{}
		return nil
	}
	o.lock.until = time.UnixMilli(until)
	return err
}

// saveLock writes a version's lock, removing it if it's empty.
func saveLock(ctx context.Context, tx *sql.Tx, o object) error {
	if o.lock.isZero() {
		_, err := tx.ExecContext(ctx, `DELETE FROM object_locks WHERE bucket = ? AND key = ? AND version = ?`, o.bucket, o.key, o.version)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO object_locks (bucket, key, version, mode, until, legal_hold) VALUES (?, ?, ?, ?, ?, ?)`,
		o.bucket, o.key, o.version, o.lock.mode, o.lock.until.UnixMilli(), o.lock.legalHold)
	return err
}

// lockConfig returns a bucket's Object Lock configuration, or nil if Object Lock is off.
func lockConfig(b bucket) *gen.ObjectLockConfiguration {
	if b.objectLock == "" {
		return nil
	}
	var c gen.ObjectLockConfiguration
	_ = json.Unmarshal([]byte(b.objectLock), &c) // Only this package writes it, from a valid configuration.
	return &c
}

// lockFor works out a new object's lock from the request, or from the bucket's default
// retention if the request names none.
func lockFor(b bucket, mode, hold string, until *time.Time, now time.Time) (objectLock, error) {
	c := lockConfig(b)
	switch {
	case mode == "" && hold == "" && until == nil && c == nil:
		return objectLock{}, nil
	case c == nil:
		return objectLock{}, missingLockConfig()
	case (mode == "") != (until == nil):
		return objectLock{}, invalidArgument("x-amz-object-lock-retain-until-date and x-amz-object-lock-mode must both be supplied")
	case mode != "" && !slices.Contains(lockModes, mode):
		return objectLock{}, invalidArgument("Unknown wormMode directive.")
	case until != nil && !until.After(now):
		return objectLock{}, invalidArgument("The retain until date must be in the future!")
	case hold != "" && !slices.Contains(legalHoldValues, hold):
		return objectLock{}, invalidArgument("Legal Hold must be either of 'ON' or 'OFF'")
	}
	l := objectLock{mode: mode, legalHold: hold}
	switch {
	case until != nil:
		l.until = *until
	case c.Rule != nil:
		d := c.Rule.DefaultRetention
		l.mode, l.until = d.Mode, now.AddDate(int(deref(d.Years)), 0, int(deref(d.Days)))
	}
	return l, nil
}

func deref(n *int32) int32 {
	if n == nil {
		return 0
	}
	return *n
}

// checkLockConfiguration validates an Object Lock configuration as S3 does.
func checkLockConfiguration(c *gen.ObjectLockConfiguration) error {
	if c == nil || c.ObjectLockEnabled != "Enabled" {
		return malformedXML()
	}
	if c.Rule == nil {
		return nil
	}
	d := c.Rule.DefaultRetention
	switch {
	case d == nil || !slices.Contains(lockModes, d.Mode) || (d.Days == nil) == (d.Years == nil):
		return malformedXML()
	case d.DefaultEventHold != nil:
		return awserr.Unsupported("Default event holds")
	case deref(d.Days)+deref(d.Years) <= 0:
		return invalidArgument("Default retention period must be a positive integer value.")
	}
	return nil
}

// PutObjectLockConfiguration turns Object Lock on for a versioned bucket, with an optional
// default retention for new objects. It can't be turned off again.
func (s *Service) PutObjectLockConfiguration(ctx context.Context, in *gen.PutObjectLockConfigurationRequest) (*gen.PutObjectLockConfigurationOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	if err := checkLockConfiguration(in.ObjectLockConfiguration); err != nil {
		return nil, err
	}
	if b.objectLock == "" && b.versioning != versioningEnabled {
		return nil, s3Error("InvalidBucketState", http.StatusConflict, "Versioning must be 'Enabled' on the bucket to apply a Object Lock configuration")
	}
	text, _ := json.Marshal(in.ObjectLockConfiguration) // It holds only strings and numbers.
	_, err = s.db.ExecContext(ctx, `UPDATE buckets SET object_lock = ? WHERE name = ?`, string(text), in.Bucket)
	return &gen.PutObjectLockConfigurationOutput{}, err
}

// GetObjectLockConfiguration returns a bucket's Object Lock configuration.
func (s *Service) GetObjectLockConfiguration(ctx context.Context, in *gen.GetObjectLockConfigurationRequest) (*gen.GetObjectLockConfigurationOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	c := lockConfig(b)
	if c == nil {
		e := s3Error("ObjectLockConfigurationNotFoundError", http.StatusNotFound, "Object Lock configuration does not exist for this bucket")
		e.Fields = map[string]any{"BucketName": in.Bucket}
		return nil, e
	}
	return &gen.GetObjectLockConfigurationOutput{ObjectLockConfiguration: c}, nil
}

// changeLock reads a version's lock in a transaction, lets change alter it, and saves it.
func (s *Service) changeLock(ctx context.Context, b bucket, key, version string, change func(*objectLock) error) error {
	if b.objectLock == "" {
		return missingLockConfig()
	}
	return store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		o, err := readVersion(ctx, tx, b, key, version)
		if err != nil {
			return err
		}
		if err := loadLock(ctx, tx, &o); err != nil {
			return err
		}
		if err := change(&o.lock); err != nil {
			return err
		}
		return saveLock(ctx, tx, o)
	})
}

// PutObjectRetention sets or removes a version's retention. Retention can always be
// extended. Shortening or removing it needs a governance bypass, and compliance mode
// can't be shortened at all.
func (s *Service) PutObjectRetention(ctx context.Context, in *gen.PutObjectRetentionRequest) (*gen.PutObjectRetentionOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	r := in.Retention
	if r == nil {
		r = &gen.ObjectLockRetention{}
	}
	now := s.clock.Now()
	switch {
	case r.EventHold != "" || r.EventHoldDuration != nil:
		return nil, awserr.Unsupported("Event holds")
	case (r.Mode == "") != (r.RetainUntilDate == nil), r.Mode != "" && !slices.Contains(lockModes, r.Mode):
		return nil, malformedXML()
	case r.RetainUntilDate != nil && !r.RetainUntilDate.After(now):
		return nil, invalidArgument("The retain until date must be in the future!")
	}
	bypass := in.BypassGovernanceRetention != nil && *in.BypassGovernanceRetention
	err = s.changeLock(ctx, b, in.Key, in.VersionId, func(l *objectLock) error {
		next := objectLock{mode: r.Mode, legalHold: l.legalHold}
		if r.RetainUntilDate != nil {
			next.until = *r.RetainUntilDate
		}
		retained := l.mode != "" && now.Before(l.until)
		weaker := next.mode == "" || next.until.Before(l.until) || l.mode == "COMPLIANCE" && next.mode != "COMPLIANCE"
		if retained && weaker && (l.mode == "COMPLIANCE" || !bypass) {
			return lockedError()
		}
		*l = next
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.PutObjectRetentionOutput{}, nil
}

// GetObjectRetention returns a version's retention.
func (s *Service) GetObjectRetention(ctx context.Context, in *gen.GetObjectRetentionRequest) (*gen.GetObjectRetentionOutput, error) {
	o, err := s.lockedVersion(ctx, in.Bucket, in.ExpectedBucketOwner, in.Key, in.VersionId)
	if err != nil {
		return nil, err
	}
	if o.lock.mode == "" {
		return nil, noLockConfig()
	}
	until := o.lock.until.UTC()
	return &gen.GetObjectRetentionOutput{Retention: &gen.ObjectLockRetention{Mode: o.lock.mode, RetainUntilDate: &until}}, nil
}

// PutObjectLegalHold places or removes a version's legal hold.
func (s *Service) PutObjectLegalHold(ctx context.Context, in *gen.PutObjectLegalHoldRequest) (*gen.PutObjectLegalHoldOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	if in.LegalHold == nil || !slices.Contains(legalHoldValues, in.LegalHold.Status) {
		return nil, malformedXML()
	}
	err = s.changeLock(ctx, b, in.Key, in.VersionId, func(l *objectLock) error {
		l.legalHold = in.LegalHold.Status
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.PutObjectLegalHoldOutput{}, nil
}

// GetObjectLegalHold returns a version's legal hold.
func (s *Service) GetObjectLegalHold(ctx context.Context, in *gen.GetObjectLegalHoldRequest) (*gen.GetObjectLegalHoldOutput, error) {
	o, err := s.lockedVersion(ctx, in.Bucket, in.ExpectedBucketOwner, in.Key, in.VersionId)
	if err != nil {
		return nil, err
	}
	if o.lock.legalHold == "" {
		return nil, noLockConfig()
	}
	return &gen.GetObjectLegalHoldOutput{LegalHold: &gen.ObjectLockLegalHold{Status: o.lock.legalHold}}, nil
}

// lockedVersion reads a version and its lock, in a bucket with Object Lock.
func (s *Service) lockedVersion(ctx context.Context, bucketName, expectedOwner, key, version string) (object, error) {
	b, err := s.findBucket(ctx, bucketName, expectedOwner, false)
	if err != nil {
		return object{}, err
	}
	if b.objectLock == "" {
		return object{}, missingLockConfig()
	}
	o, err := readVersion(ctx, s.db, b, key, version)
	if err != nil {
		return o, err
	}
	return o, loadLock(ctx, s.db, &o)
}
