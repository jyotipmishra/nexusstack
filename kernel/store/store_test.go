package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var ctx = context.Background()

func open(t *testing.T, d Durability) (*Manager, *sql.DB) {
	t.Helper()
	m := New(t.TempDir(), d)
	t.Cleanup(func() { _ = m.Close() })
	db, err := m.Open("svc")
	if err != nil {
		t.Fatal(err)
	}
	return m, db
}

func TestOpenAppliesSettings(t *testing.T) {
	for _, tc := range []struct {
		d    Durability
		want int
	}{{Normal, 1}, {Full, 2}} {
		_, db := open(t, tc.d)
		var mode string
		if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
			t.Fatalf("journal_mode = %q, %v", mode, err)
		}
		var sync int
		if err := db.QueryRow("PRAGMA synchronous").Scan(&sync); err != nil || sync != tc.want {
			t.Fatalf("%s: synchronous = %d, %v", tc.d, sync, err)
		}
	}
}

func TestOpenReturnsSameDatabase(t *testing.T) {
	m, db := open(t, Normal)
	again, err := m.Open("svc")
	if err != nil || again != db {
		t.Fatalf("second Open = %v, %v", again, err)
	}
}

func TestOpenRejectsUnsafeNames(t *testing.T) {
	m := New(t.TempDir(), Normal)
	for _, name := range []string{"", "../evil", "a/b", "UPPER", "-x"} {
		if _, err := m.Open(name); err == nil {
			t.Errorf("Open(%q) succeeded", name)
		}
	}
}

func TestOpenFailsWhenDirectoryCannotBeCreated(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(filepath.Join(file, "sub"), Normal).Open("svc"); err == nil || !strings.Contains(err.Error(), "create data directory") {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenFailsWhenDatabaseCannotBeOpened(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "svc.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := New(dir, Normal).Open("svc"); err == nil || !strings.Contains(err.Error(), "open svc database") {
		t.Fatalf("err = %v", err)
	}
}

func TestDataSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	m := New(dir, Normal)
	db, err := m.Open("svc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t (v INT); INSERT INTO t VALUES (7)"); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m2 := New(dir, Normal)
	defer m2.Close()
	db2, err := m2.Open("svc")
	if err != nil {
		t.Fatal(err)
	}
	var v int
	if err := db2.QueryRow("SELECT v FROM t").Scan(&v); err != nil || v != 7 {
		t.Fatalf("v = %d, %v", v, err)
	}
}

func TestInTxCommitsAndRollsBack(t *testing.T) {
	_, db := open(t, Normal)
	if _, err := db.Exec("CREATE TABLE t (v INT)"); err != nil {
		t.Fatal(err)
	}
	insert := func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO t VALUES (1)")
		return err
	}
	if err := InTx(ctx, db, insert); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err := InTx(ctx, db, func(tx *sql.Tx) error {
		if err := insert(tx); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM t").Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows = %d, %v; the failed transaction should have rolled back", n, err)
	}
}

func TestInTxFailsOnClosedDatabase(t *testing.T) {
	m, db := open(t, Normal)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := InTx(ctx, db, func(*sql.Tx) error { return nil }); err == nil {
		t.Fatal("expected an error")
	}
}

func TestMigrateAppliesOnlyNewVersions(t *testing.T) {
	_, db := open(t, Normal)
	one := []string{"CREATE TABLE a (v INT)"}
	if err := Migrate(ctx, db, one); err != nil {
		t.Fatal(err)
	}
	// A second run must skip the first migration, or CREATE TABLE would fail.
	if err := Migrate(ctx, db, append(one, "CREATE TABLE b (v INT)")); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatalf("version = %d, %v", version, err)
	}
}

func TestMigrateRefusesNewerData(t *testing.T) {
	_, db := open(t, Normal)
	if err := Migrate(ctx, db, []string{"CREATE TABLE a (v INT)", "CREATE TABLE b (v INT)"}); err != nil {
		t.Fatal(err)
	}
	err := Migrate(ctx, db, []string{"CREATE TABLE a (v INT)"})
	if err == nil || !strings.Contains(err.Error(), "upgrade NexusStack") {
		t.Fatalf("err = %v", err)
	}
}

func TestMigrateRollsBackFailedMigration(t *testing.T) {
	_, db := open(t, Normal)
	err := Migrate(ctx, db, []string{"CREATE TABLE a (v INT)", "NOT SQL"})
	if err == nil || !strings.Contains(err.Error(), "apply migration 2") {
		t.Fatalf("err = %v", err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name = 'a'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("table count = %d, %v; the first migration should have rolled back", n, err)
	}
}

func TestMigrateReportsUnreadableVersion(t *testing.T) {
	_, db := open(t, Normal)
	versionQuery = "NOT SQL"
	defer func() { versionQuery = "PRAGMA user_version" }()
	if err := Migrate(ctx, db, nil); err == nil || !strings.Contains(err.Error(), "read schema version") {
		t.Fatalf("err = %v", err)
	}
}

// TestMigrateAcceptsCurrentVersion runs at the exact boundary: a database already at the
// latest version must open normally, not be mistaken for newer data.
func TestMigrateAcceptsCurrentVersion(t *testing.T) {
	_, db := open(t, Normal)
	one := []string{"CREATE TABLE a (v INT)"}
	for range 2 {
		if err := Migrate(ctx, db, one); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrationLock(t *testing.T) {
	one, two := []string{"A"}, []string{"A", "B"}
	lock := MigrationSums(two)
	if err := CheckMigrationLock(lock, two); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		lock       string
		migrations []string
		want       string
	}{
		"edited":  {lock, []string{"A", "changed"}, "migration 2 has changed"},
		"removed": {lock, one, "migration 2 was removed"},
		"added":   {MigrationSums(one), two, "missing migration 2"},
	} {
		if err := CheckMigrationLock(tc.lock, tc.migrations); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
