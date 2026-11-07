package blob

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"pgregory.net/rapid"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
)

const crashDirEnv = "NEXUS_BLOB_CRASH_DIR"

var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func newStore(t testing.TB) *Store {
	t.Helper()
	s := New(t.TempDir(), clock.NewFake(start))
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	return s
}

func put(t testing.TB, s *Store, content string) Ref {
	t.Helper()
	ref, err := s.Put(strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func read(t testing.TB, s *Store, hash string) string {
	t.Helper()
	r, err := s.Open(hash)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func tempFiles(t *testing.T, s *Store) int {
	t.Helper()
	entries, err := os.ReadDir(s.tempDir())
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestPutAndOpen(t *testing.T) {
	s := newStore(t)
	ref := put(t, s, "hello")
	// Known values, so the hashes are checked against something independent of the code.
	if ref.SHA256 != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("sha256 = %s", ref.SHA256)
	}
	if ref.MD5 != "5d41402abc4b2a76b9719d911017c592" || ref.Size != 5 {
		t.Fatalf("%+v", ref)
	}
	if got := read(t, s, ref.SHA256); got != "hello" {
		t.Fatalf("read %q", got)
	}
	if n := tempFiles(t, s); n != 0 {
		t.Fatalf("%d temporary files left", n)
	}
}

func TestEmptyContent(t *testing.T) {
	s := newStore(t)
	ref := put(t, s, "")
	if ref.Size != 0 || read(t, s, ref.SHA256) != "" {
		t.Fatalf("%+v", ref)
	}
}

func TestIdenticalContentIsStoredOnce(t *testing.T) {
	s := newStore(t)
	first, second := put(t, s, "same"), put(t, s, "same")
	if first != second {
		t.Fatalf("%+v vs %+v", first, second)
	}
	count := 0
	err := filepath.WalkDir(s.dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			count++
		}
		return err
	})
	if err != nil || count != 1 {
		t.Fatalf("%d files, %v", count, err)
	}
}

func TestOpenSupportsSeeking(t *testing.T) {
	s := newStore(t)
	r, err := s.Open(put(t, s, "0123456789").SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Seek(5, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil || string(b) != "56789" {
		t.Fatalf("%q, %v", b, err)
	}
}

func TestOpenRejectsAnythingButAHash(t *testing.T) {
	s := newStore(t)
	secret := filepath.Join(s.dir, "..", "secret")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "abc", "../secret", "../../etc/passwd", strings.Repeat("Z", 64), strings.Repeat("a", 65), strings.Repeat("a", 62) + "/.", strings.Repeat("A", 64)} {
		if _, err := s.Open(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("Open(%q) = %v", bad, err)
		}
	}
}

func FuzzOpenNeverEscapes(f *testing.F) {
	f.Add("../../etc/passwd")
	f.Add(strings.Repeat("a", 64))
	f.Fuzz(func(t *testing.T, hash string) {
		s := New(t.TempDir(), clock.Real{})
		r, err := s.Open(hash)
		if err == nil {
			_ = r.Close()
			t.Fatalf("opened %q in an empty store", hash)
		}
		if !errors.Is(err, ErrInvalid) && !validHash.MatchString(hash) {
			t.Fatalf("%q reached the file system: %v", hash, err)
		}
	})
}

func TestOpenMissingBlob(t *testing.T) {
	s := newStore(t)
	if _, err := s.Open(strings.Repeat("a", 64)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenReportsOtherErrors(t *testing.T) {
	s := newStore(t)
	hash := strings.Repeat("a", 64)
	// A file where a directory should be fails in a way that isn't "not found".
	if err := os.WriteFile(filepath.Join(s.dir, "aa"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := s.Open(hash)
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
}

func TestInitRemovesUnfinishedWrites(t *testing.T) {
	s := newStore(t)
	kept := put(t, s, "finished")
	leftover := filepath.Join(s.tempDir(), "put-123")
	if err := os.WriteFile(leftover, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("leftover remains: %v", err)
	}
	if read(t, s, kept.SHA256) != "finished" {
		t.Fatal("Init damaged a finished blob")
	}
}

func TestInitFailsForAnUnusableDirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New(filepath.Join(file, "sub"), clock.Real{}).Init(); err == nil {
		t.Fatal("expected an error")
	}
}

// fakeFile fails on chosen operations, and otherwise writes to a real temporary file.
type fakeFile struct {
	*os.File
	syncErr, closeErr error
}

func (f *fakeFile) Sync() error {
	if f.syncErr != nil {
		return f.syncErr
	}
	return f.File.Sync()
}

func (f *fakeFile) Close() error {
	err := f.File.Close()
	if f.closeErr != nil {
		return f.closeErr
	}
	return err
}

func TestPutFailuresLeaveNothingBehind(t *testing.T) {
	boom := errors.New("disk failure")
	withFile := func(syncErr, closeErr error) func(*Store) {
		return func(s *Store) {
			s.createTemp = func(d string) (file, error) {
				f, err := os.CreateTemp(d, "put-")
				return &fakeFile{File: f, syncErr: syncErr, closeErr: closeErr}, err
			}
		}
	}
	for name, tc := range map[string]struct {
		breakIt func(*Store)
		reader  io.Reader
		want    string
	}{
		"create": {func(s *Store) { s.createTemp = func(string) (file, error) { return nil, boom } }, strings.NewReader("x"), "create temporary"},
		"read":   {func(*Store) {}, iotest.ErrReader(boom), "write blob"},
		"sync":   {withFile(boom, nil), strings.NewReader("x"), "flush blob"},
		"close":  {withFile(nil, boom), strings.NewReader("x"), "close blob"},
		"rename": {func(s *Store) { s.rename = func(string, string) error { return boom } }, strings.NewReader("x"), "publish blob"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			tc.breakIt(s)
			_, err := s.Put(tc.reader)
			if !errors.Is(err, boom) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v", err)
			}
			if n := tempFiles(t, s); n != 0 {
				t.Fatalf("%d temporary files left", n)
			}
			hash := sha256.Sum256([]byte("x"))
			if _, err := s.Open(hex.EncodeToString(hash[:])); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a failed Put left a blob: %v", err)
			}
		})
	}
}

func TestPutReportsDirectoryFailures(t *testing.T) {
	s := newStore(t)
	sum := sha256.Sum256([]byte("x"))
	hash := hex.EncodeToString(sum[:])
	blocker := filepath.Join(s.dir, hash[:2])
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(strings.NewReader("x")); err == nil || !strings.Contains(err.Error(), "create blob directory") {
		t.Fatalf("err = %v", err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("sync failed")
	s.syncDir = func(string) error { return boom }
	if _, err := s.Put(strings.NewReader("x")); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestSyncDir(t *testing.T) {
	if err := syncDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := syncDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected an error")
	}
}

func backdate(t *testing.T, s *Store, hash string, age time.Duration) {
	t.Helper()
	when := s.clock.Now().Add(-age)
	if err := os.Chtimes(s.path(hash), when, when); err != nil {
		t.Fatal(err)
	}
}

func TestGCRemovesOnlyOldUnreferencedBlobs(t *testing.T) {
	s := newStore(t)
	inUse, unused, young, exact := put(t, s, "in use"), put(t, s, "unused"), put(t, s, "young"), put(t, s, "exact")
	backdate(t, s, inUse.SHA256, 2*time.Hour)
	backdate(t, s, unused.SHA256, 2*time.Hour)
	backdate(t, s, young.SHA256, time.Hour-time.Second)
	backdate(t, s, exact.SHA256, time.Hour) // Exactly at the limit counts as old enough.
	if err := os.WriteFile(filepath.Join(s.dir, "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := s.GC(func(hash string) (bool, error) { return hash == inUse.SHA256, nil }, time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("removed %d, %v", n, err)
	}
	if read(t, s, inUse.SHA256) != "in use" || read(t, s, young.SHA256) != "young" {
		t.Fatal("GC removed a blob it should have kept")
	}
	for _, gone := range []Ref{unused, exact} {
		if _, err := s.Open(gone.SHA256); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s should be gone: %v", gone.SHA256, err)
		}
	}
	if _, err := os.Stat(filepath.Join(s.dir, "notes.txt")); err != nil {
		t.Fatal("GC touched a file that isn't a blob")
	}
}

func TestPutRenewsAgeForGC(t *testing.T) {
	s := New(t.TempDir(), clock.Real{})
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	ref := put(t, s, "again")
	backdate(t, s, ref.SHA256, 2*time.Hour)
	put(t, s, "again")
	n, err := s.GC(func(string) (bool, error) { return false, nil }, time.Hour)
	if err != nil || n != 0 {
		t.Fatalf("removed %d, %v", n, err)
	}
}

type badEntry struct {
	fs.DirEntry
	name string
	err  error
}

func (b badEntry) Name() string               { return b.name }
func (b badEntry) IsDir() bool                { return false }
func (b badEntry) Info() (fs.FileInfo, error) { return nil, b.err }

func TestGCReportsFailures(t *testing.T) {
	boom := errors.New("boom")
	never := func(string) (bool, error) { return false, nil }

	s := newStore(t)
	s.walk = func(string, fs.WalkDirFunc) error { return boom }
	if _, err := s.GC(never, 0); !errors.Is(err, boom) {
		t.Errorf("walk: %v", err)
	}

	s = newStore(t)
	s.walk = func(root string, fn fs.WalkDirFunc) error { return fn(root, nil, boom) }
	if _, err := s.GC(never, 0); !errors.Is(err, boom) {
		t.Errorf("visit: %v", err)
	}

	s = newStore(t)
	s.walk = func(root string, fn fs.WalkDirFunc) error {
		return fn(root, badEntry{name: strings.Repeat("a", 64), err: boom}, nil)
	}
	if _, err := s.GC(never, 0); !errors.Is(err, boom) {
		t.Errorf("info: %v", err)
	}

	s = newStore(t)
	backdate(t, s, put(t, s, "x").SHA256, time.Hour)
	if _, err := s.GC(func(string) (bool, error) { return false, boom }, 0); !errors.Is(err, boom) {
		t.Errorf("live: %v", err)
	}

	s = newStore(t)
	backdate(t, s, put(t, s, "x").SHA256, time.Hour)
	s.remove = func(string) error { return boom }
	if n, err := s.GC(never, 0); !errors.Is(err, boom) || n != 0 {
		t.Errorf("remove: %d, %v", n, err)
	}
}

func TestPropertyContentRoundTrips(t *testing.T) {
	s := newStore(t)
	rapid.Check(t, func(rt *rapid.T) {
		content := rapid.SliceOf(rapid.Byte()).Draw(rt, "content")
		ref, err := s.Put(bytes.NewReader(content))
		if err != nil {
			rt.Fatal(err)
		}
		if got := read(t, s, ref.SHA256); got != string(content) {
			rt.Fatalf("read %q, want %q", got, content)
		}
		if ref.Size != int64(len(content)) {
			rt.Fatalf("size %d, want %d", ref.Size, len(content))
		}
	})
}

// TestCrashHelper isn't a real test. It's the process TestBlobsSurviveACrash kills.
func TestCrashHelper(t *testing.T) {
	dir := os.Getenv(crashDirEnv)
	if dir == "" {
		t.Skip("only runs as a child of TestBlobsSurviveACrash")
	}
	s := New(dir, clock.Real{})
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		content := strings.Repeat(fmt.Sprintf("%d-%d;", os.Getpid(), i), 2000)
		ref, err := s.Put(strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println("ACK", ref.SHA256)
	}
}

// TestBlobsSurviveACrash force-kills a process mid-write, and checks that every blob it
// acknowledged is intact and that no partial blob became visible.
func TestBlobsSurviveACrash(t *testing.T) {
	dir := t.TempDir()
	acked := map[string]bool{}
	for range 3 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelper$")
		cmd.Env = append(os.Environ(), crashDirEnv+"="+dir)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(out)
		for n := 0; n < 30 && sc.Scan(); {
			if hash, found := strings.CutPrefix(sc.Text(), "ACK "); found {
				acked[hash] = true
				n++
			}
		}
		if err := cmd.Process.Kill(); err != nil { // SIGKILL: no cleanup runs.
			t.Fatal(err)
		}
		_ = cmd.Wait()
	}
	if len(acked) < 90 {
		t.Fatalf("helper only acknowledged %d blobs", len(acked))
	}

	s := New(dir, clock.Real{})
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	for hash := range acked {
		sum := sha256.Sum256([]byte(read(t, s, hash)))
		if got := hex.EncodeToString(sum[:]); got != hash {
			t.Fatalf("acknowledged blob %s is damaged: it hashes to %s", hash, got)
		}
	}
	// Every visible blob must match its name, including any written after the last ack.
	visible := 0
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		visible++
		sum := sha256.Sum256([]byte(read(t, s, d.Name())))
		if got := hex.EncodeToString(sum[:]); got != d.Name() {
			t.Fatalf("partial blob is visible: %s hashes to %s", d.Name(), got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if visible < len(acked) {
		t.Fatalf("%d blobs visible, %d acknowledged", visible, len(acked))
	}
}

func BenchmarkPut1MB(b *testing.B) {
	s := newStore(b)
	content := bytes.Repeat([]byte("x"), 1<<20)
	b.SetBytes(int64(len(content)))
	i := 0
	for b.Loop() {
		i++
		content[0], content[1], content[2] = byte(i), byte(i>>8), byte(i>>16) // Unique, so each write is real.
		if _, err := s.Put(bytes.NewReader(content)); err != nil {
			b.Fatal(err)
		}
	}
}
