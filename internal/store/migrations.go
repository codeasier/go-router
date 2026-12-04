package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Migration is one ordered, immutable schema step. Statements run in order
// inside a single transaction; a failure rolls the whole upgrade back.
type Migration struct {
	Version    int
	Name       string
	Statements []string
}

// Checksum binds an applied migration to the exact statements this binary
// ships. A database whose recorded checksum differs is refused instead of
// being migrated on top of a divergent schema.
func (m Migration) Checksum() string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\n%s\n", m.Version, m.Name)
	for _, stmt := range m.Statements {
		fmt.Fprintf(h, "%s\n", strings.TrimSpace(stmt))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// AppliedMigration is one row of schema_migrations.
type AppliedMigration struct {
	Version   int
	Name      string
	Checksum  string
	AppliedAt string
}

const schemaMigrationsDDL = `CREATE TABLE IF NOT EXISTS schema_migrations (
  version INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  checksum TEXT NOT NULL,
  applied_at TEXT NOT NULL
)`

// migrations is the ordered schema history. Tests may append entries and must
// restore the slice; headVersion derives from the slice, never from a constant.
var migrations = []Migration{
	{
		Version: 1,
		Name:    "configuration plane",
		Statements: []string{
			`CREATE TABLE provider_nodes (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '',
  base_url TEXT NOT NULL DEFAULT '',
  metadata TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(metadata)),
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
)`,
			`CREATE TABLE connections (
  id TEXT PRIMARY KEY,
  provider TEXT NOT NULL,
  auth_type TEXT NOT NULL CHECK (auth_type IN ('none', 'api_key', 'oauth')),
  display_name TEXT NOT NULL DEFAULT '',
  account_identity TEXT NOT NULL DEFAULT '',
  priority INTEGER NOT NULL DEFAULT 0 CHECK (priority >= 0),
  enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
  node_id TEXT REFERENCES provider_nodes(id) ON DELETE SET NULL,
  credential_ref TEXT NOT NULL DEFAULT '',
  secret_alg TEXT NOT NULL DEFAULT '',
  secret_key_id TEXT NOT NULL DEFAULT '',
  secret_ciphertext BLOB,
  metadata TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(metadata)),
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  CHECK (
    (secret_ciphertext IS NULL AND secret_alg = '' AND secret_key_id = '')
    OR (secret_ciphertext IS NOT NULL AND secret_alg <> '' AND secret_key_id <> '')
  ),
  CHECK (auth_type = 'none' OR credential_ref <> '' OR secret_ciphertext IS NOT NULL)
)`,
			`CREATE INDEX idx_connections_provider ON connections (provider, enabled, priority)`,
			`CREATE TABLE connection_models (
  connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
  model TEXT NOT NULL,
  upstream_model TEXT NOT NULL DEFAULT '',
  enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
  PRIMARY KEY (connection_id, model)
)`,
			`CREATE TABLE aliases (
  name TEXT PRIMARY KEY,
  target_model TEXT NOT NULL,
  protocol TEXT NOT NULL DEFAULT '' CHECK (protocol IN ('', 'chat')),
  enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
)`,
			`CREATE TABLE combos (
  name TEXT PRIMARY KEY,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
)`,
			`CREATE TABLE combo_targets (
  combo_name TEXT NOT NULL REFERENCES combos(name) ON DELETE CASCADE,
  position INTEGER NOT NULL CHECK (position >= 0),
  model TEXT NOT NULL,
  PRIMARY KEY (combo_name, position)
)`,
			`CREATE TABLE settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL CHECK (json_valid(value)),
  updated_at TEXT NOT NULL
)`,
		},
	},
	{
		Version: 2,
		Name:    "telemetry plane",
		Statements: []string{
			`CREATE TABLE usage_events (
  id TEXT PRIMARY KEY,
  occurred_at TEXT NOT NULL,
  request_id TEXT NOT NULL DEFAULT '',
  attempt_id TEXT NOT NULL DEFAULT '',
  connection_id TEXT NOT NULL DEFAULT '',
  provider TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  input_tokens INTEGER CHECK (input_tokens IS NULL OR input_tokens >= 0),
  output_tokens INTEGER CHECK (output_tokens IS NULL OR output_tokens >= 0),
  total_tokens INTEGER CHECK (total_tokens IS NULL OR total_tokens >= 0),
  usage_source TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
)`,
			`CREATE INDEX idx_usage_events_occurred_at ON usage_events (occurred_at)`,
			`CREATE INDEX idx_usage_events_connection ON usage_events (connection_id, occurred_at)`,
			`CREATE TABLE dispatch_records (
  attempt_id TEXT PRIMARY KEY,
  request_id TEXT NOT NULL DEFAULT '',
  occurred_at TEXT NOT NULL,
  provider TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  connection_id TEXT NOT NULL DEFAULT '',
  operation TEXT NOT NULL DEFAULT '',
  body_digest TEXT NOT NULL DEFAULT '',
  execution TEXT NOT NULL CHECK (execution IN ('NOT_SENT', 'REJECTED_WITHOUT_EXECUTION', 'EXECUTED', 'UNKNOWN')),
  complete INTEGER NOT NULL DEFAULT 0 CHECK (complete IN (0, 1)),
  http_status INTEGER,
  error_class TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
)`,
			`CREATE INDEX idx_dispatch_records_request ON dispatch_records (request_id)`,
			`CREATE INDEX idx_dispatch_records_occurred_at ON dispatch_records (occurred_at)`,
			`CREATE TRIGGER dispatch_records_no_update BEFORE UPDATE ON dispatch_records
BEGIN
  SELECT RAISE(ABORT, 'dispatch_records is append-only');
END`,
			`CREATE TRIGGER dispatch_records_no_delete BEFORE DELETE ON dispatch_records
BEGIN
  SELECT RAISE(ABORT, 'dispatch_records is append-only');
END`,
		},
	},
}

func headVersion() int {
	head := 0
	for _, m := range migrations {
		if m.Version > head {
			head = m.Version
		}
	}
	return head
}

// HeadVersion is the schema version this binary creates.
func HeadVersion() int { return headVersion() }

func migrationByVersion(version int) (Migration, bool) {
	for _, m := range migrations {
		if m.Version == version {
			return m, true
		}
	}
	return Migration{}, false
}

func loadApplied(ctx context.Context, q rowQueryer) (map[int]AppliedMigration, error) {
	applied := map[int]AppliedMigration{}
	rows, err := q.QueryContext(ctx, `SELECT version, name, checksum, applied_at FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("store: read schema_migrations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a AppliedMigration
		if err := rows.Scan(&a.Version, &a.Name, &a.Checksum, &a.AppliedAt); err != nil {
			return nil, fmt.Errorf("store: scan schema_migrations: %w", err)
		}
		applied[a.Version] = a
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read schema_migrations: %w", err)
	}
	return applied, nil
}

func tableExists(ctx context.Context, q rowQueryer, name string) (bool, error) {
	var found string
	err := q.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: inspect sqlite_master: %w", err)
	}
	return true, nil
}

func userVersion(ctx context.Context, q rowQueryer) (int, error) {
	var v int
	if err := q.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return 0, fmt.Errorf("store: read user_version: %w", err)
	}
	return v, nil
}

// checkSchema refuses a database this binary cannot reason about: a newer
// head, an unknown or missing step, a divergent checksum, or a user_version
// that disagrees with the recorded history. It never repairs or downgrades.
func checkSchema(ctx context.Context, q rowQueryer) (map[int]AppliedMigration, error) {
	uv, err := userVersion(ctx, q)
	if err != nil {
		return nil, err
	}
	head := headVersion()
	if uv > head {
		return nil, fmt.Errorf("%w: database user_version %d, binary head %d", ErrSchemaTooNew, uv, head)
	}
	exists, err := tableExists(ctx, q, "schema_migrations")
	if err != nil {
		return nil, err
	}
	if !exists {
		if uv != 0 {
			return nil, fmt.Errorf("%w: user_version %d without schema_migrations", ErrVersionMismatch, uv)
		}
		return map[int]AppliedMigration{}, nil
	}
	applied, err := loadApplied(ctx, q)
	if err != nil {
		return nil, err
	}
	for version := 1; version <= uv; version++ {
		if _, ok := applied[version]; !ok {
			return nil, fmt.Errorf("%w: version %d is not recorded", ErrMigrationGap, version)
		}
	}
	for version, a := range applied {
		if version > uv {
			return nil, fmt.Errorf("%w: version %d recorded beyond user_version %d", ErrVersionMismatch, version, uv)
		}
		m, ok := migrationByVersion(version)
		if !ok {
			return nil, fmt.Errorf("%w: version %d", ErrUnknownMigration, version)
		}
		if a.Checksum != m.Checksum() {
			return nil, fmt.Errorf("%w: version %d (%s)", ErrChecksumMismatch, version, m.Name)
		}
	}
	return applied, nil
}

func (s *Store) migrate(ctx context.Context, target int) error {
	if s.readOnly {
		return ErrReadOnly
	}
	head := headVersion()
	if target < 0 || target > head {
		return fmt.Errorf("store: invalid migration target %d (head %d)", target, head)
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, schemaMigrationsDDL); err != nil {
			return fmt.Errorf("store: create schema_migrations: %w", err)
		}
		applied, err := checkSchema(ctx, tx)
		if err != nil {
			return err
		}
		for _, m := range migrations {
			if m.Version > target {
				break
			}
			if _, ok := applied[m.Version]; ok {
				continue
			}
			for i, stmt := range m.Statements {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("store: migration %d (%s) statement %d: %w", m.Version, m.Name, i+1, err)
				}
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, name, checksum, applied_at) VALUES (?, ?, ?, ?)`,
				m.Version, m.Name, m.Checksum(), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
				return fmt.Errorf("store: record migration %d: %w", m.Version, err)
			}
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.Version)); err != nil {
				return fmt.Errorf("store: set user_version %d: %w", m.Version, err)
			}
		}
		return nil
	})
}
