package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/observability"
)

func TestMetricsListenerServesOnlyTheExposition(t *testing.T) {
	metrics := observability.NewMetrics()
	listener, err := NewMetricsListener(MetricsOptions{Addr: "127.0.0.1:12345", Metrics: metrics})
	if err != nil {
		t.Fatalf("new metrics listener: %v", err)
	}
	metrics.ObserveRequest(observability.ListenerInference, "GET", "/v1/models", 200, 0, 2, 0, false)

	rec := httptest.NewRecorder()
	listener.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = HTTP %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("content type = %q", got)
	}
	if !strings.Contains(rec.Body.String(), `go_router_requests_total{listener="inference",method="GET",route="/v1/models",status="2xx"} 1`) {
		t.Fatalf("exposition is missing the observed request:\n%s", rec.Body.String())
	}

	// The metrics listener is instrumented for metrics only: a scrape is visible
	// without an access log, a readiness gate or a drain gate.
	rec = httptest.NewRecorder()
	metrics.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec.Body.String(), `go_router_requests_total{listener="metrics",method="GET",route="/metrics",status="2xx"} 1`) {
		t.Fatalf("the metrics listener did not count its own scrape:\n%s", rec.Body.String())
	}

	// The metrics listener never exposes inference, management or profiles.
	for _, target := range []string{"/admin/v1/status", "/v1/models", "/healthz", "/readyz", "/debug/pprof/", "/debug/pprof/heap"} {
		rec = httptest.NewRecorder()
		listener.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = HTTP %d, want 404", target, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("GET %s Cache-Control = %q", target, got)
		}
	}
	rec = httptest.NewRecorder()
	listener.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", strings.NewReader("x")))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics = HTTP %d", rec.Code)
	}
}

func TestPprofIsOptIn(t *testing.T) {
	metrics := observability.NewMetrics()
	listener, err := NewMetricsListener(MetricsOptions{Addr: "127.0.0.1:12345", Metrics: metrics, Pprof: true})
	if err != nil {
		t.Fatalf("new metrics listener: %v", err)
	}
	rec := httptest.NewRecorder()
	listener.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /debug/pprof/ = HTTP %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	listener.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/cmdline", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /debug/pprof/cmdline = HTTP %d", rec.Code)
	}
}

func TestPprofProfileWindowIsBounded(t *testing.T) {
	metrics := observability.NewMetrics()
	listener, err := NewMetricsListener(MetricsOptions{Addr: "127.0.0.1:12345", Metrics: metrics, Pprof: true})
	if err != nil {
		t.Fatalf("new metrics listener: %v", err)
	}
	for _, query := range []string{"?seconds=600", "?seconds=0", "?seconds=-1", "?seconds=abc"} {
		rec := httptest.NewRecorder()
		listener.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/profile"+query, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("profile%s = HTTP %d, want 400", query, rec.Code)
		}
	}
}

func TestMetricsListenerValidation(t *testing.T) {
	metrics := observability.NewMetrics()
	for _, tc := range []struct {
		name string
		opts MetricsOptions
	}{
		{"public address", MetricsOptions{Addr: "0.0.0.0:12345", Metrics: metrics}},
		{"zero port", MetricsOptions{Addr: "127.0.0.1:0", Metrics: metrics}},
		{"hostname", MetricsOptions{Addr: "localhost:12345", Metrics: metrics}},
		{"zone", MetricsOptions{Addr: "[::1%lo]:12345", Metrics: metrics}},
		{"no registry", MetricsOptions{Addr: "127.0.0.1:12345"}},
	} {
		if err := ValidateMetricsOptions(tc.opts); err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
		if _, err := NewMetricsListener(tc.opts); err == nil {
			t.Errorf("%s: built a listener", tc.name)
		}
	}
}

func TestLocalInferenceReadinessUsesPublishedState(t *testing.T) {
	readiness := observability.NewReadiness()
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// An inner handler's own optimistic answer must not decide readiness.
		_, _ = w.Write([]byte(`{"ready":true}`))
	})
	srv, err := NewLocalProviderWithOptions("127.0.0.1:12345", inner, ListenerOptions{Readiness: readiness})
	if err != nil {
		t.Fatalf("new local provider: %v", err)
	}

	rec := serveLocal(t, srv, http.MethodGet, "/readyz")
	if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != `{"ready":false}` {
		t.Fatalf("unready = HTTP %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Go-Router-Readiness-Reason"); got == "" {
		t.Fatal("unready response has no reason header")
	}

	readiness.Set(true, "")
	rec = serveLocal(t, srv, http.MethodGet, "/readyz")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"ready":true}` {
		t.Fatalf("ready = HTTP %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Go-Router-Readiness-Reason"); got != "" {
		t.Fatalf("ready response carried a reason: %q", got)
	}

	// Liveness is independent of readiness.
	rec = serveLocal(t, srv, http.MethodGet, "/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = HTTP %d", rec.Code)
	}
}

func TestLocalInferenceKeepsItsGuardAndGainsIdentifiers(t *testing.T) {
	metrics := observability.NewMetrics()
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	srv, err := NewLocalProviderWithOptions("127.0.0.1:12345", inner, ListenerOptions{Metrics: metrics})
	if err != nil {
		t.Fatalf("new local provider: %v", err)
	}

	rec := serveLocal(t, srv, http.MethodGet, "/v1/models")
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("local request = HTTP %d %q", rec.Code, rec.Body.String())
	}
	if len(rec.Header().Get("X-Request-ID")) != 32 {
		t.Fatalf("X-Request-ID = %q", rec.Header().Get("X-Request-ID"))
	}

	// A browser origin and a foreign Host stay refused, and are still counted.
	rec = serveLocal(t, srv, http.MethodGet, "/v1/models", func(r *http.Request) { r.Header.Set("Origin", "https://example.test") })
	if rec.Code != http.StatusForbidden {
		t.Fatalf("origin request = HTTP %d", rec.Code)
	}
	rec = serveLocal(t, srv, http.MethodGet, "/v1/models", func(r *http.Request) { r.Host = "evil.test" })
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign host request = HTTP %d", rec.Code)
	}
	exposition := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(exposition, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := exposition.Body.String()
	for _, want := range []string{
		`go_router_requests_total{listener="inference",method="GET",route="/v1/models",status="2xx"} 1`,
		`go_router_requests_total{listener="inference",method="GET",route="/v1/models",status="4xx"} 2`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
}

func TestManagementStatusReportsDrain(t *testing.T) {
	readiness := observability.NewReadiness()
	readiness.Set(true, "")
	admin := newTestAdminListener(t, ManagementOptions{
		Addr:          "127.0.0.1:12345",
		NodeID:        "west-1",
		Key:           managementTestKey,
		Identity:      func() (string, string, bool) { return "r1", "digest", true },
		Observability: &ListenerOptions{Readiness: readiness, Metrics: observability.NewMetrics()},
	})
	w := adminRequest(t, admin, http.MethodGet, managementStatusPath, managementTestKey, "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ready":true`) {
		t.Fatalf("status before drain = HTTP %d %s", w.Code, w.Body)
	}
	if len(w.Header().Get("X-Request-ID")) != 32 {
		t.Fatalf("management response has no request ID: %q", w.Header().Get("X-Request-ID"))
	}

	readiness.Set(false, "draining")
	w = adminRequest(t, admin, http.MethodGet, managementStatusPath, managementTestKey, "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ready":false`) {
		t.Fatalf("status during drain = HTTP %d %s", w.Code, w.Body)
	}
}

func serveLocal(t *testing.T, srv *Server, method, target string, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	r.Host = "127.0.0.1:12345"
	for _, m := range mutate {
		m(r)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	return w
}
