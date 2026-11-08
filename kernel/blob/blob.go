// Package blob stores file contents by their SHA-256 hash.
//
// User input, such as an object key, never forms a file path, which rules out path
// traversal. Blobs are immutable, so identical content is stored once and snapshots can
// reference blobs without copying them. A blob appears only once it's fully written and
// flushed to disk, so a crash can't leave a partial one in place.
package blob

import (
	"crypto/md5" //nolint:gosec // Required for S3-compatible ETags, not used for security.
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
)

// Errors returned by Open.
var (
	ErrNotFound = errors.New("blob not found")
	ErrInvalid  = errors.New("invalid blob hash")
)

var validHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Ref identifies stored content.
type Ref struct {
	SHA256 string
	MD5    string // Services that emulate S3 use this for ETags.
	Size   int64
}

// file is the part of *os.File that Put needs, so tests can simulate disk failures.
type file interface {
	io.Writer
	Sync() error
	Close() error
	Name() string
}

// Store keeps blobs under one directory.
type Store struct {
	dir   string
	clock clock.Clock
	// These are replaceable so tests can simulate disk failures.
	createTemp func(dir string) (file, error)
	rename     func(oldPath, newPath string) error
	syncDir    func(dir string) error
	walk       func(root string, fn fs.WalkDirFunc) error
	remove     func(path string) error
}

// New returns a Store for dir. Call Init before using it.
func New(dir string, c clock.Clock) *Store {
	return &Store{
		dir:        dir,
		clock:      c,
		createTemp: func(d string) (file, error) { return os.CreateTemp(d, "put-") },
		rename:     os.Rename,
		syncDir:    syncDir,
		walk:       filepath.WalkDir,
		remove:     os.Remove,
	}
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (s *Store) tempDir() string { return filepath.Join(s.dir, "tmp") }

// Init prepares the directory and removes unfinished writes left by a crash.
func (s *Store) Init() error {
	return errors.Join(os.RemoveAll(s.tempDir()), os.MkdirAll(s.tempDir(), 0o700))
}

func (s *Store) path(hash string) string {
	return filepath.Join(s.dir, hash[:2], hash[2:4], hash)
}

// Put stores everything r provides and returns its identity. Storing content that already
// exists replaces it with identical bytes, which also renews its age for GC.
func (s *Store) Put(r io.Reader) (Ref, error) {
	f, err := s.createTemp(s.tempDir())
	if err != nil {
		return Ref{}, fmt.Errorf("create temporary blob: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }() // Already gone after a successful rename.
	sha, sum := sha256.New(), md5.New()        //nolint:gosec // See the import.
	size, err := io.Copy(io.MultiWriter(f, sha, sum), r)
	if err != nil {
		_ = f.Close()
		return Ref{}, fmt.Errorf("write blob: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return Ref{}, fmt.Errorf("flush blob: %w", err)
	}
	if err := f.Close(); err != nil {
		return Ref{}, fmt.Errorf("close blob: %w", err)
	}
	ref := Ref{SHA256: hex.EncodeToString(sha.Sum(nil)), MD5: hex.EncodeToString(sum.Sum(nil)), Size: size}
	dest := s.path(ref.SHA256)
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return Ref{}, fmt.Errorf("create blob directory: %w", err)
	}
	if err := s.rename(f.Name(), dest); err != nil {
		return Ref{}, fmt.Errorf("publish blob: %w", err)
	}
	if err := s.syncDir(filepath.Dir(dest)); err != nil {
		return Ref{}, fmt.Errorf("flush blob directory: %w", err)
	}
	return ref, nil
}

// File is stored content, open for reading. It supports seeking and reading at an offset,
// for range requests.
type File interface {
	io.ReadSeekCloser
	io.ReaderAt
}

// Open returns stored content for reading.
func (s *Store) Open(hash string) (File, error) {
	if !validHash.MatchString(hash) {
		return nil, ErrInvalid
	}
	f, err := os.Open(s.path(hash))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return f, nil
}

// GC removes blobs that nothing references. live reports whether a hash is still in use.
//
// Blobs younger than minAge are kept, because a service writes the blob first and commits
// its metadata afterward, so a new blob can briefly look unreferenced.
func (s *Store) GC(live func(hash string) (bool, error), minAge time.Duration) (int, error) {
	removed := 0
	cutoff := s.clock.Now().Add(-minAge)
	err := s.walk(s.dir, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() || !validHash.MatchString(d.Name()):
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(cutoff) {
			return nil
		}
		keep, err := live(d.Name())
		if err != nil || keep {
			return err
		}
		if err := s.remove(path); err != nil {
			return err
		}
		removed++
		return nil
	})
	return removed, err
}
