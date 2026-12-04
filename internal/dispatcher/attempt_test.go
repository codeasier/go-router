package dispatcher

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

func logFixture(t *testing.T) (string, *attemptlog.Journal) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	j, err := attemptlog.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return dir, j
}

func intent(id string) attemptlog.Intent {
	return attemptlog.Intent{RequestID: "request-1", AttemptID: id, Provider: "fixture", Model: "fixture/chat", ConnectionID: "conn", Operation: "chat", BodyDigest: sha256.Sum256([]byte("private-request"))}
}

type countedBody struct {
	io.ReadCloser
	closes atomic.Int32
}

func (b *countedBody) Close() error { b.closes.Add(1); return b.ReadCloser.Close() }

func TestExecutionFactsAndNoReplay(t *testing.T) {
	for _, tc := range []struct {
		name                                           string
		status                                         int
		cancelBefore, transportError, complete, reject bool
		want                                           attemptlog.Execution
	}{
		{name: "cancel-after-intent", cancelBefore: true, want: attemptlog.NotSent},
		{name: "transport-error", transportError: true, want: attemptlog.Unknown},
		{name: "http-429", status: 429, want: attemptlog.Unknown},
		{name: "http-400", status: 400, want: attemptlog.Unknown},
		{name: "http-200-no-terminal", status: 200, want: attemptlog.Unknown},
		{name: "validated-terminal", status: 200, complete: true, want: attemptlog.Executed},
		{name: "trusted-pre-execution-proof", reject: true, want: attemptlog.RejectedWithoutExecution},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, j := logFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			in := intent("one")
			a, err := Begin(ctx, j, in)
			if err != nil {
				t.Fatal(err)
			}
			if tc.cancelBefore {
				cancel()
			}
			body := &countedBody{ReadCloser: io.NopCloser(strings.NewReader("fixture"))}
			calls := 0
			send := func(context.Context) (*http.Response, error) {
				calls++
				r, found, err := j.Lookup(in.AttemptID)
				if err != nil || !found || r.Intent != in || r.Outcome != nil {
					t.Fatal("transport preceded durable intent")
				}
				if tc.transportError {
					return &http.Response{Body: body}, errors.New("private-transport-error")
				}
				if tc.reject {
					return nil, ErrRejectedWithoutExecution
				}
				return &http.Response{StatusCode: tc.status, Body: body}, nil
			}
			_, _ = a.Send(send)
			if tc.complete {
				a.Completed(nil)
			}
			if err := a.Finish(); err != nil {
				t.Fatal(err)
			}
			if err := a.Finish(); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Send(send); !errors.Is(err, ErrState) {
				t.Fatal("finalized capability reusable")
			}
			wantCalls := 1
			if tc.cancelBefore {
				wantCalls = 0
			}
			wantCloses := wantCalls
			if tc.reject {
				wantCloses = 0
			}
			if calls != wantCalls || body.closes.Load() != int32(wantCloses) {
				t.Fatal("wrong call/close count", calls, body.closes.Load())
			}
			j.Close()
			j, err = attemptlog.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			r, found, err := j.Lookup(in.AttemptID)
			if err != nil || !found || r.Execution() != tc.want || r.Outcome == nil || r.Outcome.HTTPStatus != tc.status {
				t.Fatal("lost durable classification", r, err)
			}
			if _, err := Begin(t.Context(), j, in); !errors.Is(err, attemptlog.ErrDuplicate) {
				t.Fatal("recovered final enabled resend")
			}
		})
	}
}

func TestCancellationClosesBlockedUpstreamBody(t *testing.T) {
	_, j := logFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a, err := Begin(ctx, j, intent("one"))
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	defer w.Close()
	body := &countedBody{ReadCloser: r}
	resp, err := a.Send(func(context.Context) (*http.Response, error) { return &http.Response{StatusCode: 200, Body: body}, nil })
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _, _ = io.ReadAll(resp.Body); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not unblock upstream Read")
	}
	if err := a.Finish(); err != nil {
		t.Fatal(err)
	}
	if body.closes.Load() != 1 {
		t.Fatal("body not closed exactly once")
	}
	rc, found, err := j.Lookup("one")
	if err != nil || !found || rc.Execution() != attemptlog.Unknown {
		t.Fatal("cancelled execution is not unknown")
	}
}

type faultLog struct {
	intentErr, outcomeErr error
	intents, outcomes     int
}

func (l *faultLog) RecordIntent(attemptlog.Intent) error           { l.intents++; return l.intentErr }
func (l *faultLog) RecordOutcome(string, attemptlog.Outcome) error { l.outcomes++; return l.outcomeErr }

func TestRequiredRecordFailures(t *testing.T) {
	l := &faultLog{intentErr: attemptlog.ErrUnavailable}
	if a, err := Begin(t.Context(), l, intent("one")); a != nil || !errors.Is(err, attemptlog.ErrUnavailable) || l.outcomes != 0 {
		t.Fatal("failed intent authorized an attempt")
	}
	l.intentErr, l.outcomeErr = nil, attemptlog.ErrUnavailable
	a, err := Begin(t.Context(), l, intent("two"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = a.Send(func(context.Context) (*http.Response, error) { return nil, errors.New("ambiguous") })
	func() {
		defer func() {
			if recover() != http.ErrAbortHandler {
				t.Error("outcome failure gave a clean HTTP finish")
			}
		}()
		a.EndHTTP()
	}()
	if err := a.Finish(); !errors.Is(err, attemptlog.ErrUnavailable) || l.outcomes != 1 {
		t.Fatal("failed outcome was retried or forgotten")
	}
}

func TestOneShotBeforeFinalization(t *testing.T) {
	_, j := logFixture(t)
	a, err := Begin(t.Context(), j, intent("one"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Finish()
	calls := 0
	send := func(context.Context) (*http.Response, error) { calls++; return nil, errors.New("ambiguous") }
	_, _ = a.Send(send)
	if _, err := a.Send(send); !errors.Is(err, ErrState) || calls != 1 {
		t.Fatal("one intent authorized multiple sends")
	}
}

func TestRefusalProofCannotBeInferredFromContradictoryEvidence(t *testing.T) {
	for _, mode := range []string{"wrapped", "joined", "response", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			_, j := logFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a, err := Begin(ctx, j, intent("one"))
			if err != nil {
				t.Fatal(err)
			}
			_, _ = a.Send(func(context.Context) (*http.Response, error) {
				switch mode {
				case "wrapped":
					return nil, fmt.Errorf("private: %w", ErrRejectedWithoutExecution)
				case "joined":
					return nil, errors.Join(ErrRejectedWithoutExecution, errors.New("private"))
				case "response":
					return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader("opaque"))}, ErrRejectedWithoutExecution
				default:
					cancel()
					return nil, ErrRejectedWithoutExecution
				}
			})
			if err := a.Finish(); err != nil {
				t.Fatal(err)
			}
			r, _, err := j.Lookup("one")
			if err != nil || r.Execution() != attemptlog.Unknown {
				t.Fatal("contradictory proof enabled retry class", r, err)
			}
		})
	}
}

func TestFallbackAllowedRequiresNonExecutionProof(t *testing.T) {
	for class, want := range map[attemptlog.Execution]bool{
		attemptlog.NotSent:                  true,
		attemptlog.RejectedWithoutExecution: true,
		attemptlog.Executed:                 false,
		attemptlog.Unknown:                  false,
		attemptlog.Execution("SUCCESS"):     false,
		attemptlog.Execution(""):            false,
	} {
		if FallbackAllowed(class) != want {
			t.Fatal("wrong fallback eligibility", class)
		}
	}
}

func TestOutcomeSnapshotIsStableAfterFinish(t *testing.T) {
	_, j := logFixture(t)
	a, err := Begin(t.Context(), j, intent("one"))
	if err != nil {
		t.Fatal(err)
	}
	if got := a.Outcome(); got.Execution != attemptlog.NotSent || got.Complete || got.Usage != nil {
		t.Fatal("fresh attempt must be NOT_SENT", got)
	}
	if _, err := a.Send(func(context.Context) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("body"))}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := a.Outcome(); got.Execution != attemptlog.Unknown || got.HTTPStatus != 200 {
		t.Fatal("entered executor must be UNKNOWN", got)
	}
	a.Completed(nil)
	if err := a.Finish(); err != nil {
		t.Fatal(err)
	}
	before := a.Outcome()
	if before.Execution != attemptlog.Executed || !before.Complete {
		t.Fatal("wrong finalized snapshot", before)
	}
	a.Completed(&attemptlog.Usage{})
	if err := a.Finish(); err != nil {
		t.Fatal(err)
	}
	if after := a.Outcome(); after.Execution != before.Execution || after.Complete != before.Complete || after.Usage != nil {
		t.Fatal("finalized evidence changed", after)
	}
	r, found, err := j.Lookup("one")
	if err != nil || !found || r.Outcome == nil || r.Outcome.Execution != attemptlog.Executed {
		t.Fatal("durable outcome mismatch", r, err)
	}
}
