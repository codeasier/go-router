package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func newPath(t testing.TB) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "go-router.db")
}

func open(t testing.TB, opts Options) *Store {
	t.Helper()
	s, err := Open(context.Background(), opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s
}

func openMigrated(t testing.TB, opts Options) *Store {
	t.Helper()
	s := open(t, opts)
	if err := s.Migrate(context.Background()); err != nil {
		s.Close()
		t.Fatalf("migrate: %v", err)
	}
	return s
}

func withMigrations(t *testing.T, list []Migration) {
	t.Helper()
	original := migrations
	migrations = list
	t.Cleanup(func() { migrations = original })
}

func TestMigrateEmptyDatabase(t *testing.T) {
	ctx := context.Background()
	s := open(t, Options{Path: newPath(t)})
	defer s.Close()

	if v, err := s.Version(ctx); err != nil || v != 0 {
		t.Fatalf("empty version = %d, %v; want 0", v, err)
	}
	if applied, err := s.AppliedMigrations(ctx); err != nil || len(applied) != 0 {
		t.Fatalf("empty history = %v, %v; want none", applied, err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if v, _ := s.Version(ctx); v != HeadVersion() {
		t.Fatalf("version = %d, want %d", v, HeadVersion())
	}
	for _, table := range []string{
		"schema_migrations", "provider_nodes", "connections", "connection_models",
		"aliases", "combos", "combo_targets", "settings", "usage_events", "dispatch_records",
	} {
		exists, err := tableExists(ctx, s.reader, table)
		if err != nil || !exists {
			t.Fatalf("table %s exists = %v, %v", table, exists, err)
		}
	}
	applied, err := s.AppliedMigrations(ctx)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(applied) != HeadVersion() {
		t.Fatalf("history length = %d, want %d", len(applied), HeadVersion())
	}
	for _, a := range applied {
		m, ok := migrationByVersion(a.Version)
		if !ok {
			t.Fatalf("recorded version %d is unknown", a.Version)
		}
		if a.Checksum != m.Checksum() || a.Name != m.Name {
			t.Fatalf("version %d recorded as %s/%s, want %s/%s", a.Version, a.Name, a.Checksum, m.Name, m.Checksum())
		}
		if a.AppliedAt == "" {
			t.Fatalf("version %d has no applied_at", a.Version)
		}
	}

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	again, err := s.AppliedMigrations(ctx)
	if err != nil {
		t.Fatalf("history after rerun: %v", err)
	}
	if len(again) != len(applied) {
		t.Fatalf("rerun changed history: %d rows, want %d", len(again), len(applied))
	}
	for i := range again {
		if again[i] != applied[i] {
			t.Fatalf("rerun rewrote version %d: %+v vs %+v", again[i].Version, again[i], applied[i])
		}
	}
}

func TestMigrateUpgradeFromVersionOne(t *testing.T) {
	ctx := context.Background()
	s := open(t, Options{Path: newPath(t)})
	defer s.Close()

	if err := s.migrate(ctx, 1); err != nil {
		t.Fatalf("migrate to 1: %v", err)
	}
	if v, _ := s.Version(ctx); v != 1 {
		t.Fatalf("version = %d, want 1", v)
	}
	for _, table := range []string{"usage_events", "dispatch_records"} {
		if exists, _ := tableExists(ctx, s.reader, table); exists {
			t.Fatalf("table %s exists at version 1", table)
		}
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)`,
			"chat.max_in_flight", `{"limit":16}`, now())
		return err
	}); err != nil {
		t.Fatalf("seed settings: %v", err)
	}

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if v, _ := s.Version(ctx); v != HeadVersion() {
		t.Fatalf("version = %d, want %d", v, HeadVersion())
	}
	for _, table := range []string{"usage_events", "dispatch_records"} {
		if exists, _ := tableExists(ctx, s.reader, table); !exists {
			t.Fatalf("table %s missing after upgrade", table)
		}
	}
	var value string
	if err := s.reader.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, "chat.max_in_flight").Scan(&value); err != nil {
		t.Fatalf("settings row lost by upgrade: %v", err)
	}
	if value != `{"limit":16}` {
		t.Fatalf("settings value = %q", value)
	}
}

func TestMigrateRejectsInvalidTarget(t *testing.T) {
	ctx := context.Background()
	s := open(t, Options{Path: newPath(t)})
	defer s.Close()
	for _, target := range []int{-1, HeadVersion() + 1} {
		if err := s.migrate(ctx, target); err == nil {
			t.Fatalf("target %d accepted", target)
		}
	}
}

func TestOpenRejectsNewerDatabase(t *testing.T) {
	ctx := context.Background()
	path := newPath(t)
	s := openMigrated(t, Options{Path: path})
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "PRAGMA user_version = 99")
		return err
	}); err != nil {
		t.Fatalf("bump user_version: %v", err)
	}
	s.Close()

	if _, err := Open(ctx, Options{Path: path}); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("open error = %v, want ErrSchemaTooNew", err)
	}
}

func TestOpenRejectsChecksumMismatch(t *testing.T) {
	ctx := context.Background()
	path := newPath(t)
	s := openMigrated(t, Options{Path: path})
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE schema_migrations SET checksum = ? WHERE version = 1`, "deadbeef")
		return err
	}); err != nil {
		t.Fatalf("tamper checksum: %v", err)
	}
	s.Close()

	if _, err := Open(ctx, Options{Path: path}); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("open error = %v, want ErrChecksumMismatch", err)
	}
}

func TestOpenRejectsMigrationGap(t *testing.T) {
	ctx := context.Background()
	path := newPath(t)
	s := openMigrated(t, Options{Path: path})
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 1`)
		return err
	}); err != nil {
		t.Fatalf("delete history row: %v", err)
	}
	s.Close()

	if _, err := Open(ctx, Options{Path: path}); !errors.Is(err, ErrMigrationGap) {
		t.Fatalf("open error = %v, want ErrMigrationGap", err)
	}
}

func TestOpenRejectsUnknownMigration(t *testing.T) {
	ctx := context.Background()
	path := newPath(t)
	original := append([]Migration(nil), migrations...)
	withMigrations(t, []Migration{original[0]})
	s := openMigrated(t, Options{Path: path})
	s.Close()

	withMigrations(t, []Migration{original[1]})
	if _, err := Open(ctx, Options{Path: path}); !errors.Is(err, ErrUnknownMigration) {
		t.Fatalf("open error = %v, want ErrUnknownMigration", err)
	}
}

func TestFailedMigrationRollsBack(t *testing.T) {
	ctx := context.Background()
	path := newPath(t)
	previousHead := HeadVersion()
	original := append([]Migration(nil), migrations...)
	broken := Migration{
		Version: previousHead + 1,
		Name:    "broken",
		Statements: []string{
			`CREATE TABLE rollback_probe (x INTEGER)`,
			`CREATE TABLE broken (`,
		},
	}
	withMigrations(t, append(append([]Migration{}, migrations...), broken))

	s := open(t, Options{Path: path})
	if err := s.migrate(ctx, previousHead); err != nil {
		t.Fatalf("migrate to %d: %v", previousHead, err)
	}
	if err := s.Migrate(ctx); err == nil {
		t.Fatal("broken migration applied")
	}
	if v, _ := s.Version(ctx); v != previousHead {
		t.Fatalf("version = %d after failure, want %d", v, previousHead)
	}
	if exists, _ := tableExists(ctx, s.reader, "rollback_probe"); exists {
		t.Fatal("partial migration left rollback_probe behind")
	}
	s.Close()

	// The database is still usable by the real history.
	migrations = original
	restored := open(t, Options{Path: path})
	defer restored.Close()
	if err := restored.Migrate(ctx); err != nil {
		t.Fatalf("migrate after rollback: %v", err)
	}
	if v, _ := restored.Version(ctx); v != previousHead {
		t.Fatalf("version = %d, want %d", v, previousHead)
	}
}
