package s3

import (
	"testing"

	"github.com/jyotipmishra/nexusstack/kernel/events"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const replicationRole = "arn:aws:iam::" + account + ":role/replication"

// replicating creates versioned buckets src and dst.
func replicating(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	for _, name := range []string{"src", "dst"} {
		e.create(t, e.ctx, name, nil)
		e.setVersioning(t, name, "Enabled")
	}
	return e
}

func rule(id, prefix string, priority int32, dest string) gen.ReplicationRule {
	return gen.ReplicationRule{ID: id, Status: "Enabled", Priority: &priority, Filter: &gen.ReplicationRuleFilter{Prefix: prefix},
		DeleteMarkerReplication: &gen.DeleteMarkerReplication{Status: "Enabled"}, Destination: &gen.Destination{Bucket: "arn:aws:s3:::" + dest}}
}

func (e *env) putReplication(bucket string, rules ...gen.ReplicationRule) error {
	_, err := e.s.PutBucketReplication(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketReplicationRequest{Bucket: bucket,
		ReplicationConfiguration: &gen.ReplicationConfiguration{Role: replicationRole, Rules: rules}})
	return err
}

func (e *env) replicateAll(t *testing.T) {
	t.Helper()
	if _, err := e.bus.Drain(e.ctx); err != nil {
		t.Fatal(err)
	}
}

func (e *env) status(t *testing.T, bucket, key, version string) string {
	t.Helper()
	out, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: bucket, Key: key, VersionId: version})
	if err != nil {
		t.Fatal(err)
	}
	return out.ReplicationStatus
}

func TestBucketReplication(t *testing.T) {
	e := replicating(t)
	_, err := e.s.GetBucketReplication(e.ctx, &gen.GetBucketReplicationRequest{Bucket: "src"})
	if e := wantCode(t, err, "ReplicationConfigurationNotFoundError", 404); e.Fields["BucketName"] != "src" {
		t.Fatal(e.Fields)
	}
	r := rule("docs", "docs/", 1, "dst")
	r.Destination.StorageClass = "STANDARD_IA"
	if err := e.putReplication("src", r); err != nil {
		t.Fatal(err)
	}
	got, err := e.s.GetBucketReplication(e.ctx, &gen.GetBucketReplicationRequest{Bucket: "src"})
	if c := got.ReplicationConfiguration; err != nil || c.Role != replicationRole || c.Rules[0].Destination.StorageClass != "STANDARD_IA" {
		t.Fatalf("%+v %v", got, err)
	}
	// Versioning can't be suspended while the bucket replicates.
	_, err = e.s.PutBucketVersioning(e.ctx, &gen.PutBucketVersioningRequest{Bucket: "src", VersioningConfiguration: &gen.VersioningConfiguration{Status: "Suspended"}})
	wantCode(t, err, "InvalidBucketState", 409)
	if _, err := e.s.DeleteBucketReplication(e.ctx, &gen.DeleteBucketReplicationRequest{Bucket: "src"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetBucketReplication(e.ctx, &gen.GetBucketReplicationRequest{Bucket: "src"})
	wantCode(t, err, "ReplicationConfigurationNotFoundError", 404)
}

func TestReplicationErrors(t *testing.T) {
	e := replicating(t)
	e.create(t, e.ctx, "plain", nil)
	_, err := e.s.PutBucketReplication(e.ctx, &gen.PutBucketReplicationRequest{Bucket: "src", ReplicationConfiguration: &gen.ReplicationConfiguration{Role: replicationRole}})
	wantCode(t, err, "InvalidRequest", 400)
	wantCode(t, e.putReplication("plain", rule("", "", 1, "dst")), "InvalidRequest", 400)
	_, err = e.s.PutBucketReplication(withHeaders(e.ctx, "Content-MD5", "x"), &gen.PutBucketReplicationRequest{Bucket: "src",
		ReplicationConfiguration: &gen.ReplicationConfiguration{Role: "arn:aws:iam::" + account + ":user/me", Rules: []gen.ReplicationRule{rule("", "", 1, "dst")}}})
	wantCode(t, err, "InvalidArgument", 400)
	change := func(f func(*gen.ReplicationRule)) gen.ReplicationRule {
		r := rule("", "", 1, "dst")
		f(&r)
		return r
	}
	kms := change(func(r *gen.ReplicationRule) {
		r.SourceSelectionCriteria = &gen.SourceSelectionCriteria{SseKmsEncryptedObjects: &gen.SseKmsEncryptedObjects{Status: "Enabled"}}
	})
	for _, tc := range []struct {
		name  string
		rules []gen.ReplicationRule
		code  string
	}{
		{"no rules", nil, "MalformedXML"},
		{"status", []gen.ReplicationRule{change(func(r *gen.ReplicationRule) { r.Status = "On" })}, "MalformedXML"},
		{"destination", []gen.ReplicationRule{change(func(r *gen.ReplicationRule) { r.Destination.Bucket = "dst" })}, "MalformedXML"},
		{"no destination", []gen.ReplicationRule{change(func(r *gen.ReplicationRule) { r.Destination = nil })}, "MalformedXML"},
		{"prefix and filter", []gen.ReplicationRule{change(func(r *gen.ReplicationRule) { r.Prefix = "a" })}, "MalformedXML"},
		{"filter without delete markers", []gen.ReplicationRule{change(func(r *gen.ReplicationRule) { r.DeleteMarkerReplication = nil })}, "MalformedXML"},
		{"storage class", []gen.ReplicationRule{change(func(r *gen.ReplicationRule) { r.Destination.StorageClass = "CHEAP" })}, "MalformedXML"},
		{"duplicate priority", []gen.ReplicationRule{rule("a", "a", 1, "dst"), rule("b", "b", 1, "dst")}, "InvalidRequest"},
		{"duplicate ID", []gen.ReplicationRule{rule("a", "a", 1, "dst"), rule("a", "b", 2, "dst")}, "InvalidArgument"},
		{"long ID", []gen.ReplicationRule{rule(string(make([]byte, 256)), "", 1, "dst")}, "InvalidArgument"},
		{"same bucket", []gen.ReplicationRule{rule("", "", 1, "src")}, "InvalidRequest"},
		{"KMS without a key", []gen.ReplicationRule{kms}, "InvalidRequest"},
		{"missing destination", []gen.ReplicationRule{rule("", "", 1, "nowhere")}, "InvalidRequest"},
		{"unversioned destination", []gen.ReplicationRule{rule("", "", 1, "plain")}, "InvalidRequest"},
	} {
		t.Run(tc.name, func(t *testing.T) { wantCode(t, e.putReplication("src", tc.rules...), tc.code, 400) })
	}
	// Legacy prefix rules need no delete marker setting or priority.
	legacy := gen.ReplicationRule{Status: "Enabled", Prefix: "old/", Destination: &gen.Destination{Bucket: "arn:aws:s3:::dst"}}
	kms.Destination.EncryptionConfiguration = &gen.EncryptionConfiguration{ReplicaKmsKeyID: "k"}
	kms.Priority = ptr(int32(2))
	if err := e.putReplication("src", legacy, kms); err != nil {
		t.Fatal(err)
	}
	e.put(t, e.ctx, "src", "old/a", "x")
	if got := e.status(t, "src", "old/a", ""); got != "PENDING" {
		t.Fatal(got)
	}
	// A rule can filter by a single tag.
	byTag := rule("", "", 1, "dst")
	byTag.Filter = &gen.ReplicationRuleFilter{Tag: &gen.Tag{Key: "k", Value: "v"}}
	if err := e.putReplication("src", byTag); err != nil {
		t.Fatal(err)
	}
	e.put(t, e.ctx, "src", "tagged", "x", func(in *gen.PutObjectRequest) { in.Tagging = "k=v" })
	e.put(t, e.ctx, "src", "untagged", "x")
	if e.status(t, "src", "tagged", "") != "PENDING" || e.status(t, "src", "untagged", "") != "" {
		t.Fatal(e.status(t, "src", "tagged", ""), e.status(t, "src", "untagged", ""))
	}
	// A destination that can't be read fails the request.
	e.sabotage(t, `UPDATE buckets SET public_access = 'x' WHERE name = 'dst'`)
	wantInternal(t, e.putReplication("src", rule("", "", 1, "dst")))
	e.sabotage(t, `UPDATE buckets SET public_access = 15 WHERE name = 'dst'`)
	wantCode(t, e.putReplication("missing", rule("", "", 1, "dst")), "NoSuchBucket", 404)
	_, err = e.s.GetBucketReplication(e.ctx, &gen.GetBucketReplicationRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
	_, err = e.s.DeleteBucketReplication(e.ctx, &gen.DeleteBucketReplicationRequest{Bucket: "missing"})
	wantCode(t, err, "NoSuchBucket", 404)
}

func TestReplication(t *testing.T) {
	e := replicating(t)
	e.create(t, e.ctx, "archive", nil)
	e.setVersioning(t, "archive", "Enabled")
	r := rule("docs", "docs/", 1, "dst")
	r.Destination.StorageClass = "STANDARD_IA"
	tagged := rule("tagged", "", 2, "archive")
	tagged.Filter = &gen.ReplicationRuleFilter{And: &gen.ReplicationRuleAndOperator{Prefix: "docs/", Tags: []gen.Tag{{Key: "keep", Value: "yes"}}}}
	disabled := rule("off", "", 3, "archive")
	disabled.Status = "Disabled"
	if err := e.putReplication("src", r, tagged, disabled); err != nil {
		t.Fatal(err)
	}
	v := e.put(t, e.ctx, "src", "docs/a.txt", "hello", func(in *gen.PutObjectRequest) { in.Tagging = "team=x" }).VersionId
	e.put(t, e.ctx, "src", "other.txt", "x")
	if got := e.status(t, "src", "docs/a.txt", ""); got != "PENDING" {
		t.Fatal(got)
	}
	e.replicateAll(t)

	// The replica keeps the version ID, contents and tags, in the destination's storage class.
	if got := e.status(t, "src", "docs/a.txt", ""); got != "COMPLETED" {
		t.Fatal(got)
	}
	out, data := e.get(t, &gen.GetObjectRequest{Bucket: "dst", Key: "docs/a.txt"})
	if data != "hello" || out.VersionId != v || out.ReplicationStatus != "REPLICA" || out.StorageClass != "STANDARD_IA" || *out.TagCount != 1 {
		t.Fatalf("%q %+v", data, out)
	}
	if got := e.status(t, "src", "other.txt", ""); got != "" {
		t.Fatal(got)
	}
	// The highest-priority rule that matches wins.
	e.put(t, e.ctx, "src", "docs/b.txt", "kept", func(in *gen.PutObjectRequest) { in.Tagging = "keep=yes" })
	e.replicateAll(t)
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "archive", Key: "docs/b.txt"}); data != "kept" {
		t.Fatal(data)
	}
	// Multipart objects are replicated with their parts.
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{Bucket: "src", Key: "docs/big.txt"})
	p := e.uploadPart(t, "docs/big.txt", id, 1, "parts", func(in *gen.UploadPartRequest) { in.Bucket = "src" })
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "src", Key: "docs/big.txt", UploadId: id, MultipartUpload: completed(p)}); err != nil {
		t.Fatal(err)
	}
	e.replicateAll(t)
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "dst", Key: "docs/big.txt", PartNumber: ptr(int32(1))}); data != "parts" {
		t.Fatal(data)
	}

	// Delete markers are replicated when the rule says so. Deleting a version isn't.
	marker, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "src", Key: "docs/a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "src", Key: "docs/b.txt", VersionId: e.latestVersion(t, "src", "docs/b.txt")}); err != nil {
		t.Fatal(err)
	}
	e.replicateAll(t)
	listing, _ := e.versions(t, gen.ListObjectVersionsRequest{Bucket: "dst", Prefix: "docs/a"})
	if listing != "docs/a.txt@"+v+" docs/a.txt@marker*" {
		t.Fatal(listing, marker.VersionId)
	}
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "archive", Key: "docs/b.txt"}); data != "kept" {
		t.Fatal(data)
	}
	r.DeleteMarkerReplication.Status = "Disabled"
	if err := e.putReplication("src", r); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "src", Key: "docs/big.txt"}); err != nil {
		t.Fatal(err)
	}
	e.replicateAll(t)
	if _, data := e.get(t, &gen.GetObjectRequest{Bucket: "dst", Key: "docs/big.txt"}); data != "parts" {
		t.Fatal(data)
	}
}

func (e *env) latestVersion(t *testing.T, bucket, key string) string {
	t.Helper()
	out, err := e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: bucket, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	return out.VersionId
}

func TestReplicationFailures(t *testing.T) {
	e := replicating(t)
	if err := e.putReplication("src", rule("", "", 1, "dst")); err != nil {
		t.Fatal(err)
	}
	// A destination that stops being versioned, or goes, fails what's waiting.
	e.put(t, e.ctx, "src", "a", "x")
	e.setVersioning(t, "dst", "Suspended")
	e.replicateAll(t)
	if got := e.status(t, "src", "a", ""); got != "FAILED" {
		t.Fatal(got)
	}
	e.put(t, e.ctx, "src", "b", "x")
	if _, err := e.s.DeleteBucket(e.ctx, &gen.DeleteBucketRequest{Bucket: "dst"}); err != nil {
		t.Fatal(err)
	}
	e.replicateAll(t)
	if got := e.status(t, "src", "b", ""); got != "FAILED" {
		t.Fatal(got)
	}
	// A version deleted before it's replicated is skipped, and so is an event that isn't a job.
	e.create(t, e.ctx, "dst", nil)
	e.setVersioning(t, "dst", "Enabled")
	v := e.put(t, e.ctx, "src", "c", "x").VersionId
	if _, err := e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "src", Key: "c", VersionId: v}); err != nil {
		t.Fatal(err)
	}
	e.replicateAll(t)
	if err := e.s.replicate(e.ctx, events.Event{Data: []byte("not json")}); err != nil {
		t.Fatal(err)
	}
}

func TestReplicationDatabaseFailures(t *testing.T) {
	e := replicating(t)
	if err := e.putReplication("src", rule("", "", 1, "dst")); err != nil {
		t.Fatal(err)
	}
	job := func(key string) events.Event {
		return events.Event{Data: []byte(`{"Bucket":"src","Key":"` + key + `","Version":"` + e.latestVersion(t, "src", key) + `","Destination":"dst"}`)}
	}
	e.put(t, e.ctx, "src", "k", "x")
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{Bucket: "src", Key: "big"})
	p := e.uploadPart(t, "big", id, 1, "part", func(in *gen.UploadPartRequest) { in.Bucket = "src" })
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "src", Key: "big", UploadId: id, MultipartUpload: completed(p)}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, sabotage, undo string }{
		{"replica", `CREATE TRIGGER t BEFORE INSERT ON objects BEGIN SELECT RAISE(ABORT, 'broken'); END`, `DROP TRIGGER t`},
		{"status", `CREATE TRIGGER t BEFORE INSERT ON object_replication BEGIN SELECT RAISE(ABORT, 'broken'); END`, `DROP TRIGGER t`},
		{"parts", `CREATE TABLE gone AS SELECT * FROM object_parts; DROP TABLE object_parts`, `CREATE TABLE object_parts AS SELECT * FROM gone`},
		{"destination", `ALTER TABLE buckets RENAME COLUMN versioning TO v`, `ALTER TABLE buckets RENAME COLUMN v TO versioning`},
	} {
		ev := job("k")
		if tc.name == "parts" {
			ev = job("big")
		}
		e.sabotage(t, tc.sabotage)
		if err := e.s.replicate(e.ctx, ev); err == nil {
			t.Errorf("%s: no error", tc.name)
		}
		e.sabotage(t, tc.undo)
	}
	// A replica whose status can't be saved fails, after the replica is written.
	e.sabotage(t, `CREATE TRIGGER t AFTER INSERT ON object_replication WHEN NEW.status = 'COMPLETED' BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	if err := e.s.replicate(e.ctx, job("k")); err == nil {
		t.Fatal("no error")
	}
	// Queueing fails the write it belongs to.
	e.sabotage(t, `DROP TRIGGER t; CREATE TRIGGER t BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err := e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "src", Key: "k", Body: body("x")})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER t; CREATE TRIGGER t BEFORE INSERT ON object_replication BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "src", Key: "k", Body: body("x")})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER t; ALTER TABLE object_replication RENAME TO r`)
	_, err = e.s.HeadObject(e.ctx, &gen.HeadObjectRequest{Bucket: "src", Key: "k"})
	wantInternal(t, err)
	e.sabotage(t, `ALTER TABLE r RENAME TO object_replication`)
	e.sabotage(t, `UPDATE buckets SET replication = 'not json' WHERE name = 'src'`)
	_, err = e.s.PutObject(e.ctx, &gen.PutObjectRequest{Bucket: "src", Key: "k", Body: body("x")})
	wantInternal(t, err)
	_, err = e.s.GetBucketReplication(e.ctx, &gen.GetBucketReplicationRequest{Bucket: "src"})
	wantInternal(t, err)
	latest := e.latestVersion(t, "src", "k")
	e.sabotage(t, `DROP TABLE object_replication`)
	_, err = e.s.DeleteObject(e.ctx, &gen.DeleteObjectRequest{Bucket: "src", Key: "k", VersionId: latest})
	wantInternal(t, err)
	e.sabotage(t, `CREATE TRIGGER t BEFORE UPDATE ON buckets BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	wantInternal(t, e.putReplication("src", rule("", "", 1, "dst")))
	_, err = e.s.DeleteBucketReplication(e.ctx, &gen.DeleteBucketReplicationRequest{Bucket: "src"})
	wantInternal(t, err)
	e.sabotage(t, `DROP TRIGGER t; ALTER TABLE buckets DROP COLUMN replication`)
	_, err = e.s.GetBucketReplication(e.ctx, &gen.GetBucketReplicationRequest{Bucket: "src"})
	wantInternal(t, err)
	e.sabotage(t, `ALTER TABLE buckets RENAME COLUMN account TO a`)
	wantInternal(t, e.putReplication("src", rule("", "", 1, "dst")))
}
