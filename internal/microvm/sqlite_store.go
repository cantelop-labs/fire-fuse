package microvm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

const sqliteSchemaVersion = 1

var (
	ErrInvalidSQLitePath       = errors.New("invalid SQLite state path")
	ErrUnsupportedSQLiteSchema = errors.New("unsupported SQLite state schema")
)

const sqliteSchemaV1 = `
CREATE TABLE machines (
    id TEXT PRIMARY KEY,
    state TEXT NOT NULL,
    record BLOB NOT NULL
) STRICT;
PRAGMA user_version = 1;
`

// SQLiteStore owns a single SQLite connection pool. Limiting it to one open
// connection makes connection-scoped PRAGMAs deterministic and is sufficient
// for fire-fuse's single-host lifecycle workload.
type SQLiteStore struct {
	db *sql.DB
}

// OpenSQLiteStore opens or initializes a versioned state database.
func OpenSQLiteStore(path string) (*SQLiteStore, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == string(filepath.Separator) {
		return nil, fmt.Errorf("%w: must be a clean absolute file path", ErrInvalidSQLitePath)
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create SQLite state file: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("secure SQLite state file: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close SQLite state file: %w", err)
	}

	dsn := (&url.URL{Scheme: "file", Path: path}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open SQLite state database: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := initializeSQLite(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &SQLiteStore{db: db}, nil
}

// Close releases the database connection.
func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func initializeSQLite(ctx context.Context, db *sql.DB) error {
	for _, pragma := range []string{
		"PRAGMA journal_mode = DELETE",
		"PRAGMA synchronous = FULL",
		"PRAGMA busy_timeout = 5000",
	} {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			return fmt.Errorf("configure SQLite state database: %w", err)
		}
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin SQLite schema transaction: %w", err)
	}
	defer tx.Rollback()

	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read SQLite schema version: %w", err)
	}
	switch version {
	case 0:
		if _, err := tx.ExecContext(ctx, sqliteSchemaV1); err != nil {
			return fmt.Errorf("initialize SQLite schema: %w", err)
		}
	case sqliteSchemaVersion:
		// The current schema requires no migration.
	default:
		return fmt.Errorf("%w: found version %d, support version %d",
			ErrUnsupportedSQLiteSchema, version, sqliteSchemaVersion)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit SQLite schema transaction: %w", err)
	}
	return nil
}
