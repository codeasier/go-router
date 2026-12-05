package server

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"net/netip"
	"strconv"
	"time"

	"github.com/codeasier/go-router/internal/ingress"
	"github.com/codeasier/go-router/internal/observability"
	"github.com/codeasier/go-router/internal/ratelimit"
)

// maxProfileSeconds bounds a CPU profile. The metrics listener is loopback-only
// and unauthenticated, so it must not let a local caller pin a core for minutes.
const maxProfileSeconds = 120

// ListenerOptions carries the shared observability state for one listener. Every
// field is optional: a listener built without it keeps its previous behaviour
// and gains no routes. The listener name is not configurable: each constructor
// knows which listener it builds.
type ListenerOptions struct {
	// Metrics receives request, byte, latency and stream signals.
	Metrics *observability.Metrics
	// Logger receives one structured access log line per request.
	Logger *slog.Logger
	// Readiness answers /readyz and the management status readiness field.
	Readiness *observability.Readiness
	// Drain refuses requests that start after a drain began. In-flight
	// responses are never touched.
	Drain *observability.Drain
	// Auth authenticates callers of an inference listener. It is applied
	// inside instrumentation and outside the route mux, so a refusal is still
	// counted, logged and identified, and a drain still wins over it. A nil
	// value leaves the listener unauthenticated.
	Auth *ingress.Authenticator
	// Limiter bounds the request rate of an inference listener. It is applied
	// inside instrumentation, after authentication and outside the route mux,
	// so a refusal is counted, logged and identified, an unauthenticated
	// request cannot spend an authenticated caller's tokens, and no handler
	// state changes. A nil value leaves the listener unlimited.
	Limiter *ratelimit.Limiter
}

// authenticated applies ingress authentication to an inference handler. It sits
// inside instrumentation, so a refused request already has a request
// identifier, and outside the route mux, so it never reaches handler state.
func (o ListenerOptions) authenticated(handler http.Handler) http.Handler {
	if o.Auth == nil {
		return handler
	}
	return o.Auth.Wrap(handler)
}

// limited applies the request rate limit to an inference handler. It sits
// inside instrumentation and after authentication, so an unauthenticated
// request never reaches the bucket, and outside the route mux, so a refused
// request never reaches handler state.
func (o ListenerOptions) limited(handler http.Handler) http.Handler {
	if o.Limiter == nil {
		return handler
	}
	return o.Limiter.Wrap(handler, isProbeRoute)
}

// isProbeRoute reports whether a path is a liveness or readiness probe. Probes
// stay observable while a node sheds load or drains, so they are exempt from
// both ingress authentication and the request rate limit.
func isProbeRoute(path string) bool { return path == "/healthz" || path == "/readyz" }

// wrap instruments handler for the named listener. Request identifiers, the
// drain gate, metrics and the access log all apply outside the handler, so a
// refused request is still observable and never reaches handler state. A zero
// value instruments nothing at all: a listener built without any signal keeps
// its previous behaviour exactly, including its own identifier handling.
func (o ListenerOptions) wrap(listener string, handler http.Handler) http.Handler {
	if o.Metrics == nil && o.Logger == nil && o.Drain == nil {
		return handler
	}
	middleware := &observability.Middleware{
		Listener: listener,
		Metrics:  o.Metrics,
		Logger:   o.Logger,
		Drain:    o.Drain,
	}
	return middleware.Wrap(handler)
}

// readinessHandler answers readiness, never liveness. The body shape is exactly
// {"ready":bool} so existing probes keep parsing it; the reason travels in a
// header and in metrics and logs, never in the body.
func readinessHandler(readiness *observability.Readiness) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		ready, reason := readiness.State()
		status := http.StatusOK
		if !ready {
			status = http.StatusServiceUnavailable
			w.Header().Set("X-Go-Router-Readiness-Reason", reason)
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, status, map[string]bool{"ready": ready})
	}
}

// MetricsOptions configures the optional loopback metrics listener. It serves
// the Prometheus exposition and, only when asked, pprof. It never mounts
// inference or management routes.
type MetricsOptions struct {
	// Addr is a numeric loopback address with a nonzero port.
	Addr string
	// Metrics is the registry to expose.
	Metrics *observability.Metrics
	// Pprof mounts /debug/pprof. It is disabled by default.
	Pprof bool
}

// ValidateMetricsOptions reports whether opts describe a usable metrics
// listener. It binds nothing, so a caller can refuse a bad configuration before
// opening any other resource.
func ValidateMetricsOptions(opts MetricsOptions) error {
	ap, err := netip.ParseAddrPort(opts.Addr)
	if err != nil || !ap.Addr().IsLoopback() || ap.Addr().Zone() != "" || ap.Port() == 0 {
		return errors.New("metrics address must be a numeric loopback address with a nonzero port")
	}
	if opts.Metrics == nil {
		return errors.New("metrics listener requires a registry")
	}
	return nil
}

// NewMetricsListener builds the metrics listener. Nothing else is mounted: a
// path this listener was not asked for stays a plain 404. The listener is
// instrumented for metrics only: it keeps no access log, no readiness and no
// drain gate, so a scrape stays available while the node drains.
func NewMetricsListener(opts MetricsOptions) (*Server, error) {
	if err := ValidateMetricsOptions(opts); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", opts.Metrics.Handler())
	if opts.Pprof {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", boundedProfile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
	})
	return &Server{httpServer: &http.Server{
		Addr:    opts.Addr,
		Handler: ListenerOptions{Metrics: opts.Metrics}.wrap(observability.ListenerMetrics, mux),
		// A CPU profile runs for its requested duration; do not cut it short.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}}, nil
}

// boundedProfile refuses an unbounded CPU profile window.
func boundedProfile(w http.ResponseWriter, r *http.Request) {
	if raw := r.URL.Query().Get("seconds"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 1 || seconds > maxProfileSeconds {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "profile seconds must be between 1 and 120", http.StatusBadRequest)
			return
		}
	}
	pprof.Profile(w, r)
}
