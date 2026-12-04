package observability

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

func testIntent(attemptID string) attemptlog.Intent {
	return attemptlog.Intent{
		RequestID:    "req-1",
		AttemptID:    attemptID,
		Provider:     "volceapi",
		Model:        "demo/chat",
		ConnectionID: "conn-7",
		Operation:    "chat",
		BodyDigest:   sha256.Sum256([]byte("synthetic body, never logged")),
	}
}

func TestAttemptObserverRecordsEvidence(t *testing.T) {
	m := NewMetrics()
	var logs bytes.Buffer
	observer := NewAttemptObserver(m, slog.New(slog.NewJSONHandler(&logs, nil)))
	intent := testIntent("attempt-1")
	observer.IntentCommitted(intent)
	observer.OutcomeCommitted(intent.AttemptID, attemptlog.Outcome{Execution: attemptlog.Executed, Complete: true, HTTPStatus: 200})

	body := scrape(t, m)
	for _, want := range []string{
		`go_router_attempts_started_total{provider="volceapi"} 1`,
		`go_router_attempts_total{provider="volceapi",execution="EXECUTED"} 1`,
		`go_router_provider_health{provider="volceapi"} 1`,
		`go_router_upstream_responses_total{provider="volceapi",class="2xx"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q\n%s", want, body)
		}
	}
	if strings.Contains(logs.String(), "never logged") {
		t.Errorf("attempt log leaked the body digest input: %s", logs.String())
	}
	var record map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &record); err != nil {
		t.Fatalf("attempt log is not JSON: %v (%s)", err, logs.String())
	}
	for key, want := range map[string]any{
		"request_id": "req-1", "attempt_id": "attempt-1", "provider": "volceapi",
		"model": "demo/chat", "connection_id": "conn-7", "operation": "chat",
		"execution": "EXECUTED", "complete": true, "http_status": float64(200),
	} {
		if record[key] != want {
			t.Errorf("attempt log %q = %v, want %v", key, record[key], want)
		}
	}
	// A finished attempt is no longer tracked.
	observer.OutcomeCommitted(intent.AttemptID, attemptlog.Outcome{Execution: attemptlog.Executed, Complete: true})
	if !strings.Contains(scrape(t, m), "go_router_attempt_outcomes_unattributed_total{execution=\"EXECUTED\"} 1") {
		t.Error("a repeated outcome was not reported as unattributed")
	}
}

func TestAttemptObserverReportsUnattributedOutcomes(t *testing.T) {
	m := NewMetrics()
	var logs bytes.Buffer
	observer := NewAttemptObserver(m, slog.New(slog.NewJSONHandler(&logs, nil)))
	observer.OutcomeCommitted("attempt-unknown", attemptlog.Outcome{Execution: attemptlog.Unknown})

	body := scrape(t, m)
	if !strings.Contains(body, `go_router_attempt_outcomes_unattributed_total{execution="UNKNOWN"} 1`) {
		t.Errorf("unattributed outcome was not counted:\n%s", body)
	}
	if strings.Contains(body, `go_router_attempts_total{provider=`) {
		t.Errorf("an unattributed outcome must not invent a provider series:\n%s", body)
	}
	if !strings.Contains(logs.String(), "dispatch outcome without tracked intent") {
		t.Errorf("unattributed outcome was not logged: %s", logs.String())
	}
}

func TestAttemptObserverBoundsTracking(t *testing.T) {
	m := NewMetrics()
	observer := NewAttemptObserver(m, nil)
	for i := 0; i <= maxTrackedAttempts; i++ {
		observer.IntentCommitted(testIntent("attempt-" + itoa(i)))
	}
	body := scrape(t, m)
	if !strings.Contains(body, "go_router_attempt_tracking_dropped_total 1") {
		t.Errorf("tracking bound was not reported:\n%s", body)
	}
	if !strings.Contains(body, `go_router_attempts_started_total{provider="volceapi"} `+itoa(maxTrackedAttempts+1)) {
		t.Errorf("intents were not counted:\n%s", body)
	}
}

func TestAttemptObserverIsInertWithoutSignals(t *testing.T) {
	var observer *AttemptObserver
	observer.IntentCommitted(testIntent("attempt-1"))
	observer.OutcomeCommitted("attempt-1", attemptlog.Outcome{Execution: attemptlog.NotSent})

	quiet := NewAttemptObserver(nil, nil)
	quiet.IntentCommitted(testIntent("attempt-2"))
	quiet.OutcomeCommitted("attempt-2", attemptlog.Outcome{Execution: attemptlog.NotSent})
}

func TestAttemptObserverMeasuresDuration(t *testing.T) {
	m := NewMetrics()
	observer := NewAttemptObserver(m, nil)
	clock := time.Unix(1700000000, 0)
	observer.now = func() time.Time { return clock }
	observer.IntentCommitted(testIntent("attempt-1"))
	clock = clock.Add(1500 * time.Millisecond)
	observer.OutcomeCommitted("attempt-1", attemptlog.Outcome{Execution: attemptlog.Unknown})

	body := scrape(t, m)
	if !strings.Contains(body, `go_router_attempt_duration_seconds_sum{provider="volceapi"} 1.5`) {
		t.Errorf("attempt duration was not measured:\n%s", body)
	}
	if !strings.Contains(body, `go_router_provider_health{provider="volceapi"} 0`) {
		t.Errorf("UNKNOWN did not mark the provider unhealthy:\n%s", body)
	}
}
