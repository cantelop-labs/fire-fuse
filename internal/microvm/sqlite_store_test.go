package microvm

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenSQLiteStoreInitializesSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := OpenSQLiteStore(path)
	if err != nil {
		t.Fatalf("OpenSQLiteStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var version int
	if err := store.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	if version != sqliteSchemaVersion {
		t.Errorf("schema version = %d, want %d", version, sqliteSchemaVersion)
	}

	var tableSQL string
	if err := store.db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'machines'",
	).Scan(&tableSQL); err != nil {
		t.Fatalf("read machines schema: %v", err)
	}
	if tableSQL == "" {
		t.Error("machines schema is empty")
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat state database: %v", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Errorf("state database permissions = %o, want no group or other access", info.Mode().Perm())
	}
}

func TestOpenSQLiteStoreReopensCurrentSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	first, err := OpenSQLiteStore(path)
	if err != nil {
		t.Fatalf("first OpenSQLiteStore() error = %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}

	second, err := OpenSQLiteStore(path)
	if err != nil {
		t.Fatalf("second OpenSQLiteStore() error = %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

func TestOpenSQLiteStoreHoldsLifetimeProcessLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	first, err := OpenSQLiteStore(path)
	if err != nil {
		t.Fatalf("first OpenSQLiteStore() error = %v", err)
	}

	second, err := OpenSQLiteStore(path)
	if second != nil {
		_ = second.Close()
		t.Fatal("second OpenSQLiteStore() returned a store while first owns the lock")
	}
	if !errors.Is(err, ErrSQLiteStoreLocked) {
		t.Fatalf("second OpenSQLiteStore() error = %v, want ErrSQLiteStoreLocked", err)
	}

	lockInfo, err := os.Stat(path + ".lock")
	if err != nil {
		t.Fatalf("stat state lock: %v", err)
	}
	if lockInfo.Mode().Perm()&0o077 != 0 {
		t.Errorf("state lock permissions = %o, want no group or other access", lockInfo.Mode().Perm())
	}

	if err := first.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	third, err := OpenSQLiteStore(path)
	if err != nil {
		t.Fatalf("OpenSQLiteStore() after release error = %v", err)
	}
	if err := third.Close(); err != nil {
		t.Fatalf("third Close() error = %v", err)
	}
}

func TestOpenSQLiteStoreRejectsInvalidPath(t *testing.T) {
	for _, path := range []string{"state.db", "/", t.TempDir() + "/../state.db"} {
		if _, err := OpenSQLiteStore(path); !errors.Is(err, ErrInvalidSQLitePath) {
			t.Errorf("OpenSQLiteStore(%q) error = %v, want ErrInvalidSQLitePath", path, err)
		}
	}
}

func TestOpenSQLiteStoreRejectsFutureSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	if _, err := db.Exec("PRAGMA user_version = 2"); err != nil {
		t.Fatalf("set future schema version: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	store, err := OpenSQLiteStore(path)
	if store != nil {
		_ = store.Close()
		t.Fatal("OpenSQLiteStore() returned a store for a future schema")
	}
	if !errors.Is(err, ErrUnsupportedSQLiteSchema) {
		t.Fatalf("OpenSQLiteStore() error = %v, want ErrUnsupportedSQLiteSchema", err)
	}
}
