//go:build linux || darwin

package attemptlog

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type blockedGroupWriter struct {
	file    *os.File
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	syncs   atomic.Int32
	fail    bool
}

func (w *blockedGroupWriter) Write(data []byte) (int, error) { return w.file.Write(data) }
func (w *blockedGroupWriter) Sync() error {
	w.syncs.Add(1)
	w.once.Do(func() { close(w.entered) })
	<-w.release
	if w.fail {
		return errors.New("injected group sync failure")
	}
	return w.file.Sync()
}

func TestGroupCommitRequiresSuccessfulSync(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			dir := privateDir(t)
			j, err := CreateWithOptions(dir, Options{BatchSize: 16, BatchWindow: 10 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			writer := &blockedGroupWriter{file: j.file, entered: make(chan struct{}), release: make(chan struct{}), fail: fail}
			j.writer = writer
			var once sync.Once
			unblock := func() { once.Do(func() { close(writer.release) }) }
			defer unblock()
			results := make(chan error, 16)
			start := make(chan struct{})
			for i := 0; i < 16; i++ {
				go func() { <-start; results <- j.RecordIntent(fixture(fmt.Sprintf("group-%02d", i))) }()
			}
			close(start)
			select {
			case <-writer.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("batch did not reach sync")
			}
			select {
			case err := <-results:
				t.Fatalf("receipt escaped before sync: %v", err)
			default:
			}
			unblock()
			for i := 0; i < 16; i++ {
				err := <-results
				if fail && !errors.Is(err, ErrUnavailable) || !fail && err != nil {
					t.Fatalf("receipt after sync: %v", err)
				}
			}
			if !fail && writer.syncs.Load() >= 16 {
				t.Fatal("concurrent intents were not coalesced")
			}
			if fail {
				if err := j.RecordIntent(fixture("later")); !errors.Is(err, ErrUnavailable) {
					t.Fatal("failed group admitted another attempt")
				}
			}
			j.Close()
			recovered, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer recovered.Close()
			for i := 0; i < 16; i++ {
				id := fmt.Sprintf("group-%02d", i)
				_, found, err := recovered.Lookup(id)
				// Failure can leave an unwritten queued tail. Any observed
				// complete intent is nevertheless fenced, never retried.
				if err != nil || !fail && !found {
					t.Fatalf("recovery %s: %v %v", id, found, err)
				}
				if found {
					if err := recovered.RecordIntent(fixture(id)); !errors.Is(err, ErrDuplicate) {
						t.Fatal("recovered group could replay")
					}
				}
			}
		})
	}
}

func TestGroupDeduplicatesPendingAttempts(t *testing.T) {
	j, err := CreateWithOptions(privateDir(t), Options{BatchSize: 16, BatchWindow: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	results := make(chan error, 16)
	for i := 0; i < 16; i++ {
		go func() { results <- j.RecordIntent(fixture("one-attempt")) }()
	}
	success := 0
	for i := 0; i < 16; i++ {
		if err := <-results; err == nil {
			success++
		} else if !errors.Is(err, ErrDuplicate) {
			t.Fatal(err)
		}
	}
	if success != 1 {
		t.Fatalf("%d dispatches authorized for one pending attempt", success)
	}
}

func TestCloseWaitsForPendingGroup(t *testing.T) {
	dir := privateDir(t)
	j, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	writer := &blockedGroupWriter{file: j.file, entered: make(chan struct{}), release: make(chan struct{})}
	j.writer = writer
	var once sync.Once
	unblock := func() { once.Do(func() { close(writer.release) }) }
	defer unblock()
	result := make(chan error, 1)
	go func() { result <- j.RecordIntent(fixture("pending-close")) }()
	select {
	case <-writer.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("missing pending sync")
	}
	closed := make(chan error, 1)
	go func() { closed <- j.Close() }()
	select {
	case <-closed:
		t.Fatal("closed before pending persistence")
	case <-time.After(20 * time.Millisecond):
	}
	unblock()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if err := j.RecordIntent(fixture("after-close")); !errors.Is(err, ErrUnavailable) {
		t.Fatal("closed queue accepted an intent")
	}
	recovered, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	if _, found, err := recovered.Lookup("pending-close"); err != nil || !found {
		t.Fatal("close lost accepted intent")
	}
}
