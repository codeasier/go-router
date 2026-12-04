package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
)

func benchStore(b *testing.B) *Store {
	b.Helper()
	s, err := Open(context.Background(), Options{Path: newPath(b), MaxReaders: 4})
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	if err := s.Migrate(context.Background()); err != nil {
		s.Close()
		b.Fatalf("migrate: %v", err)
	}
	b.Cleanup(func() { s.Close() })
	return s
}

func appendRecord(ctx context.Context, s *Store, id string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO dispatch_records (attempt_id, request_id, occurred_at, provider, model, connection_id, execution, created_at)
			 VALUES (?, 'req', ?, 'fixture', 'fixture/model', 'c1', 'UNKNOWN', ?)`,
			id, now(), now())
		return err
	})
}

func BenchmarkAppendDispatchRecord(b *testing.B) {
	ctx := context.Background()
	s := benchStore(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := appendRecord(ctx, s, fmt.Sprintf("attempt-%d", i)); err != nil {
			b.Fatalf("append: %v", err)
		}
	}
}

func BenchmarkAppendDispatchRecordBatch100(b *testing.B) {
	ctx := context.Background()
	s := benchStore(b)
	const batch = 100
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		err := s.Write(ctx, func(tx *sql.Tx) error {
			for j := 0; j < batch; j++ {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO dispatch_records (attempt_id, request_id, occurred_at, provider, model, connection_id, execution, created_at)
					 VALUES (?, 'req', ?, 'fixture', 'fixture/model', 'c1', 'UNKNOWN', ?)`,
					fmt.Sprintf("attempt-%d-%d", i, j), now(), now()); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			b.Fatalf("append batch: %v", err)
		}
	}
	b.ReportMetric(float64(b.N*batch)/b.Elapsed().Seconds(), "rows/s")
}

func BenchmarkConcurrentReadWrite(b *testing.B) {
	ctx := context.Background()
	s := benchStore(b)
	for i := 0; i < 1000; i++ {
		if err := appendRecord(ctx, s, fmt.Sprintf("seed-%d", i)); err != nil {
			b.Fatalf("seed: %v", err)
		}
	}

	var readerWG sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, 8)
	for r := 0; r < 4; r++ {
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
				if err := s.reader.QueryRowContext(ctx,
					`SELECT count(*) FROM dispatch_records WHERE connection_id = 'c1'`).Scan(&count); err != nil {
					errs <- err
					return
				}
			}
		}()
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := appendRecord(ctx, s, fmt.Sprintf("attempt-%d", i)); err != nil {
			b.Fatalf("append: %v", err)
		}
	}
	b.StopTimer()
	close(stop)
	readerWG.Wait()
	close(errs)
	for err := range errs {
		b.Fatalf("reader: %v", err)
	}
}

func BenchmarkReadRecentRecords(b *testing.B) {
	ctx := context.Background()
	s := benchStore(b)
	for i := 0; i < 1000; i++ {
		if err := appendRecord(ctx, s, fmt.Sprintf("seed-%d", i)); err != nil {
			b.Fatalf("seed: %v", err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := s.reader.QueryContext(ctx,
			`SELECT attempt_id, execution FROM dispatch_records ORDER BY occurred_at DESC LIMIT 50`)
		if err != nil {
			b.Fatalf("query: %v", err)
		}
		count := 0
		for rows.Next() {
			var id, execution string
			if err := rows.Scan(&id, &execution); err != nil {
				rows.Close()
				b.Fatalf("scan: %v", err)
			}
			count++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			b.Fatalf("rows: %v", err)
		}
		rows.Close()
		if count != 50 {
			b.Fatalf("rows = %d, want 50", count)
		}
	}
}
