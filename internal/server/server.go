package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/codeasier/go-router/internal/observability"
	"github.com/codeasier/go-router/internal/version"
)

// Server owns the HTTP listener and the initial data-plane routes.
type Server struct {
	httpServer *http.Server
}

// New builds a server listening on addr.
func New(addr string) *Server {
	return newDefault(addr, ListenerOptions{})
}

// NewWithOptions is New with shared observability state. Without a published
// readiness source this listener stays unready: it advertises no provider.
func NewWithOptions(addr string, opts ListenerOptions) *Server {
	return newDefault(addr, opts)
}

func newDefault(addr string, opts ListenerOptions) *Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /readyz", readinessHandler(opts.Readiness))
	mux.HandleFunc("GET /v1/models", handleModels)

	return &Server{
		httpServer: &http.Server{
			Addr:    addr,
			Handler: opts.wrap(observability.ListenerInference, opts.authenticated(opts.limited(mux))),
			// A slow header set is refused before a handler runs, and the whole
			// request read is bounded exactly as on the local inference
			// listeners. Idle connections are reaped.
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       10 * time.Second,
			IdleTimeout:       30 * time.Second,
			MaxHeaderBytes:    16 << 10,
			// No WriteTimeout on purpose: a streamed completion may legitimately
			// outlive any fixed deadline, and cutting it off would truncate a
			// response the node has already committed to. The drain deadline and
			// the per-attempt context deadlines bound the work instead.
		},
	}
}

// Handler exposes the router for tests and embedding.
func (s *Server) Handler() http.Handler {
	return s.httpServer.Handler
}

// ListenAndServe blocks until the server stops.
func (s *Server) ListenAndServe() error {
	return s.httpServer.ListenAndServe()
}

// Shutdown drains in-flight requests until ctx expires.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpServer.Shutdown(ctx)
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": version.Version,
	})
}

func handleModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   []any{},
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
