// Command sqlite-harness compares the two candidate SQLite drivers under the
// connection discipline go-router intends to ship: WAL, synchronous=FULL, a
// 5s busy timeout, one writer connection and a separate reader pool.
//
// It is a measurement tool for docs/adr/0004-sqlite-driver.md and
// docs/benchmarks/sqlite-driver.md. It is a separate module on purpose: the
// CGO driver must never become a dependency of the go-router module.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
	_ "modernc.org/sqlite"
)

type result struct {
	Driver       string  `json:"driver"`
	Workload     string  `json:"workload"`
	Run          int     `json:"run"`
	Ops          int     `json:"ops"`
	Seconds      float64 `json:"seconds"`
	OpsPerSecond float64 `json:"ops_per_second"`
	Extra        string  `json:"extra,omitempty"`
}

const schema = `CREATE TABLE dispatch_records (
  attempt_id TEXT PRIMARY KEY,
  request_id TEXT NOT NULL DEFAULT '',
  occurred_at TEXT NOT NULL,
  provider TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  connection_id TEXT NOT NULL DEFAULT '',
  operation TEXT NOT NULL DEFAULT '',
  body_digest TEXT NOT NULL DEFAULT '',
  execution TEXT NOT NULL,
  complete INTEGER NOT NULL DEFAULT 0,
  http_status INTEGER,
  error_class TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
)`

const index = `CREATE INDEX idx_dispatch_records_occurred_at ON dispatch_records (occurred_at)`

func driverName(driver string) (string, error) {
	switch driver {
	case "modernc":
		return "sqlite", nil
	case "mattn":
		return "sqlite3", nil
	default:
		return "", fmt.Errorf("unknown driver %q", driver)
	}
}

func dsn(driver, path string) (string, error) {
	params := url.Values{}
	params.Set("_txlock", "immediate")
	params.Set("_busy_timeout", "5000")
	switch driver {
	case "modernc":
		params.Add("_pragma", "journal_mode(WAL)")
		params.Add("_pragma", "synchronous(FULL)")
		params.Add("_pragma", "foreign_keys(1)")
	case "mattn":
		params.Set("_journal_mode", "WAL")
		params.Set("_synchronous", "FULL")
		params.Set("_foreign_keys", "on")
	default:
		return "", fmt.Errorf("unknown driver %q", driver)
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: params.Encode()}
	return u.String(), nil
}

type handles struct {
	writer *sql.DB
	reader *sql.DB
}

func openHandles(driver, path string, readers int) (*handles, error) {
	name, err := driverName(driver)
	if err != nil {
		return nil, err
	}
	dsnValue, err := dsn(driver, path)
	if err != nil {
		return nil, err
	}
	writer, err := sql.Open(name, dsnValue)
	if err != nil {
		return nil, err
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	writer.SetConnMaxLifetime(0)
	reader, err := sql.Open(name, dsnValue)
	if err != nil {
		writer.Close()
		return nil, err
	}
	reader.SetMaxOpenConns(readers)
	reader.SetMaxIdleConns(readers)
	return &handles{writer: writer, reader: reader}, nil
}

func (h *handles) close() {
	h.reader.Close()
	h.writer.Close()
}

func stamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func insertRow(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO dispatch_records (attempt_id, request_id, occurred_at, provider, model, connection_id, execution, created_at)
		 VALUES (?, 'req', ?, 'fixture', 'fixture/model', 'c1', 'UNKNOWN', ?)`,
		id, stamp(), stamp())
	return err
}

func prepare(driver, dir string, readers int) (*handles, string, error) {
	path := filepath.Join(dir, fmt.Sprintf("%s-%d.db", driver, time.Now().UnixNano()))
	h, err := openHandles(driver, path, readers)
	if err != nil {
		return nil, "", err
	}
	ctx := context.Background()
	if _, err := h.writer.ExecContext(ctx, schema); err != nil {
		h.close()
		return nil, "", err
	}
	if _, err := h.writer.ExecContext(ctx, index); err != nil {
		h.close()
		return nil, "", err
	}
	return h, path, nil
}

func runSingle(ctx context.Context, driver, dir string, readers, rows, run int) (result, error) {
	h, path, err := prepare(driver, dir, readers)
	if err != nil {
		return result{}, err
	}
	defer os.Remove(path)
	defer h.close()

	start := time.Now()
	for i := 0; i < rows; i++ {
		tx, err := h.writer.BeginTx(ctx, nil)
		if err != nil {
			return result{}, err
		}
		if err := insertRow(ctx, tx, fmt.Sprintf("single-%d", i)); err != nil {
			tx.Rollback()
			return result{}, err
		}
		if err := tx.Commit(); err != nil {
			return result{}, err
		}
	}
	elapsed := time.Since(start)
	return result{Driver: driver, Workload: "single", Run: run, Ops: rows, Seconds: elapsed.Seconds(),
		OpsPerSecond: float64(rows) / elapsed.Seconds()}, nil
}

func runBatch(ctx context.Context, driver, dir string, readers, rows, run int) (result, error) {
	h, path, err := prepare(driver, dir, readers)
	if err != nil {
		return result{}, err
	}
	defer os.Remove(path)
	defer h.close()

	const batch = 100
	start := time.Now()
	for i := 0; i < rows/batch; i++ {
		tx, err := h.writer.BeginTx(ctx, nil)
		if err != nil {
			return result{}, err
		}
		for j := 0; j < batch; j++ {
			if err := insertRow(ctx, tx, fmt.Sprintf("batch-%d-%d", i, j)); err != nil {
				tx.Rollback()
				return result{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return result{}, err
		}
	}
	elapsed := time.Since(start)
	ops := (rows / batch) * batch
	return result{Driver: driver, Workload: "batch100", Run: run, Ops: ops, Seconds: elapsed.Seconds(),
		OpsPerSecond: float64(ops) / elapsed.Seconds()}, nil
}

func runConcurrent(ctx context.Context, driver, dir string, readers, rows, run int) (result, error) {
	h, path, err := prepare(driver, dir, readers)
	if err != nil {
		return result{}, err
	}
	defer os.Remove(path)
	defer h.close()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, readers)
	queries := make([]int, readers)
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				var count int
				if err := h.reader.QueryRowContext(ctx,
					`SELECT count(*) FROM dispatch_records WHERE connection_id = 'c1'`).Scan(&count); err != nil {
					errs <- err
					return
				}
				queries[r]++
			}
		}(r)
	}

	start := time.Now()
	for i := 0; i < rows; i++ {
		tx, err := h.writer.BeginTx(ctx, nil)
		if err != nil {
			close(stop)
			wg.Wait()
			return result{}, err
		}
		if err := insertRow(ctx, tx, fmt.Sprintf("concurrent-%d", i)); err != nil {
			tx.Rollback()
			close(stop)
			wg.Wait()
			return result{}, err
		}
		if err := tx.Commit(); err != nil {
			close(stop)
			wg.Wait()
			return result{}, err
		}
	}
	elapsed := time.Since(start)
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return result{}, err
		}
	}
	total := 0
	for _, q := range queries {
		total += q
	}
	return result{Driver: driver, Workload: "concurrent", Run: run, Ops: rows, Seconds: elapsed.Seconds(),
		OpsPerSecond: float64(rows) / elapsed.Seconds(),
		Extra:        fmt.Sprintf("readers=%d reader_queries=%d", readers, total)}, nil
}

func runRead(ctx context.Context, driver, dir string, readers, rows, run int) (result, error) {
	h, path, err := prepare(driver, dir, readers)
	if err != nil {
		return result{}, err
	}
	defer os.Remove(path)
	defer h.close()

	for i := 0; i < 1000; i++ {
		tx, err := h.writer.BeginTx(ctx, nil)
		if err != nil {
			return result{}, err
		}
		if err := insertRow(ctx, tx, fmt.Sprintf("seed-%d", i)); err != nil {
			tx.Rollback()
			return result{}, err
		}
		if err := tx.Commit(); err != nil {
			return result{}, err
		}
	}

	start := time.Now()
	for i := 0; i < rows; i++ {
		rowsIter, err := h.reader.QueryContext(ctx,
			`SELECT attempt_id, execution FROM dispatch_records ORDER BY occurred_at DESC LIMIT 50`)
		if err != nil {
			return result{}, err
		}
		count := 0
		for rowsIter.Next() {
			var id, execution string
			if err := rowsIter.Scan(&id, &execution); err != nil {
				rowsIter.Close()
				return result{}, err
			}
			count++
		}
		if err := rowsIter.Err(); err != nil {
			rowsIter.Close()
			return result{}, err
		}
		rowsIter.Close()
		if count != 50 {
			return result{}, fmt.Errorf("read returned %d rows, want 50", count)
		}
	}
	elapsed := time.Since(start)
	return result{Driver: driver, Workload: "read50", Run: run, Ops: rows, Seconds: elapsed.Seconds(),
		OpsPerSecond: float64(rows) / elapsed.Seconds()}, nil
}

func main() {
	driver := flag.String("driver", "modernc", "modernc or mattn")
	workload := flag.String("workload", "all", "single, batch, concurrent, read or all")
	rows := flag.Int("rows", 1000, "rows (or queries for read)")
	readers := flag.Int("readers", 4, "reader pool size")
	repeat := flag.Int("repeat", 3, "runs per workload")
	dir := flag.String("dir", "", "directory for temporary databases (default: system temp)")
	flag.Parse()

	if *dir == "" {
		*dir = os.TempDir()
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx := context.Background()
	enc := json.NewEncoder(os.Stdout)

	runners := map[string]func(context.Context, string, string, int, int, int) (result, error){
		"single":     runSingle,
		"batch":      runBatch,
		"concurrent": runConcurrent,
		"read":       runRead,
	}
	order := []string{"single", "batch", "concurrent", "read"}
	for _, name := range order {
		if *workload != "all" && *workload != name {
			continue
		}
		for run := 1; run <= *repeat; run++ {
			res, err := runners[name](ctx, *driver, *dir, *readers, *rows, run)
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s/%s run %d: %v\n", *driver, name, run, err)
				os.Exit(1)
			}
			if err := enc.Encode(res); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
	}
}
