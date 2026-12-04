package antigravityflight

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/codeasier/go-router/internal/antigravitywire"
	"github.com/codeasier/go-router/internal/attemptlog"
)

const closedError = `{"error":{"message":"request could not be completed"}}`

func TestExchangeFailureCases(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 123000000, time.UTC)
	bare := antigravitywire.QuotaHint{RequestRejected: true}
	later := antigravitywire.QuotaHint{ResetAt: now.Add(time.Second)}
	atNow := antigravitywire.QuotaHint{ResetAt: now}
	past := antigravitywire.QuotaHint{ResetAt: now.Add(-time.Second)}
	unknown := antigravitywire.QuotaHint{}
	mixed := antigravitywire.QuotaHint{RequestRejected: true, ResetAt: later.ResetAt}

	tests := []struct {
		name string
		code int
		hint antigravitywire.QuotaHint
		when time.Time
		want int
	}{
		{"bare429", 429, bare, now, 400},
		{"future429", 429, later, now, 429},
		{"future409", 409, later, now, 409},
		{"bare409", 409, bare, now, 502},
		{"equalReset", 429, atNow, now, 502},
		{"pastReset", 409, past, now, 502},
		{"missingReset", 429, unknown, now, 502},
		{"contradictoryFacts", 429, mixed, now, 502},
		{"unrelatedStatus", 401, later, now, 502},
		{"missingClock", 429, later, time.Time{}, 502},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			failure := ObservedExchangeFailure(tc.code, tc.hint, tc.when)
			if failure == nil || failure.Error() != "Antigravity exchange failed" {
				t.Fatal("unbounded diagnostic")
			}
			var records, calls int
			h := newHandler(model, "conn", func(attemptlog.Intent) error {
				records++
				return nil
			}, func(context.Context, string, []byte) (io.ReadCloser, error) {
				calls++
				return nil, failure
			})
			w := post(h, query)
			if w.Code != tc.want || w.Body.String() != closedError || w.Header().Get("Retry-After") != "" || records != 1 || calls != 1 {
				t.Fatalf("status/body/HTTP/journal/exchange: %d %s %v %d %d", w.Code, w.Body.String(), w.Header(), records, calls)
			}
		})
	}
}

func TestExchangeFailureCannotBeInferredFromWrapperStreamOrDeadline(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	typed := ObservedExchangeFailure(429, antigravitywire.QuotaHint{RequestRejected: true}, now)
	tests := []struct {
		name    string
		failure error
		stream  bool
		late    bool
	}{
		{"arbitraryText", errors.New("secret-upstream-429"), false, false},
		{"wrapped", fmt.Errorf("secret-upstream: %w", typed), false, false},
		{"joined", errors.Join(typed, errors.New("secret-upstream")), false, false},
		{"streamAndFailure", typed, true, false},
		{"expired", typed, false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls, records int
				reader, writer := io.Pipe()
				defer reader.Close()
				defer writer.Close()
				stream := &notifyingBody{PipeReader: reader, closed: make(chan struct{})}
				h := newHandler(model, "conn", func(attemptlog.Intent) error { records++; return nil },
					func(context.Context, string, []byte) (io.ReadCloser, error) {
						calls++
						if tc.late {
							time.Sleep(31 * time.Second)
						}
						if tc.stream {
							return stream, tc.failure
						}
						return nil, tc.failure
					})
				w := post(h, query)
				if calls != 1 || records != 1 || w.Code != http.StatusBadGateway || w.Body.String() != closedError {
					t.Fatalf("calls=%d records=%d status=%d body=%q", calls, records, w.Code, w.Body.String())
				}
				if tc.stream && stream.n.Load() != 1 {
					t.Fatal("contradictory stream not closed exactly once")
				}
			})
		})
	}
}

func TestExchangeFailureClientCancellationSuppressesStatus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int
	h := newHandler(model, "conn", func(attemptlog.Intent) error { return nil },
		func(context.Context, string, []byte) (io.ReadCloser, error) {
			calls++
			cancel()
			now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
			return nil, ObservedExchangeFailure(429, antigravitywire.QuotaHint{RequestRejected: true}, now)
		})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(query))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	w.Code = 0
	h.ServeHTTP(w, r)
	if calls != 1 || w.Code != 0 || w.Body.Len() != 0 || len(w.Header()) != 0 {
		t.Fatalf("wrote to canceled client: %d %v %s", w.Code, w.Header(), w.Body)
	}
}

func TestObservedExchangeFailureOverLoopbackWithDurableJournal(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 123000000, time.UTC)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   int
	}{
		{"bareRejection", 429, `{"error":{"status":"RESOURCE_EXHAUSTED","message":"Resource has been exhausted (e.g. check quota).","details":[]}}`, 400},
		{"futureReset", 409, `{"error":{"message":"synthetic-private-diagnostic","details":[{"metadata":{"quotaResetTimeStamp":"2026-11-29T12:01:00.123456Z"}}]}}`, 409},
		{"futureDelay", 429, `{"error":{"message":"synthetic-private-diagnostic","details":[{"retryDelay":"2.6s"}]}}`, 429},
		{"expiredReset", 429, `{"error":{"message":"synthetic-private-diagnostic","details":[{"metadata":{"quotaResetTimeStamp":"2026-11-29T11:59:00Z"}}]}}`, 502},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				dir, j := newJournal(t)
				journalPath := filepath.Join(dir, "dispatch-intents.v1")
				connection := "error-fixture"
				var calls atomic.Int32
				var boundBeforeExchange atomic.Bool
				h, err := New(model, connection, j, func(_ context.Context, bound string, data []byte) (io.ReadCloser, error) {
					lines, err := os.ReadFile(journalPath)
					_, entry, hasHeader := bytes.Cut(lines, []byte{'\n'})
					if calls.Add(1) == 1 {
						boundBeforeExchange.Store(err == nil && hasHeader && bytes.Count(entry, []byte{'\n'}) == 1 &&
							bound == model && string(data) == `{"contents":[{"role":"user","parts":[{"text":"private-query"}]}]}`)
					}
					// Synthetic observations only: no HTTP exchange, credentials or retry.
					hint := antigravitywire.InspectQuota(tc.status, []byte(tc.body), now)
					return nil, ObservedExchangeFailure(tc.status, hint, now)
				})
				if err != nil {
					t.Fatal(err)
				}
				server := httptest.NewServer(h)
				defer server.Close()
				client := server.Client()
				client.Timeout = 2 * time.Second
				q := strings.TrimSuffix(query, "}") + fmt.Sprintf(`,"stream":%t}`, stream)
				res, err := client.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(q))
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				got, err := io.ReadAll(res.Body)
				if err != nil || res.StatusCode != tc.want || string(got) != closedError ||
					res.Header.Get("Content-Type") != "application/json" || res.Header.Get("Retry-After") != "" {
					t.Fatalf("status=%d body=%q headers=%v err=%v", res.StatusCode, got, res.Header, err)
				}
				if calls.Load() != 1 || !boundBeforeExchange.Load() {
					t.Fatal("wrong dispatch, missing durable pre-dispatch record, or retry")
				}
				if err = j.Close(); err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(journalPath)
				_, entry, hasHeader := bytes.Cut(b, []byte{'\n'})
				if err != nil || !hasHeader || bytes.Count(entry, []byte{'\n'}) != 2 || bytes.Contains(b, []byte("private")) ||
					bytes.Contains(b, []byte("RESOURCE_EXHAUSTED")) || bytes.Contains(b, []byte("quotaResetTimeStamp")) ||
					bytes.Contains(b, []byte("retryDelay")) {
					t.Fatalf("wrong or non-private journal: %v", err)
				}
				first, _, _ := bytes.Cut(entry, []byte{'\n'})
				_, jsonPart, ok := bytes.Cut(first, []byte{'\t'})
				var r attemptlog.Record
				if !ok || json.Unmarshal(jsonPart, &r) != nil {
					t.Fatal("could not inspect the intent")
				}
				reopened, err := attemptlog.Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				record, ok, err := reopened.Lookup(r.Intent.RequestID)
				want := attemptlog.Unknown
				if record.Outcome == nil || record.Execution() != want {
					t.Fatal("wrong recovered execution evidence", record.Execution())
				}
				prepared, _, prepErr := prepare([]byte(q), model)
				if err != nil || prepErr != nil || !ok || record.Intent.BodyDigest != sha256.Sum256(prepared) ||
					record.Intent.Provider != "antigravity" || record.Intent.ConnectionID != connection ||
					record.Intent.Model != model || record.Intent.Operation != "chat" {
					t.Fatal("attempt no longer binds the exact request and connection", err, prepErr)
				}
			})
		}
	}
}
