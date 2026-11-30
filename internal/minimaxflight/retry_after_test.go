package minimaxflight

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

func TestRetryAfterHint(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	date := func(d time.Duration) string { return now.Add(d).Format(http.TimeFormat) }
	for _, c := range []struct {
		name string
		raw  []string
		want string
	}{
		{"missing", nil, ""},
		{"empty", []string{""}, ""},
		{"zero", []string{"0"}, "0"},
		{"leading-zeroes", []string{"0000000042"}, "0000000042"},
		{"maximum-seconds", []string{"2592000"}, "2592000"},
		{"too-many-seconds", []string{"2592001"}, ""},
		{"too-many-digits", []string{"00000000000"}, ""},
		{"oversized-number", []string{"9999999999"}, ""},
		{"plus", []string{"+1"}, ""},
		{"minus", []string{"-1"}, ""},
		{"fraction", []string{"1.0"}, ""},
		{"non-ascii", []string{"１"}, ""},
		{"blank", []string{" 42"}, ""},
		{"repeated", []string{"42", "42"}, ""},
		{"repeat-empty", []string{"42", ""}, ""},
		{"joined-seconds", []string{"42, 43"}, ""},
		{"joined-dates", []string{date(time.Hour) + ", " + date(2*time.Hour)}, ""},
		{"date", []string{date(time.Hour)}, date(time.Hour)},
		{"maximum-date", []string{date(maxRetryAfter)}, date(maxRetryAfter)},
		{"too-far-date", []string{date(maxRetryAfter + time.Second)}, ""},
		{"past-date", []string{date(-time.Second)}, ""},
		{"same-date", []string{date(0)}, ""},
		{"wrong-weekday", []string{"Tue" + date(time.Hour)[3:]}, ""},
		{"noncanonical-zone", []string{strings.ReplaceAll(date(time.Hour), "GMT", "UTC")}, ""},
		{"alternate-date", []string{now.Add(time.Hour).Format(time.RFC850)}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := http.Header{"Retry-After": c.raw}
			if got := retryAfterHint(h, now); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestMiniMaxRetryAfterOverLoopback(t *testing.T) {
	const upstreamOnly = "fixture-upstream-only"
	const attempt = "retry-after-fixture"
	const quota = `{"error":{"message":"quota exhausted fixture-upstream-only"}}`
	const denied = `{"error":{"message":"permission denied fixture-upstream-only"}}`
	const rateLimit = `{"type":"error","error":{"type":"rate_limit_error","message":"usage limit reached"}}`
	const refused = `{"type":"error","error":{"type":"upstream_refused"}}`
	const badGateway = `{"type":"error","error":{"type":"upstream_invalid"}}`
	date := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	for _, c := range []struct {
		name                 string
		upstream, status     int
		raw                  []string
		encoding, body       string
		wantHeader, wantBody string
	}{
		{"native-seconds", 429, 429, []string{"42"}, "", denied, "42", refused},
		{"native-date", 429, 429, []string{date}, "", denied, date, refused},
		{"quota-402", 402, 429, []string{"0"}, "", quota, "0", rateLimit},
		{"quota-403", 403, 429, []string{date}, "", quota, date, rateLimit},
		{"native-duplicate", 429, 429, []string{"42", "42"}, "", denied, "", refused},
		{"quota-duplicate", 402, 429, []string{date, "42"}, "", quota, "", rateLimit},
		{"quota-combined", 403, 429, []string{"42, 43"}, "", quota, "", rateLimit},
		{"native-too-large", 429, 429, []string{"2592001"}, "", denied, "", refused},
		{"native-past", 429, 429, []string{past}, "", denied, "", refused},
		{"native-missing", 429, 429, nil, "", denied, "", refused},
		{"no-quota-403", 403, 403, []string{"42"}, "", denied, "", refused},
		{"unrelated-503", 503, 503, []string{"42"}, "", denied, "", refused},
		{"redirect", 307, 502, []string{"42"}, "", denied, "", badGateway},
		{"compressed-429", 429, 502, []string{"42"}, "gzip", denied, "", badGateway},
		{"success", 200, 200, []string{"42"}, "", response, "", response},
	} {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			var journal atomic.Pointer[attemptlog.Journal]
			f := rig(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error("cannot read fixture request", err)
					return
				}
				rec, ok, err := journal.Load().Lookup(attempt)
				if err != nil || !ok || rec.Intent.BodyDigest != sha256.Sum256(body) ||
					rec.Intent.Provider != provider || rec.Intent.Operation != "messages" {
					t.Error("expected durable digest before the outbound write")
				}
				if r.Method != "POST" || r.RequestURI != "/mavis/api/v1/llm/v1/messages" || r.Host != host ||
					r.TLS == nil || r.TLS.ServerName != host || r.Header.Get("Authorization") != "Bearer "+bearer ||
					r.Header.Get("Retry-After") != "" {
					t.Error("unexpected fixture authority, credential scope, or inbound header")
				}
				for _, value := range c.raw {
					w.Header().Add("Retry-After", value)
				}
				w.Header().Set("X-Should-Retry", "true")
				w.Header().Set("Anthropic-Ratelimit-Requests-Remaining", "0")
				w.Header().Set("Location", "https://unrouted.invalid/")
				w.Header().Set("Set-Cookie", upstreamOnly)
				w.Header().Set("Content-Type", "application/json")
				if c.encoding != "" {
					w.Header().Set("Content-Encoding", c.encoding)
				}
				w.WriteHeader(c.upstream)
				io.WriteString(w, c.body)
			})
			journal.Store(f.log)
			h := f.handler(t, "MiniMax-M3", "", nil)
			h.allocate = func() string { return attempt }
			entry := httptest.NewServer(h)
			defer entry.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			r, err := http.NewRequestWithContext(ctx, "POST", entry.URL+"/v1/messages", strings.NewReader(request))
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Retry-After", "999")
			res, err := entry.Client().Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			got, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != c.status || !jEqual(got, []byte(c.wantBody)) ||
				strings.Contains(string(got), upstreamOnly) || calls.Load() != 1 || f.store.calls.Load() != 1 {
				t.Fatalf("unexpected status, envelope or dispatch: %d, calls=%d, access=%d, err=%v",
					res.StatusCode, calls.Load(), f.store.calls.Load(), err)
			}
			values := res.Header.Values("Retry-After")
			if c.wantHeader == "" && len(values) != 0 || c.wantHeader != "" && (len(values) != 1 || values[0] != c.wantHeader) {
				t.Fatalf("Retry-After: %q, want %q", values, c.wantHeader)
			}
			for _, key := range []string{"X-Should-Retry", "Anthropic-Ratelimit-Requests-Remaining", "Location", "Set-Cookie", "Content-Encoding"} {
				if len(res.Header.Values(key)) != 0 {
					t.Fatal("forwarded unrelated header", key)
				}
			}
		})
	}
}
