package attemptlog

// Observer receives durable dispatch records after they are committed. It exists
// for metrics and structured logs only: an implementation must be concurrency
// safe, must not block, must not panic and must never influence dispatch, retry,
// fallback or settlement. A nil Observer disables notification.
type Observer interface {
	// IntentCommitted reports one durably recorded dispatch intent.
	IntentCommitted(Intent)
	// OutcomeCommitted reports one final observation for an existing intent.
	OutcomeCommitted(attemptID string, outcome Outcome)
}

// notifyIntent runs after the record is durable. A fault in an observer must
// never change dispatch behaviour, so a panic is contained here; the record
// itself is already committed and is never rolled back.
func (j *Journal) notifyIntent(in Intent) {
	observer := j.options.Observer
	if observer == nil {
		return
	}
	defer func() { _ = recover() }()
	observer.IntentCommitted(in)
}

// notifyOutcome runs after the final observation is durable.
func (j *Journal) notifyOutcome(attemptID string, outcome Outcome) {
	observer := j.options.Observer
	if observer == nil {
		return
	}
	defer func() { _ = recover() }()
	observer.OutcomeCommitted(attemptID, outcome)
}
