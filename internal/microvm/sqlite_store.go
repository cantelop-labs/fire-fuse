package microvm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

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

var _ Store = (*SQLiteStore)(nil)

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

// Create inserts one validated microVM record.
func (s *SQLiteStore) Create(machine Machine) error {
	record, err := encodeMachineRecord(machine)
	if err != nil {
		return err
	}
	result, err := s.db.Exec(
		"INSERT INTO machines (id, state, record) VALUES (?, ?, ?) ON CONFLICT(id) DO NOTHING",
		machine.ID,
		machine.State,
		record,
	)
	if err != nil {
		return fmt.Errorf("insert persisted microVM record: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect persisted microVM insert: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", ErrAlreadyExists, machine.ID)
	}
	return nil
}

// Get returns one validated persisted microVM record.
func (s *SQLiteStore) Get(id string) (Machine, error) {
	var storedID string
	var storedState State
	var record []byte
	err := s.db.QueryRow(
		"SELECT id, state, record FROM machines WHERE id = ?",
		id,
	).Scan(&storedID, &storedState, &record)
	if errors.Is(err, sql.ErrNoRows) {
		return Machine{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return Machine{}, fmt.Errorf("read persisted microVM record: %w", err)
	}
	return decodeSQLiteMachine(storedID, storedState, record)
}

// List returns all validated persisted records in stable ID order.
func (s *SQLiteStore) List() ([]Machine, error) {
	rows, err := s.db.Query("SELECT id, state, record FROM machines ORDER BY id")
	if err != nil {
		return nil, fmt.Errorf("list persisted microVM records: %w", err)
	}
	defer rows.Close()

	machines := make([]Machine, 0)
	for rows.Next() {
		var storedID string
		var storedState State
		var record []byte
		if err := rows.Scan(&storedID, &storedState, &record); err != nil {
			return nil, fmt.Errorf("scan persisted microVM record: %w", err)
		}
		machine, err := decodeSQLiteMachine(storedID, storedState, record)
		if err != nil {
			return nil, err
		}
		machines = append(machines, machine)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate persisted microVM records: %w", err)
	}
	return machines, nil
}

// CheckpointRuntime transactionally records partial host resource ownership
// without changing lifecycle state or guest-visible networking.
func (s *SQLiteStore) CheckpointRuntime(
	id string,
	ownership RuntimeOwnership,
	at time.Time,
) (Machine, error) {
	if err := ownership.Validate(); err != nil {
		return Machine{}, err
	}
	return s.mutate(id, func(machine Machine) (Machine, error) {
		if machine.State == StateRunning || machine.State == StateTerminated {
			return Machine{}, fmt.Errorf(
				"%w: cannot checkpoint runtime ownership from %s",
				ErrInvalidTransition,
				machine.State,
			)
		}
		if machine.Runtime == ownership {
			return machine, nil
		}
		machine.Runtime = ownership
		machine.UpdatedAt = at
		return machine, nil
	})
}

// Activate atomically records runtime ownership and enters the running state.
func (s *SQLiteStore) Activate(id string, runtime RuntimeInfo, at time.Time) (Machine, error) {
	if err := runtime.Ownership.Validate(); err != nil {
		return Machine{}, err
	}
	return s.mutate(id, func(machine Machine) (Machine, error) {
		if machine.State == StateRunning &&
			machine.Network == runtime.Network &&
			machine.Runtime == runtime.Ownership {
			return machine, nil
		}
		if !CanTransition(machine.State, StateRunning) {
			return Machine{}, fmt.Errorf(
				"%w: %s -> %s",
				ErrInvalidTransition,
				machine.State,
				StateRunning,
			)
		}
		machine.State = StateRunning
		machine.Network = runtime.Network
		machine.Runtime = runtime.Ownership
		machine.UpdatedAt = at
		return machine, nil
	})
}

// Transition atomically advances one microVM lifecycle state.
func (s *SQLiteStore) Transition(id string, next State, at time.Time) (Machine, error) {
	return s.mutate(id, func(machine Machine) (Machine, error) {
		if machine.State == next {
			return machine, nil
		}
		if next == StateRunning {
			return Machine{}, fmt.Errorf("%w: use Activate to enter %s", ErrInvalidTransition, StateRunning)
		}
		if !CanTransition(machine.State, next) {
			return Machine{}, fmt.Errorf(
				"%w: %s -> %s",
				ErrInvalidTransition,
				machine.State,
				next,
			)
		}
		machine.State = next
		if next == StateTerminated {
			machine.Runtime = RuntimeOwnership{}
		}
		machine.UpdatedAt = at
		return machine, nil
	})
}

// Fail atomically records a safe failure and enters the failed state.
func (s *SQLiteStore) Fail(id string, failure Failure, at time.Time) (Machine, error) {
	return s.mutate(id, func(machine Machine) (Machine, error) {
		if machine.State != StateFailed && !CanTransition(machine.State, StateFailed) {
			return Machine{}, fmt.Errorf(
				"%w: %s -> %s",
				ErrInvalidTransition,
				machine.State,
				StateFailed,
			)
		}
		if machine.State == StateFailed && machine.Failure == failure {
			return machine, nil
		}
		machine.State = StateFailed
		machine.Failure = failure
		machine.UpdatedAt = at
		return machine, nil
	})
}

func (s *SQLiteStore) mutate(
	id string,
	change func(Machine) (Machine, error),
) (Machine, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Machine{}, fmt.Errorf("begin persisted microVM mutation: %w", err)
	}
	defer tx.Rollback()

	var storedID string
	var storedState State
	var record []byte
	err = tx.QueryRow(
		"SELECT id, state, record FROM machines WHERE id = ?",
		id,
	).Scan(&storedID, &storedState, &record)
	if errors.Is(err, sql.ErrNoRows) {
		return Machine{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return Machine{}, fmt.Errorf("read persisted microVM for mutation: %w", err)
	}
	machine, err := decodeSQLiteMachine(storedID, storedState, record)
	if err != nil {
		return Machine{}, err
	}
	next, err := change(machine)
	if err != nil {
		return Machine{}, err
	}
	if next == machine {
		return machine, nil
	}
	nextRecord, err := encodeMachineRecord(next)
	if err != nil {
		return Machine{}, err
	}
	result, err := tx.Exec(
		"UPDATE machines SET state = ?, record = ? WHERE id = ?",
		next.State,
		nextRecord,
		id,
	)
	if err != nil {
		return Machine{}, fmt.Errorf("write persisted microVM mutation: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return Machine{}, fmt.Errorf("inspect persisted microVM mutation: %w", err)
	}
	if rows != 1 {
		return Machine{}, fmt.Errorf("persisted microVM disappeared during mutation: %s", id)
	}
	if err := tx.Commit(); err != nil {
		return Machine{}, fmt.Errorf("commit persisted microVM mutation: %w", err)
	}
	return next, nil
}

func decodeSQLiteMachine(storedID string, storedState State, record []byte) (Machine, error) {
	machine, err := decodeMachineRecord(record)
	if err != nil {
		return Machine{}, err
	}
	if machine.ID != storedID || machine.State != storedState {
		return Machine{}, fmt.Errorf(
			"%w: indexed identity does not match record",
			ErrInvalidMachineRecord,
		)
	}
	return machine, nil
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
