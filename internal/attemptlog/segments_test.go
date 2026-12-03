//go:build linux || darwin

package attemptlog

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
)

var testSegments = Options{SegmentBytes: 8192, MaxSegments: 4}

const segmentedRecordCount = 64

func fillSegments(t *testing.T, j *Journal) {
	t.Helper()
	for i := 0; i < segmentedRecordCount; i++ {
		if err := j.RecordIntent(fixture(fmt.Sprintf("segmented-%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if j.segment < 2 {
		t.Fatal("fixture did not rotate")
	}
}

func TestSegmentedRecoveryAfterOwnerExit(t *testing.T) {
	const key = "GOROUTER_TEST_SEGMENTED_CHILD_DIR"
	if dir := os.Getenv(key); dir != "" {
		j, err := CreateWithOptions(dir, testSegments)
		if err != nil {
			t.Fatal(err)
		}
		fillSegments(t, j)
		os.Exit(0)
	}
	dir := privateDir(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestSegmentedRecoveryAfterOwnerExit$")
	cmd.Env = append(os.Environ(), key+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v %s", err, out)
	}
	j, err := OpenWithOptions(dir, testSegments)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, err := Open(dir); err == nil {
		t.Fatal("rotation released the owner lock")
	}
	for i := 0; i < segmentedRecordCount; i++ {
		in := fixture(fmt.Sprintf("segmented-%02d", i))
		r, found, err := j.Lookup(in.AttemptID)
		if err != nil || !found || r.Intent != in {
			t.Fatalf("lost archived receipt %d: %v", i, err)
		}
		if err := j.RecordIntent(in); !errors.Is(err, ErrDuplicate) {
			t.Fatalf("archive replay %d: %v", i, err)
		}
	}
	first, err := os.ReadFile(filepath.Join(dir, filename))
	if err != nil || !bytes.HasSuffix(first, []byte(segmentSeal)) {
		t.Fatal("legacy reader could ignore later segments")
	}
	// V1 readers treat this non-record marker as corruption, rather than
	// reopening only the first file and forgetting later dispatches.
	if _, valid := decodeRecord([]byte(segmentSeal)); valid {
		t.Fatal("seal is a valid legacy record")
	}
	if err := j.RecordIntent(fixture("after-recovery")); err != nil {
		t.Fatal(err)
	}
}

func TestSegmentCapacityPreservesReceipts(t *testing.T) {
	dir := privateDir(t)
	options := Options{SegmentBytes: 8192, MaxSegments: 2}
	j, err := CreateWithOptions(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for ; count < 100; count++ {
		err := j.RecordIntent(fixture(fmt.Sprintf("capacity-%02d", count)))
		if errors.Is(err, ErrFull) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if count == 100 || j.segment != 1 || j.failed {
		t.Fatal("capacity did not reject safely")
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = OpenWithOptions(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for i := 0; i < count; i++ {
		in := fixture(fmt.Sprintf("capacity-%02d", i))
		if _, found, err := j.Lookup(in.AttemptID); err != nil || !found {
			t.Fatal("capacity evicted a receipt")
		}
		if err := j.RecordIntent(in); !errors.Is(err, ErrDuplicate) {
			t.Fatal("capacity weakened replay fencing")
		}
	}
}

func TestRotationFailureClosesDispatchBarrier(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprint(partial), func(t *testing.T) {
			dir := privateDir(t)
			j, err := CreateWithOptions(dir, testSegments)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; ; i++ {
				in := fixture(fmt.Sprintf("before-%02d", i))
				line := lineFor(Record{Intent: in, UnixMilli: 1})
				if j.size+int64(len(line)+len(segmentSeal))+32 > j.options.SegmentBytes {
					break
				}
				if err := j.RecordIntent(in); err != nil {
					t.Fatal(err)
				}
			}
			// Force the next valid record into a new segment; fail persistence
			// of the old segment's seal before any transport can be authorized.
			j.options.SegmentBytes = j.size + int64(len(segmentSeal))
			j.writer = faultyWriter{j.file, partial}
			if err := j.RecordIntent(fixture("rotation-ambiguous")); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("rotation: %v", err)
			}
			if err := j.RecordIntent(fixture("fresh-after-failure")); !errors.Is(err, ErrUnavailable) {
				t.Fatal("failed rotation authorized a dispatch")
			}
			j.Close()
			recovered, err := OpenWithOptions(dir, testSegments)
			if partial {
				if !errors.Is(err, ErrCorrupt) {
					if recovered != nil {
						recovered.Close()
					}
					t.Fatalf("torn seal accepted: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer recovered.Close()
			if _, found, err := recovered.Lookup("rotation-ambiguous"); err != nil || found {
				t.Fatal("failed barrier invented a dispatch intent")
			}
			if err := recovered.RecordIntent(fixture("after-reconcile")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSegmentChainRejectsMissingOrUnsealedFiles(t *testing.T) {
	for _, kind := range []string{"missing", "torn", "unsealed", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := privateDir(t)
			j, err := CreateWithOptions(dir, testSegments)
			if err != nil {
				t.Fatal(err)
			}
			fillSegments(t, j)
			j.Close()
			name := filepath.Join(dir, segmentName(1))
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "missing":
				err = os.Remove(name)
			case "torn":
				err = os.WriteFile(name, data[:len(data)-1], 0600)
			case "unsealed":
				err = os.WriteFile(name, bytes.TrimSuffix(data, []byte(segmentSeal)), 0600)
			case "symlink":
				other := filepath.Join(dir, "unrelated")
				if err = os.WriteFile(other, data, 0600); err == nil {
					err = os.Remove(name)
				}
				if err == nil {
					err = os.Symlink(other, name)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if recovered, err := OpenWithOptions(dir, testSegments); err == nil {
				recovered.Close()
				t.Fatal("invalid archive chain accepted")
			}
		})
	}
}

func TestLookupCorruptionStopsNewDispatch(t *testing.T) {
	dir := privateDir(t)
	j, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if err := j.RecordIntent(fixture("before-corruption")); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, filename)
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	data[len(header)] ^= 1
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := j.Lookup("before-corruption"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("lookup: %v", err)
	}
	if err := j.RecordIntent(fixture("after-corruption")); !errors.Is(err, ErrUnavailable) {
		t.Fatal("detected corruption did not close the dispatch barrier")
	}
}

func BenchmarkRecordIntent(b *testing.B) {
	for _, tc := range []struct {
		name    string
		options Options
	}{
		{"single-sync", Options{BatchSize: 1}},
		{"default", Options{}},
		{"segments-32KiB", Options{SegmentBytes: 32 << 10}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			dir := b.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				b.Fatal(err)
			}
			j, err := CreateWithOptions(dir, tc.options)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := j.Close(); err != nil {
					b.Error(err)
				}
			})
			var sequence atomic.Uint64
			b.SetParallelism(16)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					in := fixture(fmt.Sprintf("bench-%d", sequence.Add(1)))
					if err := j.RecordIntent(in); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}
