//go:build linux || darwin

package attemptlog

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestOutcomeRecoveryAcrossSegments(t *testing.T) {
	dir := privateDir(t)
	options := Options{SegmentBytes: 4200, MaxSegments: 16}
	j, err := CreateWithOptions(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	classes := []Execution{NotSent, RejectedWithoutExecution, Executed, Unknown}
	for i := range 20 {
		in := fixture(fmt.Sprintf("outcome-%02d", i))
		if err := j.RecordIntent(in); err != nil {
			t.Fatal(err)
		}
		r, found, err := j.Lookup(in.AttemptID)
		if err != nil || !found || r.Execution() != Unknown || r.Outcome != nil {
			t.Fatal("intent was mistaken for execution")
		}
		class := classes[i%len(classes)]
		out := Outcome{Execution: class, Complete: class == Executed}
		if class == Executed {
			zero := int64(0)
			out.Usage = &Usage{OutputTokens: &zero}
		}
		if err := j.RecordOutcome(in.AttemptID, out); err != nil {
			t.Fatal(err)
		}
		if err := j.RecordOutcome(in.AttemptID, out); !errors.Is(err, ErrDuplicate) {
			t.Fatal("mutable final", err)
		}
	}
	if j.segment == 0 {
		t.Fatal("test did not cross segments")
	}
	j.Close()
	j, err = OpenWithOptions(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for i := range 20 {
		in := fixture(fmt.Sprintf("outcome-%02d", i))
		r, found, err := j.Lookup(in.AttemptID)
		if err != nil || !found || r.Intent != in || r.Outcome == nil || r.Execution() != classes[i%4] {
			t.Fatal("lost recovered fact", r, err)
		}
		if r.Execution() == Executed && (r.Outcome.Usage.OutputTokens == nil || *r.Outcome.Usage.OutputTokens != 0 || r.Outcome.Usage.InputTokens != nil || r.Outcome.Usage.TotalTokens != nil) {
			t.Fatal("missing usage was invented")
		}
		if err := j.RecordIntent(in); !errors.Is(err, ErrDuplicate) {
			t.Fatal("final enabled a replay", err)
		}
	}
}

func TestOutcomeSyncAndFailureFence(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			dir := privateDir(t)
			j, err := Create(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			if err := j.RecordIntent(fixture("one")); err != nil {
				t.Fatal(err)
			}
			w := &blockedGroupWriter{file: j.file, entered: make(chan struct{}), release: make(chan struct{}), fail: fail}
			j.writer = w
			var once sync.Once
			unblock := func() { once.Do(func() { close(w.release) }) }
			defer unblock()
			done := make(chan error, 1)
			go func() { done <- j.RecordOutcome("one", Outcome{Execution: Executed, Complete: true}) }()
			select {
			case <-w.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("no sync")
			}
			select {
			case err := <-done:
				t.Fatal("outcome escaped before sync", err)
			default:
			}
			unblock()
			err = <-done
			if fail && !errors.Is(err, ErrUnavailable) || !fail && err != nil {
				t.Fatal("wrong sync result", err)
			}
			if fail && !errors.Is(j.RecordIntent(fixture("two")), ErrUnavailable) {
				t.Fatal("outcome failure did not fence new dispatch")
			}
			j.Close()
			recovered, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer recovered.Close()
			if err := recovered.RecordIntent(fixture("one")); !errors.Is(err, ErrDuplicate) {
				t.Fatal("unacknowledged append enabled a replay")
			}
		})
	}
}

func TestOutcomeChainRejectsInvalidTransitions(t *testing.T) {
	first := Record{Intent: fixture("one"), UnixMilli: 10}
	final := first
	final.UnixMilli, final.Outcome = 11, &Outcome{Execution: Executed, Complete: true}
	changed := final
	changed.Intent.Model = "another/model"
	older := final
	older.UnixMilli = 9
	invalid := final
	invalid.Outcome = &Outcome{Execution: Unknown, Complete: true}
	for name, data := range map[string][]byte{
		"orphan":             lineFor(final),
		"changed-binding":    append(lineFor(first), lineFor(changed)...),
		"older":              append(lineFor(first), lineFor(older)...),
		"duplicate-final":    append(append(lineFor(first), lineFor(final)...), lineFor(final)...),
		"intent-after-final": append(append(lineFor(first), lineFor(final)...), lineFor(first)...),
		"invalid-fact":       append(lineFor(first), lineFor(invalid)...),
		"torn-final":         append(lineFor(first), bytes.TrimSuffix(lineFor(final), []byte("\n"))...),
	} {
		t.Run(name, func(t *testing.T) {
			dir := privateDir(t)
			path := filepath.Join(dir, filename)
			data = append([]byte(header), data...)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if j, err := Open(dir); !errors.Is(err, ErrCorrupt) {
				if j != nil {
					j.Close()
				}
				t.Fatal("invalid outcome recovered", err)
			}
			if got, _ := os.ReadFile(path); !bytes.Equal(got, data) {
				t.Fatal("recovery repaired invalid evidence")
			}
		})
	}
}

func TestOutcomeCrashRecovery(t *testing.T) {
	const key = "GOROUTER_TEST_OUTCOME_CHILD"
	if dir := os.Getenv(key); dir != "" {
		j, err := Create(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"unfinished", "finished"} {
			if err := j.RecordIntent(fixture(id)); err != nil {
				t.Fatal(err)
			}
		}
		if err := j.RecordOutcome("finished", Outcome{Execution: Executed, Complete: true}); err != nil {
			t.Fatal(err)
		}
		os.Exit(0) // no Close and no request replay by the recovering process
	}
	dir := privateDir(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestOutcomeCrashRecovery$")
	cmd.Env = append(os.Environ(), key+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %s %v", out, err)
	}
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for id, want := range map[string]Execution{"unfinished": Unknown, "finished": Executed} {
		r, found, err := j.Lookup(id)
		if err != nil || !found || r.Execution() != want {
			t.Fatal("wrong crash recovery classification", r, err)
		}
		if err := j.RecordIntent(fixture(id)); !errors.Is(err, ErrDuplicate) {
			t.Fatal("recovered attempt replayed")
		}
	}
}

func TestOutcomeValidationAndConcurrentFinal(t *testing.T) {
	j, err := Create(privateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if err := j.RecordIntent(fixture("one")); err != nil {
		t.Fatal(err)
	}
	negative := int64(-1)
	for _, out := range []Outcome{{Execution: "SUCCESS"}, {Execution: Unknown, Complete: true}, {Execution: NotSent, HTTPStatus: 429}, {Execution: Unknown, Usage: &Usage{}}, {Execution: Executed, Usage: &Usage{InputTokens: &negative}}} {
		invalid, err := Create(privateDir(t))
		if err != nil {
			t.Fatal(err)
		}
		defer invalid.Close()
		if err := invalid.RecordIntent(fixture("one")); err != nil {
			t.Fatal(err)
		}
		if err := invalid.RecordOutcome("one", out); !errors.Is(err, ErrInvalid) {
			t.Fatal("invalid fact accepted", out, err)
		}
		if err := invalid.RecordIntent(fixture("later")); !errors.Is(err, ErrUnavailable) {
			t.Fatal("invalid required outcome did not fence", err)
		}
	}
	done := make(chan error, 32)
	for range 32 {
		go func() { done <- j.RecordOutcome("one", Outcome{Execution: Unknown}) }()
	}
	success := 0
	for range 32 {
		err := <-done
		if err == nil {
			success++
		} else if !errors.Is(err, ErrDuplicate) {
			t.Fatal(err)
		}
	}
	if success != 1 {
		t.Fatal("finalized more than once", success)
	}
}

func TestOrphanOutcomeFailsClosed(t *testing.T) {
	j, err := Create(privateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if err := j.RecordOutcome("absent", Outcome{Execution: Unknown}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err := j.RecordIntent(fixture("later")); !errors.Is(err, ErrUnavailable) {
		t.Fatal("orphan required outcome did not fence", err)
	}
}

func TestOutcomeCapacityFailurePreservesUnknown(t *testing.T) {
	dir := privateDir(t)
	options := Options{SegmentBytes: 4200, MaxSegments: 1}
	j, err := CreateWithOptions(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for i := 0; ; i++ {
		err := j.RecordIntent(fixture(fmt.Sprintf("full-%03d", i)))
		if errors.Is(err, ErrFull) {
			break
		}
		if err != nil || i > 100 {
			t.Fatal("did not reach bounded capacity", err)
		}
	}
	if err := j.RecordOutcome("full-000", Outcome{Execution: Executed, Complete: true}); !errors.Is(err, ErrFull) {
		t.Fatal("outcome ignored capacity", err)
	}
	if err := j.RecordIntent(fixture("after-full-outcome")); !errors.Is(err, ErrUnavailable) {
		t.Fatal("outcome failure did not fence", err)
	}
	j.Close()
	j, err = OpenWithOptions(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	r, found, err := j.Lookup("full-000")
	if err != nil || !found || r.Outcome != nil || r.Execution() != Unknown {
		t.Fatal("failed final was promoted to success", err)
	}
}

func TestTornOutcomeNeverRepairsOrReplays(t *testing.T) {
	dir := privateDir(t)
	j, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.RecordIntent(fixture("one")); err != nil {
		t.Fatal(err)
	}
	j.writer = faultyWriter{file: j.file, partial: true}
	if err := j.RecordOutcome("one", Outcome{Execution: Unknown}); !errors.Is(err, ErrUnavailable) {
		t.Fatal("torn outcome acknowledged", err)
	}
	j.Close()
	path := filepath.Join(dir, filename)
	before, _ := os.ReadFile(path)
	if j, err := Open(dir); !errors.Is(err, ErrCorrupt) {
		if j != nil {
			j.Close()
		}
		t.Fatal("torn outcome recovered", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("recovery removed ambiguous final")
	}
}
