package observability

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMiddlewareAssignsRequestIDAndCountsBytes(t *testing.T) {
	m := NewMetrics()
	middleware := &Middleware{Listener: ListenerInference, Metrics: m}
	handler := middleware.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := RequestID(r.Context()); len(got) != 32 {
			t.Errorf("context request ID = %q", got)
		}
		body := make([]byte, 7)
		if _, err := r.Body.Read(body); err != nil && err.Error() != "EOF" {
			t.Errorf("read body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("created"))
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("payload"))
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated || rec.Body.String() != "created" {
		t.Fatalf("response = HTTP %d %q", rec.Code, rec.Body)
	}
	id := rec.Header().Get("X-Request-ID")
	if len(id) != 32 {
		t.Fatalf("X-Request-ID = %q", id)
	}
	body := scrape(t, m)
	for _, want := range []string{
		`go_router_requests_total{listener="inference",method="POST",route="/v1/chat/completions",status="2xx"} 1`,
		`go_router_request_bytes_total{listener="inference",route="/v1/chat/completions"} 7`,
		`go_router_response_bytes_total{listener="inference",route="/v1/chat/completions"} 7`,
		`go_router_inflight_requests{listener="inference"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q\n%s", want, body)
		}
	}
}

func TestMiddlewareLogsNoBodyHeaderOrQuery(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	middleware := &Middleware{Listener: ListenerInference, Metrics: NewMetrics(), Logger: logger}
	handler := middleware.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = bytes.NewBuffer(nil).ReadFrom(r.Body)
		_, _ = w.Write([]byte("ok"))
	}))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions?token=query-secret-marker", strings.NewReader(`{"prompt":"body-secret-marker"}`))
	req.Header.Set("Authorization", "Bearer header-secret-marker")
	req.Header.Set("Cookie", "cookie-secret-marker")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	out := logs.String()
	for _, marker := range []string{"body-secret-marker", "query-secret-marker", "header-secret-marker", "cookie-secret-marker"} {
		if strings.Contains(out, marker) {
			t.Errorf("log leaked %q: %s", marker, out)
		}
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected one access log line, got %d: %s", len(lines), out)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("access log is not JSON: %v (%s)", err, lines[0])
	}
	for _, key := range []string{"request_id", "listener", "method", "route", "status", "request_bytes", "response_bytes", "duration_ms", "stream"} {
		if _, ok := record[key]; !ok {
			t.Errorf("access log is missing %q: %s", key, lines[0])
		}
	}
	for _, forbidden := range []string{"path", "query", "headers", "body", "authorization", "cookie", "url", "remote_addr"} {
		if _, ok := record[forbidden]; ok {
			t.Errorf("access log recorded %q: %s", forbidden, lines[0])
		}
	}
	if record["route"] != "/v1/chat/completions" {
		t.Errorf("route label = %v", record["route"])
	}
}

func TestMiddlewareRefusesNewRequestsWhileDraining(t *testing.T) {
	drain := &Drain{}
	m := NewMetrics()
	middleware := &Middleware{Listener: ListenerInference, Metrics: m, Drain: drain}
	handler := middleware.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("served"))
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("before drain: HTTP %d", rec.Code)
	}

	if !drain.Start() {
		t.Fatal("drain did not start")
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Connection") != "close" {
		t.Fatalf("during drain: HTTP %d connection %q", rec.Code, rec.Header().Get("Connection"))
	}
	if !strings.Contains(rec.Body.String(), "draining") {
		t.Fatalf("drain refusal body = %q", rec.Body.String())
	}

	// Liveness, readiness and node status stay observable while draining.
	for _, path := range []string{"/healthz", "/readyz"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s during drain: HTTP %d", path, rec.Code)
		}
	}
	if !strings.Contains(scrape(t, m), `go_router_requests_total{listener="inference",method="GET",route="/v1/models",status="5xx"} 1`) {
		t.Error("refused request was not counted")
	}
}

type flushRecorder struct {
	*httptest.ResponseRecorder
	flushes int
}

func (f *flushRecorder) Flush() { f.flushes++ }

func TestMiddlewareKeepsStreamingAndResponseController(t *testing.T) {
	m := NewMetrics()
	middleware := &Middleware{Listener: ListenerInference, Metrics: m}
	handler := middleware.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: one\n\n"))
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush through the wrapper: %v", err)
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))

	rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))

	if rec.flushes == 0 {
		t.Fatal("streaming response was not flushed")
	}
	if rec.Body.String() != "data: one\n\ndata: [DONE]\n\n" {
		t.Fatalf("stream body = %q", rec.Body.String())
	}
	body := scrape(t, m)
	if !strings.Contains(body, `go_router_sse_streams_total{listener="inference",route="/v1/chat/completions"} 1`) {
		t.Errorf("stream was not counted:\n%s", body)
	}
	if !strings.Contains(body, `go_router_response_bytes_total{listener="inference",route="/v1/chat/completions"} 25`) {
		t.Errorf("stream bytes were not counted:\n%s", body)
	}
}

func TestMiddlewareRecordsAnAbortedRequest(t *testing.T) {
	m := NewMetrics()
	middleware := &Middleware{Listener: ListenerInference, Metrics: m}
	handler := middleware.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))

	func() {
		defer func() {
			if recovered := recover(); recovered == nil {
				t.Fatal("an abort panic was swallowed")
			}
		}()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	}()

	if !strings.Contains(scrape(t, m), `go_router_requests_total{listener="inference",method="GET",route="/v1/models",status="aborted"} 1`) {
		t.Errorf("aborted request was not counted:\n%s", scrape(t, m))
	}
}

func TestRouteLabelIsBounded(t *testing.T) {
	for _, tc := range []struct {
		listener, path, want string
	}{
		{ListenerInference, "/healthz", "/healthz"},
		{ListenerInference, "/readyz", "/readyz"},
		{ListenerInference, "/v1/models", "/v1/models"},
		{ListenerInference, "/v1/models/gpt-4o", "/v1/models/{model}"},
		{ListenerInference, "/v1/chat/completions", "/v1/chat/completions"},
		{ListenerInference, "/v1/responses", "/v1/responses"},
		{ListenerInference, "/v1/responses/compact", "/v1/responses/compact"},
		{ListenerInference, "/v1/messages", "/v1/messages"},
		{ListenerInference, "/v1/embeddings", "/v1/embeddings"},
		{ListenerInference, "/v1/unknown", routeOther},
		{ListenerInference, "/admin/v1/status", routeOther},
		{ListenerManagement, "/admin/v1/status", "/admin/v1/status"},
		{ListenerManagement, "/admin/v1/config", "/admin/v1/config"},
		{ListenerManagement, "/admin/v1/config/validate", "/admin/v1/config/validate"},
		{ListenerManagement, "/admin/v1/providers", "/admin/v1/providers"},
		{ListenerManagement, "/admin/v1/connections", "/admin/v1/connections"},
		{ListenerManagement, "/admin/v1/connections/conn-1", "/admin/v1/connections/{id}"},
		{ListenerManagement, "/admin/v1/connections/a/b", routeOther},
		{ListenerManagement, "/admin/v1/usage/summary", "/admin/v1/usage/summary"},
		{ListenerManagement, "/admin/v1/bogus", routeOther},
		{ListenerMetrics, "/metrics", "/metrics"},
		{ListenerMetrics, "/debug/pprof", "/debug/pprof"},
		{ListenerMetrics, "/debug/pprof/heap", "/debug/pprof"},
		{ListenerMetrics, "/other", routeOther},
	} {
		if got := RouteLabel(tc.listener, tc.path); got != tc.want {
			t.Errorf("RouteLabel(%q, %q) = %q, want %q", tc.listener, tc.path, got, tc.want)
		}
	}
	if got := MethodLabel("BREW"); got != "other" {
		t.Errorf("MethodLabel(BREW) = %q", got)
	}
	if got := MethodLabel(http.MethodDelete); got != http.MethodDelete {
		t.Errorf("MethodLabel(DELETE) = %q", got)
	}
}

func TestRequestIDAndLoggerContext(t *testing.T) {
	if RequestID(nil) != "" || Logger(nil) != nil {
		t.Fatal("nil context must be safe")
	}
	if got := RequestID(WithRequestID(t.Context(), "abc")); got != "abc" {
		t.Fatalf("RequestID = %q", got)
	}
	logger := slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	if Logger(WithLogger(t.Context(), logger)) != logger {
		t.Fatal("Logger did not round-trip")
	}
	if Logger(WithLogger(t.Context(), nil)) != nil {
		t.Fatal("a nil logger must not be bound")
	}
	id, err := NewRequestID()
	if err != nil || len(id) != 32 {
		t.Fatalf("NewRequestID = %q, %v", id, err)
	}
	other, err := NewRequestID()
	if err != nil || other == id {
		t.Fatalf("identifiers repeated: %q %q", id, other)
	}
}

func TestMiddlewareStripsAnInboundRequestID(t *testing.T) {
	var seen string
	middleware := &Middleware{Listener: ListenerInference, Metrics: NewMetrics()}
	handler := middleware.Wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("X-Request-ID")
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("X-Request-ID", "client-chosen-identifier")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if seen != "" {
		t.Errorf("the handler saw a client identifier: %q", seen)
	}
	if got := rec.Header().Get("X-Request-ID"); got == "client-chosen-identifier" || len(got) != 32 {
		t.Errorf("response identifier = %q", got)
	}
}

func TestMiddlewareReportsAPanicAfterHeadersAsAborted(t *testing.T) {
	m := NewMetrics()
	middleware := &Middleware{Listener: ListenerInference, Metrics: m}
	handler := middleware.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: partial\n\n"))
		panic(http.ErrAbortHandler)
	}))

	func() {
		defer func() {
			if recovered := recover(); recovered == nil {
				t.Fatal("an abort panic was swallowed")
			}
		}()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	}()

	body := scrape(t, m)
	if !strings.Contains(body, `go_router_requests_total{listener="inference",method="POST",route="/v1/chat/completions",status="aborted"} 1`) {
		t.Errorf("a truncated stream was not reported as aborted:\n%s", body)
	}
	if strings.Contains(body, `route="/v1/chat/completions",status="2xx"`) {
		t.Errorf("a truncated stream was counted as a completed status:\n%s", body)
	}
}

func TestMiddlewareFlushBeforeWriteStillDetectsAStream(t *testing.T) {
	m := NewMetrics()
	middleware := &Middleware{Listener: ListenerInference, Metrics: m}
	handler := middleware.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
		_, _ = w.Write([]byte("data: one\n\n"))
	}))
	rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if rec.flushes == 0 {
		t.Fatal("the response was not flushed")
	}
	if !strings.Contains(scrape(t, m), `go_router_sse_streams_total{listener="inference",route="/v1/chat/completions"} 1`) {
		t.Errorf("a flushed stream was not counted:\n%s", scrape(t, m))
	}
}

type hijackRecorder struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	return nil, nil, nil
}

func TestMiddlewareSupportsHijackAndReportsItAsAborted(t *testing.T) {
	m := NewMetrics()
	middleware := &Middleware{Listener: ListenerInference, Metrics: m}
	handler := middleware.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, _, err := w.(http.Hijacker).Hijack(); err != nil {
			t.Errorf("hijack through the wrapper: %v", err)
		}
	}))
	rec := &hijackRecorder{ResponseRecorder: httptest.NewRecorder()}
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if !rec.hijacked {
		t.Fatal("the underlying writer was not hijacked")
	}
	if !strings.Contains(scrape(t, m), `go_router_requests_total{listener="inference",method="GET",route="/v1/models",status="aborted"} 1`) {
		t.Errorf("an upgraded request was not reported as aborted:\n%s", scrape(t, m))
	}
}

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error {
	b.closed = true
	return nil
}

func TestMiddlewareClosesAnUnreadOversizedBody(t *testing.T) {
	middleware := &Middleware{Listener: ListenerInference, Metrics: NewMetrics()}
	body := &trackedBody{Reader: strings.NewReader(strings.Repeat("x", 4096))}
	handler := middleware.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.CopyN(io.Discard, r.Body, 16); err != nil {
			t.Errorf("read: %v", err)
		}
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	req.ContentLength = 4096
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if !body.closed {
		t.Fatal("an oversized body was left for the server to drain")
	}
}

func TestMiddlewareCountsRefusalBytes(t *testing.T) {
	drain := &Drain{}
	drain.Start()
	m := NewMetrics()
	middleware := &Middleware{Listener: ListenerInference, Metrics: m, Drain: drain}
	handler := middleware.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a draining node served a request")
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if !strings.Contains(scrape(t, m), `go_router_response_bytes_total{listener="inference",route="/v1/models"} 9`) {
		t.Errorf("refusal bytes were not counted:\n%s", scrape(t, m))
	}
}
