// Package store provides one SQLite database per service.
//
// SQLite allows one writer per database, so separate databases keep a heavy
// load on one service from stalling another.
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	_ "modernc.org/sqlite" // Registers the pure-Go SQLite driver.
)

// Durability chooses the trade-off between write speed and power-loss safety.
type Durability string

// Durability settings. Normal survives a process crash but may lose the most
// recent commits on power loss. Full survives both, at a cost in write speed.
const (
	Normal Durability = "NORMAL"
	Full   Durability = "FULL"
)

var serviceName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// versionQuery is a variable so a test can make reading the version fail.
var versionQuery = "PRAGMA user_version"

// Manager opens and owns the databases under one directory.
type Manager struct {
	dir        string
	durability Durability
	mu         sync.Mutex
	dbs        map[string]*sql.DB
}

// New returns a Manager that keeps its databases in dir.
func New(dir string, d Durability) *Manager {
	return &Manager{dir: dir, durability: d, dbs: map[string]*sql.DB{}}
}

// Open returns the database for a service, creating it if needed.
func (m *Manager) Open(service string) (*sql.DB, error) {
	if !serviceName.MatchString(service) {
		return nil, fmt.Errorf("invalid service name %q", service)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if db, ok := m.dbs[service]; ok {
		return db, nil
	}
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous("+string(m.durability)+")")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Set("_txlock", "immediate")
	u := url.URL{Scheme: "file", Path: filepath.Join(m.dir, service+".db"), RawQuery: q.Encode()}
	db, _ := sql.Open("sqlite", u.String()) // Only fails for an unregistered driver.
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s database: %w", service, err)
	}
	m.dbs[service] = db
	return db, nil
}

// Close closes every open database.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var errs []error
	for _, db := range m.dbs {
		errs = append(errs, db.Close())
	}
	m.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// InTx runs fn in a write transaction, committing only if fn succeeds.
func InTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Migrate applies the migrations a database hasn't seen yet, in order, and refuses
// to run against a database written by a newer version.
func Migrate(ctx context.Context, db *sql.DB, migrations []string) error {
	return InTx(ctx, db, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRowContext(ctx, versionQuery).Scan(&version); err != nil {
			return fmt.Errorf("read schema version: %w", err)
		}
		if version > len(migrations) {
			return fmt.Errorf("data has schema version %d, but this build supports up to %d: upgrade NexusStack", version, len(migrations))
		}
		for i := version; i < len(migrations); i++ {
			if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
				return fmt.Errorf("apply migration %d: %w", i+1, err)
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", len(migrations)))
		return err
	})
}

// MigrationSums returns one hash per migration, the contents of a migration lock file.
func MigrationSums(migrations []string) string {
	var b strings.Builder
	for _, m := range migrations {
		sum := sha256.Sum256([]byte(m))
		b.WriteString(hex.EncodeToString(sum[:]) + "\n")
	}
	return b.String()
}

// CheckMigrationLock fails if a migration that was already released has changed. Existing users'
// data has been through the old version, so a change must be a new migration instead.
func CheckMigrationLock(lock string, migrations []string) error {
	want := strings.Fields(lock)
	got := strings.Fields(MigrationSums(migrations))
	for i, sum := range want {
		if i >= len(got) {
			return fmt.Errorf("migration %d was removed: released migrations must stay", i+1)
		}
		if got[i] != sum {
			return fmt.Errorf("migration %d has changed: add a new migration instead of editing one that's been released", i+1)
		}
	}
	if len(got) > len(want) {
		return fmt.Errorf("the lock file is missing migration %d: add this line to it: %s", len(want)+1, got[len(want)])
	}
	return nil
}
