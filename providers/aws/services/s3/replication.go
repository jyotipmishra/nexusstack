package s3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// ReplicationEvent is the outbox event type of a version waiting to be replicated. S3
// handles it itself, through the event bus, so replication is asynchronous as on S3, and
// survives a crash.
const ReplicationEvent = "aws.s3.replicate"

// Replication statuses, as x-amz-replication-status reports them.
const (
	replicationPending   = "PENDING"
	replicationCompleted = "COMPLETED"
	replicationFailed    = "FAILED"
	replicationReplica   = "REPLICA"
)

const maxReplicationRules = 1000

var (
	validRole   = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/.+$`)
	enabledOnly = []string{"Enabled", "Disabled"}
)

// replicationJob is what a replication event carries: a version to copy, and where to.
type replicationJob struct {
	Bucket, Key, Version string
	Destination          string
	StorageClass         string `json:",omitempty"`
	Marker               bool   `json:",omitempty"`
}

// replicationFilter returns the prefix and tags a rule replicates.
func replicationFilter(r gen.ReplicationRule) (string, []gen.Tag) {
	f := r.Filter
	switch {
	case f == nil:
		return r.Prefix, nil
	case f.And != nil:
		return f.And.Prefix, f.And.Tags
	case f.Tag != nil:
		return f.Prefix, []gen.Tag{*f.Tag}
	}
	return f.Prefix, nil
}

// destinationBucket returns the bucket a destination ARN names.
func destinationBucket(d *gen.Destination) (string, bool) {
	if d == nil {
		return "", false
	}
	name, ok := strings.CutPrefix(d.Bucket, "arn:aws:s3:::")
	return name, ok && name != "" && !strings.Contains(name, "/")
}

// checkReplication validates a replication configuration as S3 does. Both buckets must be
// versioned.
func (s *Service) checkReplication(ctx context.Context, source bucket, c *gen.ReplicationConfiguration) error {
	switch {
	case source.versioning != versioningEnabled:
		return invalidRequest("Versioning must be 'Enabled' on the bucket to apply a replication configuration")
	case !validRole.MatchString(c.Role):
		return invalidArgument("Invalid ARN")
	case len(c.Rules) == 0 || len(c.Rules) > maxReplicationRules:
		return malformedXML()
	}
	ids, priorities := map[string]bool{}, map[int32]bool{}
	for _, r := range c.Rules {
		name, ok := destinationBucket(r.Destination)
		switch {
		case !slices.Contains(enabledOnly, r.Status), !ok:
			return malformedXML()
		case r.Filter != nil && r.Prefix != "":
			return malformedXML()
		case r.Filter != nil && (r.DeleteMarkerReplication == nil || !slices.Contains(enabledOnly, r.DeleteMarkerReplication.Status)):
			return malformedXML()
		case r.Filter != nil && r.Priority != nil && priorities[*r.Priority]:
			return invalidRequest("Found duplicate priority " + strconv.Itoa(int(*r.Priority)) + " in replication configuration.")
		case r.ID != "" && ids[r.ID]:
			return invalidArgument("Rule Id must be unique.")
		case len(r.ID) > maxRuleIDLength:
			return invalidArgument("ID length should not exceed allowed limit of 255")
		case r.Destination.StorageClass != "" && !slices.Contains(storageClasses, r.Destination.StorageClass):
			return malformedXML()
		case name == source.name:
			return invalidRequest("Destination bucket cannot be the same as the source bucket.")
		}
		if r.Priority != nil {
			priorities[*r.Priority] = true
		}
		ids[r.ID] = true
		if c := r.SourceSelectionCriteria; c != nil && c.SseKmsEncryptedObjects != nil && c.SseKmsEncryptedObjects.Status == "Enabled" &&
			(r.Destination.EncryptionConfiguration == nil || r.Destination.EncryptionConfiguration.ReplicaKmsKeyID == "") {
			return invalidRequest("ReplicaKmsKeyID must be specified if SseKmsEncryptedObjects tag is present.")
		}
		dest, err := s.lookupBucket(ctx, name)
		var e *awserr.Error
		switch {
		case errors.As(err, &e) && e.Code() == "NoSuchBucket":
			return invalidRequest("Destination bucket must exist.")
		case err != nil:
			return err
		case dest.versioning != versioningEnabled:
			return invalidRequest("Destination bucket must have versioning enabled.")
		}
	}
	return nil
}

// PutBucketReplication sets a bucket's replication configuration. New versions that match
// it are replicated from then on.
func (s *Service) PutBucketReplication(ctx context.Context, in *gen.PutBucketReplicationRequest) (*gen.Unit, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	if err := s.checkReplication(ctx, b, in.ReplicationConfiguration); err != nil {
		return nil, err
	}
	text, _ := json.Marshal(in.ReplicationConfiguration) // It holds only strings and numbers.
	_, err = s.db.ExecContext(ctx, `UPDATE buckets SET replication = ? WHERE name = ?`, string(text), in.Bucket)
	return &gen.Unit{}, err
}

// parseReplication reads a stored replication configuration, which is nil if there's none.
func parseReplication(text string) (*gen.ReplicationConfiguration, error) {
	if text == "" {
		return nil, nil
	}
	var c gen.ReplicationConfiguration
	return &c, json.Unmarshal([]byte(text), &c)
}

// GetBucketReplication returns a bucket's replication configuration.
func (s *Service) GetBucketReplication(ctx context.Context, in *gen.GetBucketReplicationRequest) (*gen.GetBucketReplicationOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	c, err := parseReplication(b.replication)
	switch {
	case err != nil:
		return nil, err
	case c == nil:
		e := s3Error("ReplicationConfigurationNotFoundError", http.StatusNotFound, "The replication configuration was not found")
		e.Fields = map[string]any{"BucketName": in.Bucket}
		return nil, e
	}
	return &gen.GetBucketReplicationOutput{ReplicationConfiguration: c}, nil
}

// DeleteBucketReplication removes a bucket's replication configuration. Versions already
// waiting are still replicated.
func (s *Service) DeleteBucketReplication(ctx context.Context, in *gen.DeleteBucketReplicationRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET replication = '' WHERE name = ?`, in.Bucket)
	return &gen.Unit{}, err
}

// matchReplication finds the rule that replicates a version: the enabled rule with the
// highest priority, or the first, whose filter matches.
func matchReplication(c *gen.ReplicationConfiguration, o object) (gen.ReplicationRule, bool) {
	var best gen.ReplicationRule
	found := false
	for _, r := range c.Rules {
		prefix, tags := replicationFilter(r)
		matches := r.Status == "Enabled" && strings.HasPrefix(o.key, prefix) && !slices.ContainsFunc(tags, func(t gen.Tag) bool { return !slices.Contains(o.tags, t) })
		if matches && (!found || deref(r.Priority) > deref(best.Priority)) {
			best, found = r, true
		}
	}
	return best, found
}

// queueReplication marks a new version for replication, in the transaction that wrote it,
// if the bucket's configuration replicates it. Replicas are written by replicate, which
// doesn't come here, so a replica is never replicated again, as on S3.
func (s *Service) queueReplication(ctx context.Context, tx *sql.Tx, replication string, o object) error {
	c, err := parseReplication(replication)
	if err != nil || c == nil {
		return err
	}
	r, ok := matchReplication(c, o)
	if !ok || o.deleteMarker && (r.DeleteMarkerReplication == nil || r.DeleteMarkerReplication.Status != "Enabled") {
		return nil
	}
	dest, _ := destinationBucket(r.Destination) // Validated when the configuration was set.
	job, _ := json.Marshal(replicationJob{Bucket: o.bucket, Key: o.key, Version: o.version, Destination: dest, StorageClass: r.Destination.StorageClass,
		Marker: o.deleteMarker}) // It holds only strings.
	if !o.deleteMarker {
		if err := setReplication(ctx, tx, o, replicationPending); err != nil {
			return err
		}
	}
	return events.Append(ctx, tx, events.New("aws.s3", ReplicationEvent, o.bucket+"/"+o.key, job, s.clock.Now()))
}

func setReplication(ctx context.Context, tx *sql.Tx, o object, status string) error {
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO object_replication (bucket, key, version, status) VALUES (?, ?, ?, ?)`, o.bucket, o.key, o.version, status)
	return err
}

// loadReplication reads a version's replication status, which is empty if it has none.
func loadReplication(ctx context.Context, q querier, o *object) error {
	err := q.QueryRowContext(ctx, `SELECT status FROM object_replication WHERE bucket = ? AND key = ? AND version = ?`, o.bucket, o.key, o.version).
		Scan(&o.replication)
	if errors.Is(err, sql.ErrNoRows) {
		o.replication = ""
		return nil
	}
	return err
}

// replicate copies a version to its destination, keeping its version ID, as the event bus
// asks. Delivery is at least once, so copying the same version again replaces it. A version
// gone meanwhile is skipped, and a destination that's gone or no longer versioned fails it.
func (s *Service) replicate(ctx context.Context, ev events.Event) error {
	var job replicationJob
	if err := json.Unmarshal(ev.Data, &job); err != nil {
		return nil // Not one of ours: there's nothing to retry.
	}
	return store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		src, found, err := findVersion(ctx, tx, job.Bucket, job.Key, job.Version)
		if err != nil || !found {
			return err
		}
		var versioning string
		err = tx.QueryRowContext(ctx, `SELECT versioning FROM buckets WHERE name = ?`, job.Destination).Scan(&versioning)
		switch {
		case errors.Is(err, sql.ErrNoRows) || err == nil && versioning != versioningEnabled:
			return setReplication(ctx, tx, src, replicationFailed)
		case err != nil:
			return err
		}
		if err := loadParts(ctx, tx, &src); err != nil {
			return err
		}
		replica := src
		replica.bucket, replica.lock, replica.replication = job.Destination, objectLock{}, replicationReplica
		if job.StorageClass != "" && !replica.deleteMarker {
			replica.storageClass = job.StorageClass
		}
		if _, err := insertObject(ctx, tx, replica); err != nil {
			return err
		}
		if job.Marker {
			return nil
		}
		if err := setReplication(ctx, tx, replica, replicationReplica); err != nil {
			return err
		}
		return setReplication(ctx, tx, src, replicationCompleted)
	})
}
