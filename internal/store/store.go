// Package store owns go-router's SQLite persistence: driver selection,
// connection discipline and versioned migrations.
//
// Scope is M3.1. Typed repositories, the read-only 9router import (M3.2) and
// the admin API (M3.3) are separate work and must build on the guarantees
// recorded here: one writer, WAL readers, fail-closed schema verification,
// append-only dispatch records and no plaintext secrets.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	// Pure-Go SQLite (no CGO) so every supported platform keeps a single
	// static binary. See docs/adr/0004-sqlite-driver.md.
	_ "modernc.org/sqlite"
)

const (
	driverName          = "sqlite"
	defaultBusyTimeout  = 5 * time.Second
	defaultMaxReaders   = 4
	maxReadersLimit     = 64
	minimumBusyTimeout  = time.Millisecond
	sqliteFileMode      = 0o600
	schemaMigrationsTbl = "schema_migrations"
)

var (
	// ErrReadOnly is returned by every mutating operation on a read-only store.
	ErrReadOnly = errors.New("store: read-only database")
	// ErrClosed is returned after Close.
	ErrClosed = errors.New("store: closed")
	// ErrSchemaTooNew means the database was created by a newer binary.
	ErrSchemaTooNew = errors.New("store: database schema is newer than this binary")
	// ErrChecksumMismatch means an applied migration differs from this binary.
	ErrChecksumMismatch = errors.New("store: applied migration checksum mismatch")
	// ErrUnknownMigration means the database records a step this binary lacks.
	ErrUnknownMigration = errors.New("store: applied migration is unknown to this binary")
	// ErrMigrationGap means the recorded history is not contiguous.
	ErrMigrationGap = errors.New("store: applied migrations are not contiguous")
	// ErrVersionMismatch means user_version disagrees with schema_migrations.
	ErrVersionMismatch = errors.New("store: user_version disagrees with schema_migrations")
)

// Options configures Open. The zero value is invalid: Path is required.
type Options struct {
	// Path is the SQLite database file. Its directory must already exist.
	Path string
	// ReadOnly opens the file with mode=ro and refuses every write.
	ReadOnly bool
	// Immutable additionally sets immutable=1. It requires ReadOnly and is
	// only safe for a frozen snapshot that no other process may write.
	Immutable bool
	// BusyTimeout bounds how long a connection waits for a lock. Zero selects
	// the 5s default.
	BusyTimeout time.Duration
	// MaxReaders bounds the read pool. Zero selects 4.
	MaxReaders int
	// Keyring maps key IDs to 32-byte AES-256-GCM keys used by SealSecret and
	// OpenSecret. Keys are copied; the store never persists them.
	Keyring map[string][]byte
}

type rowQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Store is a verified handle on one SQLite database. Writes are serialized
// through a single connection; reads use a separate pool that cannot write.
type Store struct {
	path     string
	readOnly bool
	writer   *sql.DB
	reader   *sql.DB
	keyring  map[string][]byte

	writeMu sync.Mutex
	mu      sync.Mutex
	closed  bool
}

// Open verifies the database against this binary's schema history and returns
// a usable handle. It never migrates implicitly; call Migrate explicitly.
func Open(ctx context.Context, opts Options) (*Store, error) {
	if opts.Path == "" {
		return nil, errors.New("store: path is required")
	}
	if opts.Immutable && !opts.ReadOnly {
		return nil, errors.New("store: immutable requires read-only")
	}
	if opts.BusyTimeout < 0 {
		return nil, fmt.Errorf("store: negative busy timeout %s", opts.BusyTimeout)
	}
	if opts.MaxReaders < 0 || opts.MaxReaders > maxReadersLimit {
		return nil, fmt.Errorf("store: max readers %d outside 0..%d", opts.MaxReaders, maxReadersLimit)
	}
	busy := opts.BusyTimeout
	if busy == 0 {
		busy = defaultBusyTimeout
	}
	if busy < minimumBusyTimeout {
		busy = minimumBusyTimeout
	}
	readers := opts.MaxReaders
	if readers == 0 {
		readers = defaultMaxReaders
	}
	abs, err := filepath.Abs(opts.Path)
	if err != nil {
		return nil, fmt.Errorf("store: resolve %s: %w", opts.Path, err)
	}

	s := &Store{path: abs, readOnly: opts.ReadOnly, keyring: copyKeyring(opts.Keyring)}
	if opts.ReadOnly {
		if _, err := os.Stat(abs); err != nil {
			return nil, fmt.Errorf("store: open %s: %w", abs, err)
		}
		db, err := sql.Open(driverName, readOnlyDSN(abs, busy, opts.Immutable))
		if err != nil {
			return nil, fmt.Errorf("store: open reader: %w", err)
		}
		db.SetMaxOpenConns(readers)
		db.SetMaxIdleConns(readers)
		s.reader = db
	} else {
		if err := ensurePrivateFile(abs); err != nil {
			return nil, err
		}
		w, err := sql.Open(driverName, writerDSN(abs, busy))
		if err != nil {
			return nil, fmt.Errorf("store: open writer: %w", err)
		}
		w.SetMaxOpenConns(1)
		w.SetMaxIdleConns(1)
		w.SetConnMaxLifetime(0)
		r, err := sql.Open(driverName, readerDSN(abs, busy))
		if err != nil {
			w.Close()
			return nil, fmt.Errorf("store: open reader: %w", err)
		}
		r.SetMaxOpenConns(readers)
		r.SetMaxIdleConns(readers)
		s.writer, s.reader = w, r
	}
	if err := s.Ping(ctx); err != nil {
		s.Close()
		return nil, err
	}
	if err := s.verify(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Path is the absolute database path.
func (s *Store) Path() string { return s.path }

// ReadOnly reports whether writes are refused.
func (s *Store) ReadOnly() bool { return s.readOnly }

// Reader exposes the read-only pool. Callers must not write through it; the
// pool sets query_only so a mistake fails instead of mutating the database.
func (s *Store) Reader() *sql.DB { return s.reader }

// Ping checks both pools.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.reader.PingContext(ctx); err != nil {
		return fmt.Errorf("store: ping reader: %w", err)
	}
	if s.writer != nil {
		if err := s.writer.PingContext(ctx); err != nil {
			return fmt.Errorf("store: ping writer: %w", err)
		}
	}
	return nil
}

func (s *Store) verify(ctx context.Context) error {
	if _, err := checkSchema(ctx, s.reader); err != nil {
		return err
	}
	return nil
}

// Write runs fn inside one IMMEDIATE transaction on the single writer
// connection. A returned error or a failed commit rolls the transaction back.
func (s *Store) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	if s.readOnly {
		return ErrReadOnly
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return ErrClosed
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin: %w", err)
	}
	if err := fn(tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return fmt.Errorf("%w (rollback: %v)", err, rbErr)
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit: %w", err)
	}
	return nil
}

// Migrate applies every pending migration up to this binary's head version.
// The whole upgrade is one transaction: a failure leaves the previous version
// intact.
func (s *Store) Migrate(ctx context.Context) error { return s.migrate(ctx, headVersion()) }

// Version returns the applied schema version (0 for an empty database).
func (s *Store) Version(ctx context.Context) (int, error) {
	return userVersion(ctx, s.reader)
}

// AppliedMigrations returns the recorded history in version order.
func (s *Store) AppliedMigrations(ctx context.Context) ([]AppliedMigration, error) {
	exists, err := tableExists(ctx, s.reader, schemaMigrationsTbl)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	applied, err := loadApplied(ctx, s.reader)
	if err != nil {
		return nil, err
	}
	out := make([]AppliedMigration, 0, len(applied))
	for version := 1; version <= headVersion(); version++ {
		if a, ok := applied[version]; ok {
			out = append(out, a)
		}
	}
	return out, nil
}

// Close releases both pools. It is safe to call more than once.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	var first error
	if s.reader != nil {
		if err := s.reader.Close(); err != nil {
			first = fmt.Errorf("store: close reader: %w", err)
		}
	}
	if s.writer != nil {
		if err := s.writer.Close(); err != nil && first == nil {
			first = fmt.Errorf("store: close writer: %w", err)
		}
	}
	return first
}

func copyKeyring(in map[string][]byte) map[string][]byte {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]byte, len(in))
	for id, key := range in {
		out[id] = append([]byte(nil), key...)
	}
	return out
}

func ensurePrivateFile(path string) error {
	dir := filepath.Dir(path)
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("store: data directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("store: data directory %s is not a directory", dir)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, sqliteFileMode)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: create %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("store: create %s: %w", path, err)
	}
	return nil
}

func fileDSN(path string, params url.Values) string {
	u := url.URL{Scheme: "file", Path: path, RawQuery: params.Encode()}
	return u.String()
}

func busyMillis(busy time.Duration) string {
	return strconv.Itoa(int(busy / time.Millisecond))
}

func writerDSN(path string, busy time.Duration) string {
	params := url.Values{}
	params.Set("_txlock", "immediate")
	params.Set("_busy_timeout", busyMillis(busy))
	params.Add("_pragma", "journal_mode(WAL)")
	params.Add("_pragma", "synchronous(FULL)")
	params.Add("_pragma", "foreign_keys(1)")
	return fileDSN(path, params)
}

func readerDSN(path string, busy time.Duration) string {
	params := url.Values{}
	params.Set("_busy_timeout", busyMillis(busy))
	params.Add("_pragma", "foreign_keys(1)")
	params.Add("_pragma", "query_only(1)")
	return fileDSN(path, params)
}

func readOnlyDSN(path string, busy time.Duration, immutable bool) string {
	params := url.Values{}
	params.Set("mode", "ro")
	if immutable {
		params.Set("immutable", "1")
	}
	params.Set("_busy_timeout", busyMillis(busy))
	params.Add("_pragma", "foreign_keys(1)")
	params.Add("_pragma", "query_only(1)")
	return fileDSN(path, params)
}
