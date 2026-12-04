package observability

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
)

type contextKey int

const (
	requestIDKey contextKey = iota
	loggerKey
)

// NewRequestID allocates a locally generated request identifier. Identifiers are
// never taken from a client header: an inbound value could collide, correlate
// unrelated traffic or carry injected text into logs.
func NewRequestID() (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(nonce[:]), nil
}

// WithRequestID binds a request identifier to ctx.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}

// RequestID returns the identifier bound to ctx, or "" when there is none.
func RequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

// WithLogger binds a request-scoped logger to ctx.
func WithLogger(ctx context.Context, logger *slog.Logger) context.Context {
	if logger == nil {
		return ctx
	}
	return context.WithValue(ctx, loggerKey, logger)
}

// Logger returns the request-scoped logger bound to ctx, or nil.
func Logger(ctx context.Context) *slog.Logger {
	if ctx == nil {
		return nil
	}
	logger, _ := ctx.Value(loggerKey).(*slog.Logger)
	return logger
}

// Listener names used as the listener label.
const (
	ListenerInference  = "inference"
	ListenerManagement = "management"
	ListenerMetrics    = "metrics"
)

const routeOther = "other"

var inferenceRoutes = map[string]string{
	"/healthz":              "/healthz",
	"/readyz":               "/readyz",
	"/v1/models":            "/v1/models",
	"/v1/chat/completions":  "/v1/chat/completions",
	"/v1/responses":         "/v1/responses",
	"/v1/responses/compact": "/v1/responses/compact",
	"/v1/messages":          "/v1/messages",
	"/v1/embeddings":        "/v1/embeddings",
}

var managementRoutes = map[string]string{
	"/admin/v1/status":          "/admin/v1/status",
	"/admin/v1/config":          "/admin/v1/config",
	"/admin/v1/config/validate": "/admin/v1/config/validate",
	"/admin/v1/providers":       "/admin/v1/providers",
	"/admin/v1/connections":     "/admin/v1/connections",
	"/admin/v1/usage/summary":   "/admin/v1/usage/summary",
}

// RouteLabel maps an escaped request path to a bounded route template. Unknown
// paths collapse to "other", so an identifier in a path can never become a label.
func RouteLabel(listener, escapedPath string) string {
	switch listener {
	case ListenerInference:
		if route, ok := inferenceRoutes[escapedPath]; ok {
			return route
		}
		if strings.HasPrefix(escapedPath, "/v1/models/") {
			return "/v1/models/{model}"
		}
	case ListenerManagement:
		if route, ok := managementRoutes[escapedPath]; ok {
			return route
		}
		if rest, ok := strings.CutPrefix(escapedPath, "/admin/v1/connections/"); ok && rest != "" && !strings.Contains(rest, "/") {
			return "/admin/v1/connections/{id}"
		}
	case ListenerMetrics:
		switch {
		case escapedPath == "/metrics":
			return "/metrics"
		case escapedPath == "/debug/pprof" || strings.HasPrefix(escapedPath, "/debug/pprof/"):
			return "/debug/pprof"
		}
	}
	return routeOther
}

// MethodLabel maps an HTTP method to a bounded label value.
func MethodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	default:
		return "other"
	}
}

// drainExemptRoutes keep answering while the node drains, so an orchestrator can
// observe liveness, readiness and node status instead of a connection error.
var drainExemptRoutes = map[string]bool{
	"/healthz":         true,
	"/readyz":          true,
	"/admin/v1/status": true,
}

// Middleware instruments one listener. A nil Metrics or Logger disables that
// half; the request identifier and the drain gate still apply.
type Middleware struct {
	Listener string
	Metrics  *Metrics
	Logger   *slog.Logger
	Drain    *Drain
}

// Wrap returns next instrumented for this listener.
func (m *Middleware) Wrap(next http.Handler) http.Handler {
	if next == nil {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		path := r.URL.EscapedPath()
		route := RouteLabel(m.Listener, path)
		method := MethodLabel(r.Method)
		recorder := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
		if m.Drain != nil && m.Drain.Draining() && !drainExemptRoutes[path] {
			// A request that starts after the drain began is refused cleanly
			// instead of racing a closing listener. In-flight responses are
			// never touched.
			recorder.Header().Set("Connection", "close")
			recorder.Header().Set("Cache-Control", "no-store")
			http.Error(recorder, "draining", http.StatusServiceUnavailable)
			m.observe(method, route, recorder.status, 0, recorder.written, time.Since(start), false, "")
			return
		}
		id, err := NewRequestID()
		if err != nil {
			http.Error(recorder, "could not allocate request ID", http.StatusServiceUnavailable)
			m.observe(method, route, recorder.status, 0, recorder.written, time.Since(start), false, "")
			return
		}
		recorder.Header().Set("X-Request-ID", id)
		request := r.Clone(WithRequestID(r.Context(), id))
		// A client-chosen identifier must never reach a handler, a log or an
		// upstream header copy.
		request.Header.Del("X-Request-ID")
		if m.Logger != nil {
			request = request.WithContext(WithLogger(request.Context(), m.Logger.With("request_id", id, "listener", m.Listener)))
		}
		var body *countingBody
		if request.Body != nil {
			body = &countingBody{ReadCloser: request.Body, expected: request.ContentLength}
			request.Body = body
		}
		if m.Metrics != nil {
			m.Metrics.TrackInFlight(m.Listener, 1)
			defer m.Metrics.TrackInFlight(m.Listener, -1)
		}
		defer func() {
			var read int64
			if body != nil {
				read = body.read
				if recorder.status == http.StatusRequestEntityTooLarge && !body.consumed() {
					// net/http's early-close signal for an oversized body cannot
					// pass through this wrapper, so close the body here instead of
					// letting the server drain the rest of the upload slowly.
					_ = body.Close()
				}
			}
			status := recorder.status
			if recorder.hijacked {
				status = 0
			}
			if recovered := recover(); recovered != nil {
				// An abort after a partial response is not a completed status:
				// the client saw a truncated body.
				m.observe(method, route, 0, read, recorder.written, time.Since(start), recorder.stream, id)
				panic(recovered)
			}
			m.observe(method, route, status, read, recorder.written, time.Since(start), recorder.stream, id)
		}()
		next.ServeHTTP(recorder, request)
	})
}

func (m *Middleware) observe(method, route string, status int, requestBytes, responseBytes int64, duration time.Duration, stream bool, requestID string) {
	if m.Metrics != nil {
		m.Metrics.ObserveRequest(m.Listener, method, route, status, requestBytes, responseBytes, duration, stream)
	}
	if m.Logger == nil {
		return
	}
	attrs := []any{
		"listener", m.Listener,
		"method", method,
		"route", route,
		"status", status,
		"request_bytes", requestBytes,
		"response_bytes", responseBytes,
		"duration_ms", duration.Milliseconds(),
		"stream", stream,
	}
	if requestID != "" {
		attrs = append(attrs, "request_id", requestID)
	}
	// Only bounded enumerations and counters: never a path, query, header or body.
	m.Logger.Info("http request", attrs...)
}

var errNotHijackable = errors.New("response writer does not support hijacking")

// responseRecorder counts response bytes and observes the status and streaming
// media type without buffering or altering the response. Unwrap keeps
// http.ResponseController (flush, write deadlines, hijack) working through the
// wrapper, and Hijack keeps a direct type assertion working.
type responseRecorder struct {
	http.ResponseWriter
	status      int
	written     int64
	wroteHeader bool
	stream      bool
	hijacked    bool
}

func (w *responseRecorder) WriteHeader(status int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.status = status
		w.stream = w.stream || isEventStream(w.Header().Get("Content-Type"))
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseRecorder) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	return n, err
}

func (w *responseRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseRecorder) Flush() {
	if !w.wroteHeader {
		// Flushing sends the header, so the status and media type are decided
		// here rather than by a later Write.
		w.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Hijack upgrades the connection. The recorder cannot observe an upgraded
// exchange, so the request is reported as aborted rather than as a status.
func (w *responseRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errNotHijackable
	}
	w.hijacked = true
	return hijacker.Hijack()
}

func isEventStream(contentType string) bool {
	media, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(media), "text/event-stream")
}

type countingBody struct {
	io.ReadCloser
	read     int64
	expected int64
	eof      bool
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read += int64(n)
	if err == io.EOF {
		b.eof = true
	}
	return n, err
}

// consumed reports whether the handler read the whole body.
func (b *countingBody) consumed() bool {
	return b.eof || (b.expected >= 0 && b.read >= b.expected)
}
