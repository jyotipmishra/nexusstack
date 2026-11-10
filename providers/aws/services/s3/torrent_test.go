package s3

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // BitTorrent identifies pieces by their SHA-1.
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

func (e *env) torrent(t *testing.T, key string) string {
	t.Helper()
	out, err := e.s.GetObjectTorrent(e.ctx, &gen.GetObjectTorrentRequest{Bucket: "bkt", Key: key})
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func pieceSums(data string) string {
	var sums []byte
	for len(data) > 0 {
		n := min(len(data), torrentPieceLength)
		sum := sha1.Sum([]byte(data[:n])) //nolint:gosec // See the import.
		sums, data = append(sums, sum[:]...), data[n:]
	}
	return string(sums)
}

func TestGetObjectTorrent(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "docs/small.txt", "hello")
	want := "d4:infod6:lengthi5e4:name9:small.txt12:piece lengthi262144e6:pieces20:" + pieceSums("hello") + "ee"
	if got := e.torrent(t, "docs/small.txt"); got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	// Larger contents span several pieces, the last one short, across a multipart object's parts.
	id := e.startUpload(t, gen.CreateMultipartUploadRequest{Key: "big"})
	one, two := strings.Repeat("a", 5<<20), strings.Repeat("b", 100)
	p1, p2 := e.uploadPart(t, "big", id, 1, one), e.uploadPart(t, "big", id, 2, two)
	if _, err := e.s.CompleteMultipartUpload(e.ctx, &gen.CompleteMultipartUploadRequest{Bucket: "bkt", Key: "big", UploadId: id, MultipartUpload: completed(p1, p2)}); err != nil {
		t.Fatal(err)
	}
	sums := pieceSums(one + two)
	if got := e.torrent(t, "big"); !strings.Contains(got, "6:pieces420:"+sums) || len(sums) != 21*20 {
		t.Fatalf("%d", len(got))
	}
	// An empty object has no pieces.
	e.put(t, e.ctx, "bkt", "empty", "")
	if got := e.torrent(t, "empty"); !strings.Contains(got, "6:lengthi0e") || !strings.Contains(got, "6:pieces0:") {
		t.Fatal(got)
	}
}

func TestGetObjectTorrentErrors(t *testing.T) {
	e := newEnv(t)
	e.create(t, e.ctx, "bkt", nil)
	e.put(t, e.ctx, "bkt", "k", "x")
	e.put(t, e.ctx, "bkt", "cold", "x", func(in *gen.PutObjectRequest) { in.StorageClass = "GLACIER" })
	e.put(t, e.ctx, "bkt", "huge", "x")
	e.sabotage(t, `UPDATE objects SET size = 5368709120 WHERE key = 'huge'`)
	for _, tc := range []struct {
		key, bucket, code string
		status            int
	}{
		{"huge", "bkt", "InvalidRequest", 400},
		{"cold", "bkt", "InvalidObjectState", 403},
		{"missing", "bkt", "NoSuchKey", 404},
		{"k", "missing", "NoSuchBucket", 404},
	} {
		_, err := e.s.GetObjectTorrent(e.ctx, &gen.GetObjectTorrentRequest{Bucket: tc.bucket, Key: tc.key})
		wantCode(t, err, tc.code, tc.status)
	}

	// Contents that can't be read, or opened, and parts that can't be read are internal errors.
	var hash string
	if err := e.s.db.QueryRow(`SELECT blob FROM objects WHERE key = 'k'`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(e.dir, "blobs", hash[:2], hash[2:4], hash)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := e.s.GetObjectTorrent(e.ctx, &gen.GetObjectTorrentRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
	if err := os.RemoveAll(filepath.Join(e.dir, "blobs", hash[:2])); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.GetObjectTorrent(e.ctx, &gen.GetObjectTorrentRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
	e.sabotage(t, `UPDATE objects SET parts = 1 WHERE key = 'k'`)
	e.sabotage(t, `INSERT INTO object_parts (bucket, key, version, number, blob, size, etag, checksum) VALUES ('bkt', 'k', 'null', 1, 'x', 'bad', '', '')`)
	_, err = e.s.GetObjectTorrent(e.ctx, &gen.GetObjectTorrentRequest{Bucket: "bkt", Key: "k"})
	wantInternal(t, err)
}

func TestBencode(t *testing.T) {
	var w bytes.Buffer
	bencode(&w, map[string]any{"b": int64(-3), "a": "xy", "c": map[string]any{}})
	if w.String() != "d1:a2:xy1:bi-3e1:cdee" {
		t.Fatal(w.String())
	}
}
