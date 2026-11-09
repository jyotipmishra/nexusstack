package s3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// Timers that finish a restore, and remove the restored copy once it expires.
const (
	restoreTimerKind = "s3.restore"
	expireTimerKind  = "s3.restore-expiry"
)

var restoreTiers = []string{"Standard", "Bulk", "Expedited"}

// objectRestore is a version's restored copy: being restored, or ready until it expires.
type objectRestore struct {
	set     bool
	ongoing bool
	days    int32
	expiry  time.Time
}

// header is the x-amz-restore value a read reports.
func (r objectRestore) header() string {
	switch {
	case !r.set:
		return ""
	case r.ongoing:
		return `ongoing-request="true"`
	}
	return `ongoing-request="false", expiry-date="` + r.expiry.UTC().Format(http.TimeFormat) + `"`
}

// frozen reports whether a version can't be read: its storage class is an archive, and it
// has no restored copy ready.
func (o object) frozen(now time.Time) bool {
	r := o.restore
	return slices.Contains(archived, o.storageClass) && !(r.set && !r.ongoing && now.Before(r.expiry))
}

// loadRestore reads a version's restore, which is unset if it has none.
func loadRestore(ctx context.Context, q querier, o *object) error {
	var expiry int64
	err := q.QueryRowContext(ctx, `SELECT ongoing, days, expiry FROM object_restores WHERE bucket = ? AND key = ? AND version = ?`, o.bucket, o.key, o.version).
		Scan(&o.restore.ongoing, &o.restore.days, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		o.restore = objectRestore{}
		return nil
	}
	o.restore.set, o.restore.expiry = err == nil, time.UnixMilli(expiry)
	return err
}

// restoreTime is how long a restore takes: the least time each tier takes on AWS.
func restoreTime(class, tier string) time.Duration {
	deep := class == "DEEP_ARCHIVE"
	switch {
	case tier == "Expedited":
		return time.Minute
	case tier == "Bulk" && deep:
		return 48 * time.Hour
	case tier == "Bulk":
		return 5 * time.Hour
	case deep:
		return 12 * time.Hour
	}
	return 3 * time.Hour
}

// restoreJob is the version a restore timer names.
type restoreJob struct{ Bucket, Key, Version string }

func (j restoreJob) timerKey() string { return j.Bucket + "/" + j.Version + "/" + j.Key }

func (s *Service) scheduleRestore(ctx context.Context, tx *sql.Tx, kind string, j restoreJob, at time.Time) error {
	payload, _ := json.Marshal(j) // It holds only strings.
	return scheduler.Schedule(ctx, tx, scheduler.Timer{Kind: kind, Key: j.timerKey(), At: at, Payload: payload})
}

// checkRestoreRequest validates a restore request, returning its tier.
func checkRestoreRequest(r *gen.RestoreRequest) (string, error) {
	if r == nil || r.Days == nil {
		return "", malformedXML()
	}
	tier := r.Tier
	if tier == "" && r.GlacierJobParameters != nil {
		tier = r.GlacierJobParameters.Tier
	}
	if tier == "" {
		tier = "Standard"
	}
	switch {
	case r.Type != "" || r.SelectParameters != nil || r.OutputLocation != nil:
		return "", awserr.Unsupported("Restores that run S3 Select")
	case !slices.Contains(restoreTiers, tier):
		return "", malformedXML()
	case *r.Days < 1:
		return "", invalidArgument("Days must be a positive integer.")
	}
	return tier, nil
}

// RestoreObject restores an archived version for some days. A new restore is accepted and
// finishes later, as on AWS. Asking again once it's done extends it.
func (s *Service) RestoreObject(ctx context.Context, in *gen.RestoreObjectRequest) (*gen.RestoreObjectOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	tier, err := checkRestoreRequest(in.RestoreRequest)
	if err != nil {
		return nil, err
	}
	days, now := *in.RestoreRequest.Days, s.clock.Now()
	accepted := false
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		o, err := readVersion(ctx, tx, b, in.Key, in.VersionId)
		if err != nil {
			return err
		}
		if err := loadRestore(ctx, tx, &o); err != nil {
			return err
		}
		job := restoreJob{Bucket: o.bucket, Key: o.key, Version: o.version}
		switch {
		case !slices.Contains(archived, o.storageClass):
			return gen.NewInvalidObjectStateError("Restore is not allowed for the object's current storage class")
		case tier == "Expedited" && o.storageClass == "DEEP_ARCHIVE":
			return invalidArgument("Expedited retrieval is not supported for the DEEP_ARCHIVE storage class")
		case o.restore.ongoing:
			return s3Error("RestoreAlreadyInProgress", http.StatusConflict, "Object restore is already in progress")
		case o.restore.set:
			expiry := dueAfter(now, days)
			if _, err := tx.ExecContext(ctx, `UPDATE object_restores SET days = ?, expiry = ? WHERE bucket = ? AND key = ? AND version = ?`,
				days, expiry.UnixMilli(), o.bucket, o.key, o.version); err != nil {
				return err
			}
			return s.scheduleRestore(ctx, tx, expireTimerKind, job, expiry)
		}
		accepted = true
		if _, err := tx.ExecContext(ctx, `INSERT INTO object_restores (bucket, key, version, ongoing, days, expiry) VALUES (?, ?, ?, 1, ?, 0)`,
			o.bucket, o.key, o.version, days); err != nil {
			return err
		}
		return s.scheduleRestore(ctx, tx, restoreTimerKind, job, now.Add(restoreTime(o.storageClass, tier)))
	})
	if err != nil {
		return nil, err
	}
	if accepted {
		setStatus(ctx, http.StatusAccepted)
	}
	return &gen.RestoreObjectOutput{}, nil
}

// finishRestore makes a restored copy ready, until midnight UTC after its days.
func (s *Service) finishRestore(ctx context.Context, t scheduler.Timer) error {
	var j restoreJob
	if err := json.Unmarshal(t.Payload, &j); err != nil {
		return nil // Not one of ours: there's nothing to retry.
	}
	return store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var days int32
		err := tx.QueryRowContext(ctx, `SELECT days FROM object_restores WHERE bucket = ? AND key = ? AND version = ?`, j.Bucket, j.Key, j.Version).Scan(&days)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // The version was deleted meanwhile.
		}
		if err != nil {
			return err
		}
		expiry := dueAfter(s.clock.Now(), days)
		if _, err := tx.ExecContext(ctx, `UPDATE object_restores SET ongoing = 0, expiry = ? WHERE bucket = ? AND key = ? AND version = ?`,
			expiry.UnixMilli(), j.Bucket, j.Key, j.Version); err != nil {
			return err
		}
		return s.scheduleRestore(ctx, tx, expireTimerKind, j, expiry)
	})
}

// expireRestore removes a restored copy whose time is up.
func (s *Service) expireRestore(ctx context.Context, t scheduler.Timer) error {
	var j restoreJob
	if err := json.Unmarshal(t.Payload, &j); err != nil {
		return nil // Not one of ours: there's nothing to retry.
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM object_restores WHERE bucket = ? AND key = ? AND version = ? AND ongoing = 0 AND expiry <= ?`,
		j.Bucket, j.Key, j.Version, s.clock.Now().UnixMilli())
	return err
}

type statusKey struct{}

// setStatus asks for a success status other than the operation's usual one, as a new
// restore answers 202 where an extended one answers 200.
func setStatus(ctx context.Context, status int) {
	if p, ok := ctx.Value(statusKey{}).(*int); ok {
		*p = status
	}
}
