package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestOpenForeignIsReadOnly(t *testing.T) {
	ctx := context.Background()
	path := newPath(t)
	s := openMigrated(t, Options{Path: path})
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES ('k', '{}', ?)`, now())
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s.Close()

	foreign, err := OpenForeign(ctx, ForeignOptions{Path: path})
	if err != nil {
		t.Fatalf("open foreign: %v", err)
	}
	defer foreign.Close()

	var count int
	if err := foreign.QueryRowContext(ctx, `SELECT count(*) FROM settings`).Scan(&count); err != nil {
		t.Fatalf("read: %v", err)
	}
	if count != 1 {
		t.Fatalf("rows = %d, want 1", count)
	}
	if _, err := foreign.ExecContext(ctx, `DELETE FROM settings`); err == nil {
		t.Fatal("foreign handle accepted a write")
	}
	if _, err := foreign.ExecContext(ctx, `CREATE TABLE probe (x INTEGER)`); err == nil {
		t.Fatal("foreign handle accepted DDL")
	}
}

func TestOpenForeignRejectsMissingFile(t *testing.T) {
	if _, err := OpenForeign(context.Background(), ForeignOptions{}); err == nil {
		t.Fatal("empty path accepted")
	}
	if _, err := OpenForeign(context.Background(), ForeignOptions{Path: newPath(t)}); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestOpenForeignDoesNotVerifySchema(t *testing.T) {
	ctx := context.Background()
	path := newPath(t)
	// A foreign database without schema_migrations must open; only our own
	// store verifies the migration history.
	s := openMigrated(t, Options{Path: path})
	s.Close()
	foreign, err := OpenForeign(ctx, ForeignOptions{Path: path, Immutable: true})
	if err != nil {
		t.Fatalf("open foreign immutable: %v", err)
	}
	defer foreign.Close()
	var version int
	if err := foreign.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("user_version: %v", err)
	}
	if version != HeadVersion() {
		t.Fatalf("user_version = %d, want %d", version, HeadVersion())
	}
	if errors.Is(err, ErrSchemaTooNew) {
		t.Fatal("foreign open performed schema verification")
	}
}
