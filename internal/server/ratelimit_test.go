package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/ingress"
	"github.com/codeasier/go-router/internal/observability"
	"github.com/codeasier/go-router/internal/ratelimit"
)

const (
	rateLimitKeyOne = "server-rate-limit-fixture-key-0123456789"
	rateLimitKeyTwo = "server-rate-limit-fixture-key-cdef01234"
)

// exhausted returns a limiter whose bucket holds one token and refills so
// slowly that no test can race a refill.
func exhausted(t *testing.T) *ratelimit.Limiter {
	t.Helper()
	l, err := ratelimit.New(0.001, 1)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func countingRoutes(called *int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*called++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("served"))
	})
}

func envelopeOf(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	var envelope struct {
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("unreadable envelope %q: %v", w.Body.String(), err)
	}
	return envelope.Error
}

// The request rate limit applies to both inference listeners, sits inside
// instrumentation so a refusal is identified, and never reaches handler state.
// Each listener owns its own bucket, so one exhausted listener cannot starve
// another.
func TestRateLimitOnInferenceListeners(t *testing.T) {
	metrics := observability.NewMetrics()
	readiness := observability.NewReadiness()
	readiness.Set(true, "")

	for name, tc := range map[string]struct {
		local        bool
		method, path string
	}{
		"local": {true, http.MethodPost, "/v1/chat/completions"},
		"bare":  {false, http.MethodGet, "/v1/models"},
	} {
		t.Run(name, func(t *testing.T) {
			opts := ListenerOptions{Metrics: metrics, Readiness: readiness, Drain: &observability.Drain{}, Limiter: exhausted(t)}
			called := 0
			var handler http.Handler
			if tc.local {
				// The default listener serves its own probes and model listing
				// and mounts no caller-supplied routes, so only the local
				// listener can prove that a refused request never reaches
				// handler state.
				local, err := NewLocalProviderWithOptions("127.0.0.1:20128", countingRoutes(&called), opts)
				if err != nil {
					t.Fatal(err)
				}
				handler = local.Handler()
			} else {
				handler = NewWithOptions("127.0.0.1:20128", opts).Handler()
			}
			request := func(method, target string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, target, strings.NewReader(`{"model":"m"}`))
				r.Host = "127.0.0.1:20128"
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w
			}

			// Probes are exempt and never spend the single token.
			for _, probe := range []string{"/healthz", "/readyz"} {
				if w := request(http.MethodGet, probe); w.Code != http.StatusOK {
					t.Fatalf("%s = %d, want 200", probe, w.Code)
				}
			}
			if called != 0 {
				t.Fatalf("probes reached the route handler %d times", called)
			}

			if first := request(tc.method, tc.path); first.Code != http.StatusOK {
				t.Fatalf("first inference request = %d, want 200", first.Code)
			}
			before := called

			second := request(tc.method, tc.path)
			if second.Code != http.StatusTooManyRequests {
				t.Fatalf("second inference request = %d, want 429", second.Code)
			}
			if called != before {
				t.Fatalf("a refused request reached handler state: %d -> %d", before, called)
			}
			seconds, err := strconv.Atoi(second.Header().Get("Retry-After"))
			if err != nil || seconds < 1 {
				t.Fatalf("Retry-After = %q", second.Header().Get("Retry-After"))
			}
			if second.Header().Get("Cache-Control") != "no-store" || second.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("headers = %v", second.Header())
			}
			id := second.Header().Get("X-Request-ID")
			if len(id) != 32 {
				t.Fatalf("X-Request-ID = %q, want a 32-character identifier", id)
			}
			detail := envelopeOf(t, second)
			if detail["message"] != "rate limit exceeded" || detail["request_id"] != id {
				t.Fatalf("envelope = %v, header id = %q", detail, id)
			}
			if strings.Contains(second.Body.String(), tc.path) {
				t.Fatalf("refusal echoed the path: %s", second.Body.String())
			}

			// A probe still answers while the listener sheds load.
			if w := request(http.MethodGet, "/healthz"); w.Code != http.StatusOK {
				t.Fatalf("probe while limited = %d, want 200", w.Code)
			}
		})
	}
}

// Authentication runs before the bucket, so an unauthenticated flood cannot
// spend the tokens of an authenticated caller.
func TestRateLimitRunsAfterAuthentication(t *testing.T) {
	auth, err := ingress.New([]string{rateLimitKeyOne, rateLimitKeyTwo})
	if err != nil {
		t.Fatal(err)
	}
	metrics := observability.NewMetrics()
	readiness := observability.NewReadiness()
	readiness.Set(true, "")
	opts := ListenerOptions{Metrics: metrics, Readiness: readiness, Drain: &observability.Drain{}, Auth: auth, Limiter: exhausted(t)}

	called := 0
	local, err := NewLocalProviderWithOptions("127.0.0.1:20128", countingRoutes(&called), opts)
	if err != nil {
		t.Fatal(err)
	}
	request := func(key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		r.Host = "127.0.0.1:20128"
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		local.Handler().ServeHTTP(w, r)
		return w
	}

	for i := 0; i < 3; i++ {
		if w := request(""); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated request %d = %d, want 401", i, w.Code)
		}
	}
	if called != 0 {
		t.Fatalf("unauthenticated requests reached handler state: %d", called)
	}
	if w := request(rateLimitKeyOne); w.Code != http.StatusOK {
		t.Fatalf("authenticated request after an unauthenticated flood = %d, want 200", w.Code)
	}
	if w := request(rateLimitKeyTwo); w.Code != http.StatusTooManyRequests {
		t.Fatalf("second authenticated request = %d, want 429", w.Code)
	}
}

// A drain refuses work before the bucket is consulted, and an unlimited
// listener serves every request.
func TestRateLimitDoesNotOutrankTheDrain(t *testing.T) {
	metrics := observability.NewMetrics()
	readiness := observability.NewReadiness()
	readiness.Set(true, "")
	drain := &observability.Drain{}
	opts := ListenerOptions{Metrics: metrics, Readiness: readiness, Drain: drain, Limiter: exhausted(t)}

	called := 0
	local, err := NewLocalProviderWithOptions("127.0.0.1:20128", countingRoutes(&called), opts)
	if err != nil {
		t.Fatal(err)
	}
	request := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		r.Host = "127.0.0.1:20128"
		w := httptest.NewRecorder()
		local.Handler().ServeHTTP(w, r)
		return w
	}
	if w := request(); w.Code != http.StatusOK {
		t.Fatalf("first request = %d", w.Code)
	}
	drain.Start()
	w := request()
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "draining") {
		t.Fatalf("drained request = %d, body %q", w.Code, w.Body.String())
	}
	if called != 1 {
		t.Fatalf("handler calls = %d, want 1", called)
	}

	unlimited := 0
	free, err := NewLocalProviderWithOptions("127.0.0.1:20128", countingRoutes(&unlimited), ListenerOptions{Metrics: metrics, Readiness: readiness})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		r.Host = "127.0.0.1:20128"
		w := httptest.NewRecorder()
		free.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("unlimited request %d = %d", i, w.Code)
		}
	}
	if unlimited != 5 {
		t.Fatalf("unlimited listener served %d requests, want 5", unlimited)
	}
}

// The management listener keeps its own trust boundary: an inference rate limit
// carried in its observability options must not apply to it.
func TestManagementListenerIgnoresTheInferenceRateLimit(t *testing.T) {
	metrics := observability.NewMetrics()
	key := "management-read-key-0123456789abcdef0123"
	management, err := NewManagementWithOptions(ManagementOptions{
		Addr:          "127.0.0.1:20129",
		NodeID:        "node-a",
		Key:           key,
		Observability: &ListenerOptions{Metrics: metrics, Limiter: exhausted(t)},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		r := httptest.NewRequest(http.MethodGet, "/admin/v1/status", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		management.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("management status %d = %d, want 200", i, w.Code)
		}
	}
}
