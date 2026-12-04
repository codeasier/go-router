//go:build linux || darwin

package attemptlog

import (
	"errors"
	"sync"
	"testing"
)

type recordingObserver struct {
	mu       sync.Mutex
	intents  []Intent
	outcomes []string
}

func (o *recordingObserver) IntentCommitted(in Intent) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.intents = append(o.intents, in)
}

func (o *recordingObserver) OutcomeCommitted(attemptID string, outcome Outcome) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.outcomes = append(o.outcomes, attemptID+":"+string(outcome.Execution))
}

func (o *recordingObserver) snapshot() ([]Intent, []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]Intent(nil), o.intents...), append([]string(nil), o.outcomes...)
}

type panickingObserver struct{}

func (panickingObserver) IntentCommitted(Intent)           { panic("observer fault") }
func (panickingObserver) OutcomeCommitted(string, Outcome) { panic("observer fault") }

func TestObserverSeesDurableRecordsOnce(t *testing.T) {
	observer := &recordingObserver{}
	j, err := CreateWithOptions(privateDir(t), Options{Observer: observer})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	in := fixture("observer-1")
	if err := j.RecordIntent(in); err != nil {
		t.Fatal(err)
	}
	out := Outcome{Execution: Executed, Complete: true}
	if err := j.RecordOutcome(in.AttemptID, out); err != nil {
		t.Fatal(err)
	}
	// A repeated final observation is refused and must not be reported twice.
	if err := j.RecordOutcome(in.AttemptID, out); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate outcome = %v", err)
	}

	intents, outcomes := observer.snapshot()
	if len(intents) != 1 || intents[0] != in {
		t.Fatalf("intents = %+v", intents)
	}
	if len(outcomes) != 1 || outcomes[0] != "observer-1:EXECUTED" {
		t.Fatalf("outcomes = %v", outcomes)
	}
}

func TestObserverFaultDoesNotChangeDurability(t *testing.T) {
	j, err := CreateWithOptions(privateDir(t), Options{Observer: panickingObserver{}})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	in := fixture("observer-panic")
	if err := j.RecordIntent(in); err != nil {
		t.Fatalf("an observer fault changed the dispatch barrier: %v", err)
	}
	out := Outcome{Execution: NotSent}
	if err := j.RecordOutcome(in.AttemptID, out); err != nil {
		t.Fatalf("an observer fault changed the final observation: %v", err)
	}
	record, found, err := j.Lookup(in.AttemptID)
	if err != nil || !found || record.Execution() != NotSent {
		t.Fatalf("record = %+v found %v err %v", record, found, err)
	}
}

func TestNilObserverIsTheDefault(t *testing.T) {
	j, err := Create(privateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	in := fixture("observer-none")
	if err := j.RecordIntent(in); err != nil {
		t.Fatal(err)
	}
	if err := j.RecordOutcome(in.AttemptID, Outcome{Execution: NotSent}); err != nil {
		t.Fatal(err)
	}
}
