package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestOpenRejectsInvalidOptions(t *testing.T) {
	ctx := context.Background()
	if _, err := Open(ctx, Options{}); err == nil {
		t.Fatal("empty path accepted")
	}
	if _, err := Open(ctx, Options{Path: newPath(t), Immutable: true}); err == nil {
		t.Fatal("immutable without read-only accepted")
	}
	if _, err := Open(ctx, Options{Path: newPath(t), BusyTimeout: -1}); err == nil {
		t.Fatal("negative busy timeout accepted")
	}
	if _, err := Open(ctx, Options{Path: newPath(t), MaxReaders: maxReadersLimit + 1}); err == nil {
		t.Fatal("oversized reader pool accepted")
	}
	if _, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "missing", "db.sqlite")}); err == nil {
		t.Fatal("missing data directory accepted")
	}
}

func TestOpenCreatesPrivateDatabaseFile(t *testing.T) {
	path := newPath(t)
	s := openMigrated(t, Options{Path: path})
	defer s.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("database mode = %v, want no group or other access", perm)
	}
}

func TestPragmasAndPools(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t), MaxReaders: 3})
	defer s.Close()

	var journal string
	if err := s.writer.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journal); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if journal != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journal)
	}
	var busy int
	if err := s.writer.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil {
		t.Fatalf("busy_timeout: %v", err)
	}
	if busy != int(defaultBusyTimeout/time.Millisecond) {
		t.Fatalf("busy_timeout = %d, want %d", busy, int(defaultBusyTimeout/time.Millisecond))
	}
	var foreignKeys int
	if err := s.writer.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatalf("foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}
	var synchronous int
	if err := s.writer.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&synchronous); err != nil {
		t.Fatalf("synchronous: %v", err)
	}
	if synchronous != 2 {
		t.Fatalf("synchronous = %d, want 2 (FULL)", synchronous)
	}
	if got := s.writer.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("writer pool = %d connections, want 1", got)
	}
	if got := s.reader.Stats().MaxOpenConnections; got != 3 {
		t.Fatalf("reader pool = %d connections, want 3", got)
	}
}

func TestReaderCannotWrite(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t)})
	defer s.Close()
	if _, err := s.reader.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES ('k', '{}', ?)`, now()); err == nil {
		t.Fatal("reader pool accepted a write")
	}
}

func TestWriteRollsBackOnError(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t)})
	defer s.Close()

	sentinel := errors.New("caller failed")
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ('k', '{}', ?)`, now()); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("write error = %v, want sentinel", err)
	}
	var count int
	if err := s.reader.QueryRowContext(ctx, `SELECT count(*) FROM settings`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("rolled back write left %d rows", count)
	}
}

func TestWriteAfterClose(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t)})
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if err := s.Write(ctx, func(*sql.Tx) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after close = %v, want ErrClosed", err)
	}
}

func TestReaderDoesNotSeeUncommittedWrite(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t)})
	defer s.Close()

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES ('pending', '{}', ?)`, now()); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var count int
	if err := s.reader.QueryRowContext(ctx, `SELECT count(*) FROM settings`).Scan(&count); err != nil {
		t.Fatalf("reader blocked or failed during open write: %v", err)
	}
	if count != 0 {
		t.Fatalf("reader saw %d uncommitted rows", count)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := s.reader.QueryRowContext(ctx, `SELECT count(*) FROM settings`).Scan(&count); err != nil {
		t.Fatalf("reader after commit: %v", err)
	}
	if count != 1 {
		t.Fatalf("reader saw %d committed rows, want 1", count)
	}
}

func TestConcurrentWritersAndReaders(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t), MaxReaders: 4})
	defer s.Close()

	const writers, perWriter, readers = 8, 25, 4
	var writerWG, readerWG sync.WaitGroup
	errs := make(chan error, writers*perWriter+readers)
	stop := make(chan struct{})

	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(w int) {
			defer writerWG.Done()
			for i := 0; i < perWriter; i++ {
				id := fmt.Sprintf("attempt-%d-%d", w, i)
				errs <- s.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx,
						`INSERT INTO dispatch_records (attempt_id, request_id, occurred_at, execution, created_at)
						 VALUES (?, 'req', ?, 'UNKNOWN', ?)`, id, now(), now())
					return err
				})
			}
		}(w)
	}
	for r := 0; r < readers; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				var count int
				if err := s.reader.QueryRowContext(ctx, `SELECT count(*) FROM dispatch_records`).Scan(&count); err != nil {
					errs <- fmt.Errorf("reader: %w", err)
					return
				}
			}
		}()
	}
	writerWG.Wait()
	close(stop)
	readerWG.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent access: %v", err)
		}
	}
	var count int
	if err := s.reader.QueryRowContext(ctx, `SELECT count(*) FROM dispatch_records`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != writers*perWriter {
		t.Fatalf("durable rows = %d, want %d", count, writers*perWriter)
	}
}

func TestTwoHandlesSerializeWrites(t *testing.T) {
	ctx := context.Background()
	path := newPath(t)
	first := openMigrated(t, Options{Path: path})
	defer first.Close()
	second := open(t, Options{Path: path})
	defer second.Close()
	if err := second.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	const perHandle = 40
	var wg sync.WaitGroup
	errs := make(chan error, 2*perHandle)
	for _, s := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			for i := 0; i < perHandle; i++ {
				errs <- s.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx,
						`INSERT INTO settings (key, value, updated_at) VALUES (?, '{}', ?)`,
						fmt.Sprintf("key-%p-%d", s, i), now())
					return err
				})
			}
		}(s)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("cross-handle write: %v", err)
		}
	}
	var count int
	if err := first.reader.QueryRowContext(ctx, `SELECT count(*) FROM settings`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2*perHandle {
		t.Fatalf("rows = %d, want %d", count, 2*perHandle)
	}
}

func TestForeignKeysAreEnforced(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t)})
	defer s.Close()

	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO combo_targets (combo_name, position, model) VALUES ('missing', 0, 'p/m')`)
		return err
	}); err == nil {
		t.Fatal("orphan combo target accepted")
	}

	if err := s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO combos (name, created_at, updated_at) VALUES ('c', ?, ?)`, now(), now()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO combo_targets (combo_name, position, model) VALUES ('c', 0, 'p/m')`)
		return err
	}); err != nil {
		t.Fatalf("seed combo: %v", err)
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM combos WHERE name = 'c'`)
		return err
	}); err != nil {
		t.Fatalf("delete combo: %v", err)
	}
	var count int
	if err := s.reader.QueryRowContext(ctx, `SELECT count(*) FROM combo_targets`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("combo targets survived parent delete: %d", count)
	}
}

func TestReadOnlyStore(t *testing.T) {
	ctx := context.Background()
	path := newPath(t)
	s := openMigrated(t, Options{Path: path})
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ('k', '{"a":1}', ?)`, now())
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s.Close()

	ro, err := Open(ctx, Options{Path: path, ReadOnly: true})
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	defer ro.Close()
	if !ro.ReadOnly() {
		t.Fatal("ReadOnly() = false")
	}
	var value string
	if err := ro.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'k'`).Scan(&value); err != nil {
		t.Fatalf("read: %v", err)
	}
	if value != `{"a":1}` {
		t.Fatalf("value = %q", value)
	}
	if err := ro.Migrate(ctx); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("migrate = %v, want ErrReadOnly", err)
	}
	if err := ro.Write(ctx, func(*sql.Tx) error { return nil }); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("write = %v, want ErrReadOnly", err)
	}
	if _, err := ro.Reader().ExecContext(ctx, `DELETE FROM settings`); err == nil {
		t.Fatal("read-only pool accepted a write")
	}

	if _, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "absent.db"), ReadOnly: true}); err == nil {
		t.Fatal("read-only open of a missing file succeeded")
	}
}

func TestImmutableSnapshotRead(t *testing.T) {
	ctx := context.Background()
	path := newPath(t)
	s := openMigrated(t, Options{Path: path})
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ('k', '{}', ?)`, now())
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s.Close()

	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read database: %v", err)
	}
	if err := os.WriteFile(snapshot, data, 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}

	frozen, err := Open(ctx, Options{Path: snapshot, ReadOnly: true, Immutable: true})
	if err != nil {
		t.Fatalf("open immutable snapshot: %v", err)
	}
	defer frozen.Close()
	var count int
	if err := frozen.Reader().QueryRowContext(ctx, `SELECT count(*) FROM settings`).Scan(&count); err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if count != 1 {
		t.Fatalf("snapshot rows = %d, want 1", count)
	}
}
