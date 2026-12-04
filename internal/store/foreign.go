package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ForeignOptions configures OpenForeign.
type ForeignOptions struct {
	// Path is the foreign database file, for example a 9router snapshot.
	Path string
	// Immutable adds immutable=1. Only safe for a frozen copy that no other
	// process writes.
	Immutable bool
	// BusyTimeout bounds lock waits. Zero selects the 5s default.
	BusyTimeout time.Duration
}

// OpenForeign opens a database this package does not own, strictly read-only:
// mode=ro plus query_only, with no schema verification and no migration. It
// exists so an importer cannot accidentally write to a source snapshot.
func OpenForeign(ctx context.Context, opts ForeignOptions) (*sql.DB, error) {
	if opts.Path == "" {
		return nil, fmt.Errorf("store: foreign path is required")
	}
	abs, err := filepath.Abs(opts.Path)
	if err != nil {
		return nil, fmt.Errorf("store: resolve %s: %w", opts.Path, err)
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("store: open foreign %s: %w", abs, err)
	}
	busy := opts.BusyTimeout
	if busy == 0 {
		busy = defaultBusyTimeout
	}
	if busy < minimumBusyTimeout {
		busy = minimumBusyTimeout
	}
	db, err := sql.Open(driverName, readOnlyDSN(abs, busy, opts.Immutable))
	if err != nil {
		return nil, fmt.Errorf("store: open foreign: %w", err)
	}
	db.SetMaxOpenConns(defaultMaxReaders)
	db.SetMaxIdleConns(defaultMaxReaders)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: ping foreign %s: %w", abs, err)
	}
	return db, nil
}
