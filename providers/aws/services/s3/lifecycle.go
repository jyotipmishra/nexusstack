package s3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const (
	// Lifecycle rules run once a day at midnight UTC, as S3 runs them.
	lifecycleTimerKind = "s3.lifecycle"
	day                = 24 * time.Hour

	maxLifecycleRules        = 1000
	maxRuleIDLength          = 255
	maxNewerNoncurrent       = 100
	minInfrequentAccessDays  = 30
	defaultMinimumObjectSize = "all_storage_classes_128K"
)

var (
	transitionClasses  = []string{"STANDARD_IA", "ONEZONE_IA", "INTELLIGENT_TIERING", "GLACIER", "GLACIER_IR", "DEEP_ARCHIVE"}
	infrequentAccess   = []string{"STANDARD_IA", "ONEZONE_IA"}
	minimumObjectSizes = []string{defaultMinimumObjectSize, "varies_by_storage_class"}
)

// nextMidnight is the first midnight UTC at or after t.
func nextMidnight(t time.Time) time.Time {
	t = t.UTC()
	if midnight := t.Truncate(day); !midnight.Equal(t) {
		return midnight.Add(day)
	}
	return t
}

// dueAfter is when an action that waits some days after t applies: that many days later,
// rounded up to midnight UTC, as S3 counts them.
func dueAfter(t time.Time, days int32) time.Time {
	return nextMidnight(t.Add(time.Duration(days) * day))
}

// lifecycleFilter is the part of a rule that decides which objects it applies to. A rule
// sets it either with the legacy Prefix or with a Filter.
type lifecycleFilter struct {
	prefix        string
	tags          []gen.Tag
	greater, less *int64
}

func filterOf(r gen.LifecycleRule) lifecycleFilter {
	f := lifecycleFilter{prefix: r.Prefix}
	if x := r.Filter; x != nil {
		f.prefix, f.greater, f.less = x.Prefix, x.ObjectSizeGreaterThan, x.ObjectSizeLessThan
		if x.Tag != nil {
			f.tags = []gen.Tag{*x.Tag}
		}
		if a := x.And; a != nil {
			f.prefix, f.tags, f.greater, f.less = a.Prefix, a.Tags, a.ObjectSizeGreaterThan, a.ObjectSizeLessThan
		}
	}
	return f
}

func (f lifecycleFilter) matches(o object) bool {
	if !strings.HasPrefix(o.key, f.prefix) || f.greater != nil && o.size <= *f.greater || f.less != nil && o.size >= *f.less {
		return false
	}
	for _, t := range f.tags {
		if !slices.Contains(o.tags, t) {
			return false
		}
	}
	return true
}

// filterParts counts the conditions a Filter sets directly. More than one must use And.
func filterParts(x *gen.LifecycleRuleFilter) int {
	n := 0
	for _, set := range []bool{x.Prefix != "", x.Tag != nil, x.And != nil, x.ObjectSizeGreaterThan != nil, x.ObjectSizeLessThan != nil} {
		if set {
			n++
		}
	}
	return n
}

func isMidnight(t time.Time) bool { return t.Equal(t.UTC().Truncate(day)) }

// checkLifecycle validates lifecycle rules as S3 does.
func checkLifecycle(rules []gen.LifecycleRule) error {
	if len(rules) == 0 || len(rules) > maxLifecycleRules {
		return malformedXML()
	}
	ids := map[string]bool{}
	for _, r := range rules {
		switch {
		case r.Status != "Enabled" && r.Status != "Disabled", r.Filter != nil && r.Prefix != "", r.Filter != nil && filterParts(r.Filter) > 1:
			return malformedXML()
		case len(r.ID) > maxRuleIDLength:
			return invalidArgument("ID length should not exceed allowed limit of 255")
		case r.ID != "" && ids[r.ID]:
			return invalidArgument("Rule ID must be unique. Found same ID for more than one rule")
		case r.Expiration == nil && r.NoncurrentVersionExpiration == nil && len(r.Transitions) == 0 &&
			len(r.NoncurrentVersionTransitions) == 0 && r.AbortIncompleteMultipartUpload == nil:
			return invalidRequest("At least one action needs to be specified in a rule")
		}
		ids[r.ID] = true
		if err := firstError(checkExpiration(r), checkTransitions(r), checkNoncurrent(r), checkAbort(r)); err != nil {
			return err
		}
	}
	return nil
}

func checkExpiration(r gen.LifecycleRule) error {
	e := r.Expiration
	if e == nil {
		return nil
	}
	switch {
	case e.ExpiredObjectDeleteMarker != nil && (e.Days != nil || e.Date != nil):
		return invalidArgument("ExpiredObjectDeleteMarker cannot be specified with Days or Date in a Lifecycle Expiration Policy")
	case e.Days != nil && e.Date != nil, e.Days == nil && e.Date == nil && e.ExpiredObjectDeleteMarker == nil:
		return malformedXML()
	case e.Days != nil && *e.Days <= 0:
		return invalidArgument("'Days' for Expiration action must be a positive integer")
	case e.Date != nil && !isMidnight(*e.Date):
		return invalidArgument("'Date' must be at midnight GMT")
	case e.ExpiredObjectDeleteMarker != nil && len(filterOf(r).tags) > 0:
		return invalidRequest("ExpiredObjectDeleteMarker cannot be specified with Tags.")
	}
	return nil
}

func checkTransitions(r gen.LifecycleRule) error {
	for _, t := range r.Transitions {
		switch {
		case (t.Days == nil) == (t.Date == nil), !slices.Contains(transitionClasses, t.StorageClass):
			return malformedXML()
		case t.Days != nil && *t.Days < 0:
			return invalidArgument("'Days' in Transition action must be a non-negative integer")
		case t.Days != nil && *t.Days < minInfrequentAccessDays && slices.Contains(infrequentAccess, t.StorageClass):
			return invalidArgument("'Days' in Transition action must be greater than or equal to 30 for storageClass '" + t.StorageClass + "'")
		case t.Date != nil && !isMidnight(*t.Date):
			return invalidArgument("'Date' must be at midnight GMT")
		}
	}
	return nil
}

func checkNoncurrent(r gen.LifecycleRule) error {
	if e := r.NoncurrentVersionExpiration; e != nil {
		switch {
		case e.NoncurrentDays == nil || *e.NoncurrentDays <= 0:
			return invalidArgument("'NoncurrentDays' for NoncurrentVersionExpiration action must be a positive integer")
		case e.NewerNoncurrentVersions != nil && (*e.NewerNoncurrentVersions <= 0 || *e.NewerNoncurrentVersions > maxNewerNoncurrent):
			return invalidArgument("'NewerNoncurrentVersions' must be between 1 and 100")
		}
	}
	for _, t := range r.NoncurrentVersionTransitions {
		switch {
		case !slices.Contains(transitionClasses, t.StorageClass):
			return malformedXML()
		case t.NoncurrentDays == nil || *t.NoncurrentDays < 0:
			return invalidArgument("'NoncurrentDays' in NoncurrentVersionTransition action must be a non-negative integer")
		case *t.NoncurrentDays < minInfrequentAccessDays && slices.Contains(infrequentAccess, t.StorageClass):
			return invalidArgument("'NoncurrentDays' in NoncurrentVersionTransition action must be greater than or equal to 30 for storageClass '" + t.StorageClass + "'")
		}
	}
	return nil
}

func checkAbort(r gen.LifecycleRule) error {
	a := r.AbortIncompleteMultipartUpload
	f := filterOf(r)
	switch {
	case a == nil:
		return nil
	case a.DaysAfterInitiation == nil || *a.DaysAfterInitiation <= 0:
		return invalidArgument("'DaysAfterInitiation' for AbortIncompleteMultipartUpload action must be a positive integer")
	case len(f.tags) > 0 || f.greater != nil || f.less != nil:
		return invalidRequest("AbortIncompleteMultipartUpload cannot be specified with Tags.")
	}
	return nil
}

// PutBucketLifecycleConfiguration replaces a bucket's lifecycle rules.
func (s *Service) PutBucketLifecycleConfiguration(ctx context.Context, in *gen.PutBucketLifecycleConfigurationRequest) (*gen.PutBucketLifecycleConfigurationOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	minSize := in.TransitionDefaultMinimumObjectSize
	if minSize == "" {
		minSize = defaultMinimumObjectSize
	}
	if !slices.Contains(minimumObjectSizes, minSize) {
		return nil, invalidRequest("Invalid TransitionDefaultMinimumObjectSize: " + minSize)
	}
	var rules []gen.LifecycleRule
	if in.LifecycleConfiguration != nil {
		rules = in.LifecycleConfiguration.Rules
	}
	if err := checkLifecycle(rules); err != nil {
		return nil, err
	}
	text, _ := json.Marshal(rules) // Rules hold only strings, numbers and times.
	if _, err := s.db.ExecContext(ctx, `UPDATE buckets SET lifecycle = ?, lifecycle_min_size = ? WHERE name = ?`, string(text), minSize, in.Bucket); err != nil {
		return nil, err
	}
	return &gen.PutBucketLifecycleConfigurationOutput{TransitionDefaultMinimumObjectSize: minSize}, nil
}

// GetBucketLifecycleConfiguration returns a bucket's lifecycle rules.
func (s *Service) GetBucketLifecycleConfiguration(ctx context.Context, in *gen.GetBucketLifecycleConfigurationRequest) (*gen.GetBucketLifecycleConfigurationOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	var text, minSize string
	if err := s.db.QueryRowContext(ctx, `SELECT lifecycle, lifecycle_min_size FROM buckets WHERE name = ?`, in.Bucket).Scan(&text, &minSize); err != nil {
		return nil, err
	}
	if text == "" {
		e := s3Error("NoSuchLifecycleConfiguration", http.StatusNotFound, "The lifecycle configuration does not exist")
		e.Fields = map[string]any{"BucketName": in.Bucket}
		return nil, e
	}
	out := &gen.GetBucketLifecycleConfigurationOutput{TransitionDefaultMinimumObjectSize: minSize}
	return out, json.Unmarshal([]byte(text), &out.Rules)
}

// DeleteBucketLifecycle removes a bucket's lifecycle rules, if it has any.
func (s *Service) DeleteBucketLifecycle(ctx context.Context, in *gen.DeleteBucketLifecycleRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET lifecycle = '', lifecycle_min_size = '' WHERE name = ?`, in.Bucket)
	return &gen.Unit{}, err
}

// runLifecycle applies every bucket's enabled lifecycle rules. A bucket that fails doesn't
// stop the others, and the timer retries.
func (s *Service) runLifecycle(ctx context.Context, _ scheduler.Timer) error {
	rows, err := s.db.QueryContext(ctx, `SELECT name, lifecycle FROM buckets WHERE lifecycle != ''`)
	if err != nil {
		return err
	}
	type configured struct {
		name  string
		rules []gen.LifecycleRule
	}
	var buckets []configured
	for rows.Next() {
		var b configured
		var text string
		if err := rows.Scan(&b.name, &text); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal([]byte(text), &b.rules); err != nil {
			rows.Close()
			return err
		}
		buckets = append(buckets, b)
	}
	rows.Close()
	var errs []error
	for _, b := range buckets {
		errs = append(errs, s.applyLifecycle(ctx, b.name, b.rules))
	}
	return errors.Join(errs...)
}

// applyLifecycle applies one bucket's enabled rules, as of now.
func (s *Service) applyLifecycle(ctx context.Context, bucket string, all []gen.LifecycleRule) error {
	rules := slices.DeleteFunc(slices.Clone(all), func(r gen.LifecycleRule) bool { return r.Status != "Enabled" })
	now := s.clock.Now()
	return store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := abortStaleUploads(ctx, tx, bucket, rules, now); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+objectColumns+` FROM objects WHERE bucket = ? ORDER BY key, seq DESC`, bucket)
		if err != nil {
			return err
		}
		var versions []object
		for rows.Next() {
			o, err := scanObject(rows)
			if err != nil {
				rows.Close()
				return err
			}
			versions = append(versions, o)
		}
		rows.Close()
		for len(versions) > 0 {
			n := 1
			for n < len(versions) && versions[n].key == versions[0].key {
				n++
			}
			if err := s.applyToKey(ctx, tx, versions[:n], rules, now); err != nil {
				return err
			}
			versions = versions[n:]
		}
		return nil
	})
}

// abortStaleUploads aborts multipart uploads that rules give a deadline, once it passes.
func abortStaleUploads(ctx context.Context, tx *sql.Tx, bucket string, rules []gen.LifecycleRule, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, key, initiated FROM uploads WHERE bucket = ?`, bucket)
	if err != nil {
		return err
	}
	var stale []string
	for rows.Next() {
		var id, key string
		var initiated int64
		if err := rows.Scan(&id, &key, &initiated); err != nil {
			rows.Close()
			return err
		}
		for _, r := range rules {
			a := r.AbortIncompleteMultipartUpload
			if a != nil && strings.HasPrefix(key, filterOf(r).prefix) && !now.Before(dueAfter(time.UnixMilli(initiated), *a.DaysAfterInitiation)) {
				stale = append(stale, id)
				break
			}
		}
	}
	rows.Close()
	for _, id := range stale {
		if _, err := deleteUpload(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// applyToKey applies the rules to one key's versions, newest first. Noncurrent versions
// come first, because expiring the current version adds one.
func (s *Service) applyToKey(ctx context.Context, tx *sql.Tx, versions []object, rules []gen.LifecycleRule, now time.Time) error {
	remaining := len(versions)
	for i := 1; i < len(versions); i++ {
		// A version became noncurrent when the next one was written.
		v, since := versions[i], time.UnixMilli(versions[i-1].modified)
		expire, class := false, ""
		var classDays int32 = -1
		for _, r := range rules {
			if !filterOf(r).matches(v) {
				continue
			}
			e := r.NoncurrentVersionExpiration
			newer := int32(i - 1) // Noncurrent versions newer than this one.
			if e != nil && !now.Before(dueAfter(since, *e.NoncurrentDays)) && (e.NewerNoncurrentVersions == nil || newer >= *e.NewerNoncurrentVersions) {
				expire = true
			}
			for _, t := range r.NoncurrentVersionTransitions {
				if !now.Before(dueAfter(since, *t.NoncurrentDays)) && *t.NoncurrentDays > classDays {
					class, classDays = t.StorageClass, *t.NoncurrentDays
				}
			}
		}
		// Lifecycle rules never remove a version Object Lock protects.
		if err := loadLock(ctx, tx, &v); err != nil {
			return err
		}
		expire = expire && !v.lock.protects(now, false)
		var err error
		switch {
		case expire:
			remaining--
			err = s.expireVersion(ctx, tx, v)
		case class != "" && !v.deleteMarker:
			err = s.setStorageClass(ctx, tx, v, class)
		}
		if err != nil {
			return err
		}
	}
	return s.applyToCurrent(ctx, tx, versions[0], remaining, rules, now)
}

// applyToCurrent expires or transitions a key's current version. A delete marker that's all
// that's left of a key is removed if a rule asks for that.
func (s *Service) applyToCurrent(ctx context.Context, tx *sql.Tx, o object, remaining int, rules []gen.LifecycleRule, now time.Time) error {
	created := time.UnixMilli(o.modified)
	class, classDue := "", time.Time{}
	for _, r := range rules {
		e := r.Expiration
		if !filterOf(r).matches(o) {
			continue
		}
		if o.deleteMarker {
			if e != nil && e.ExpiredObjectDeleteMarker != nil && *e.ExpiredObjectDeleteMarker && remaining == 1 {
				return s.expireVersion(ctx, tx, o)
			}
			continue
		}
		if e != nil && (e.Days != nil && !now.Before(dueAfter(created, *e.Days)) || e.Date != nil && !now.Before(*e.Date)) {
			_, err := s.deleteObject(ctx, tx, o.bucket, o.key, "", deleteConditions{expiry: true})
			return err
		}
		for _, t := range r.Transitions {
			due := dueAfter(created, 0)
			if t.Days != nil {
				due = dueAfter(created, *t.Days)
			}
			if t.Date != nil {
				due = *t.Date
			}
			if !now.Before(due) && !due.Before(classDue) {
				class, classDue = t.StorageClass, due
			}
		}
	}
	if class == "" {
		return nil
	}
	return s.setStorageClass(ctx, tx, o, class)
}

// setStorageClass moves a version to another storage class, as a transition does.
func (s *Service) setStorageClass(ctx context.Context, tx *sql.Tx, o object, class string) error {
	if o.storageClass == class {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE objects SET storage_class = ? WHERE bucket = ? AND key = ? AND version = ?`, class, o.bucket, o.key, o.version)
	if err != nil {
		return err
	}
	return s.notify(ctx, tx, "LifecycleTransition", o)
}

// expireVersion removes a version, as an expiration does.
func (s *Service) expireVersion(ctx context.Context, tx *sql.Tx, o object) error {
	if err := removeVersion(ctx, tx, o.bucket, o.key, o.version); err != nil {
		return err
	}
	return s.notify(ctx, tx, "LifecycleExpiration:Delete", o)
}
