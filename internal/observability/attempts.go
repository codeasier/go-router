package observability

import (
	"log/slog"
	"sync"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

// maxTrackedAttempts bounds the in-flight intents one process remembers for
// outcome attribution. Every attempt is required to finish, so this only guards
// against a pathological caller leaking map entries.
const maxTrackedAttempts = 4096

type trackedAttempt struct {
	intent  attemptlog.Intent
	started time.Time
}

// AttemptObserver turns durable dispatch records into metrics and structured
// logs. It observes evidence; it never authorizes, retries, schedules or
// settles anything.
type AttemptObserver struct {
	metrics *Metrics
	logger  *slog.Logger
	now     func() time.Time

	mu      sync.Mutex
	pending map[string]trackedAttempt
}

// NewAttemptObserver builds an observer for one process. A nil metrics or
// logger disables that half.
func NewAttemptObserver(metrics *Metrics, logger *slog.Logger) *AttemptObserver {
	return &AttemptObserver{
		metrics: metrics,
		logger:  logger,
		now:     time.Now,
		pending: make(map[string]trackedAttempt),
	}
}

// IntentCommitted records one durable dispatch intent.
func (o *AttemptObserver) IntentCommitted(intent attemptlog.Intent) {
	if o == nil {
		return
	}
	if o.metrics != nil {
		o.metrics.ObserveAttemptIntent(intent.Provider)
	}
	o.mu.Lock()
	if len(o.pending) >= maxTrackedAttempts {
		o.mu.Unlock()
		if o.metrics != nil {
			o.metrics.AddAttemptTrackingDropped()
		}
		return
	}
	o.pending[intent.AttemptID] = trackedAttempt{intent: intent, started: o.now()}
	o.mu.Unlock()
}

// OutcomeCommitted records one final observation. Only bounded identifiers and
// evidence classes are logged: never a body, header, URL or credential.
func (o *AttemptObserver) OutcomeCommitted(attemptID string, outcome attemptlog.Outcome) {
	if o == nil {
		return
	}
	o.mu.Lock()
	tracked, known := o.pending[attemptID]
	delete(o.pending, attemptID)
	o.mu.Unlock()

	now := o.now()
	if !known {
		if o.metrics != nil {
			o.metrics.ObserveUnattributedOutcome(string(outcome.Execution))
		}
		if o.logger != nil {
			o.logger.Warn("dispatch outcome without tracked intent",
				"attempt_id", attemptID,
				"execution", string(outcome.Execution))
		}
		return
	}
	duration := now.Sub(tracked.started)
	if o.metrics != nil {
		o.metrics.ObserveAttemptOutcome(tracked.intent.Provider, string(outcome.Execution), outcome.HTTPStatus, duration, now)
	}
	if o.logger != nil {
		o.logger.Info("dispatch attempt",
			"request_id", tracked.intent.RequestID,
			"attempt_id", tracked.intent.AttemptID,
			"provider", tracked.intent.Provider,
			"model", tracked.intent.Model,
			"connection_id", tracked.intent.ConnectionID,
			"operation", tracked.intent.Operation,
			"execution", string(outcome.Execution),
			"complete", outcome.Complete,
			"http_status", outcome.HTTPStatus,
			"duration_ms", duration.Milliseconds())
	}
}
