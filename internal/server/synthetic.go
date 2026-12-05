package server

import (
	"errors"
	"net/http"
	"net/netip"
	"time"

	"github.com/codeasier/go-router/internal/observability"
)

// NewLocalSynthetic is a separate, explicitly enabled listener mode. It
// cannot inherit the ordinary listener's public default or accept browser
// requests from an unrelated origin. It never mounts management endpoints.
func NewLocalSynthetic(addr string, routes http.Handler) (*Server, error) {
	return newLocalInference(addr, routes, 15*time.Second, ListenerOptions{})
}

// NewLocalProvider mounts a loopback-only provider pilot, with a write
// deadline longer than its bounded upstream attempt.
func NewLocalProvider(addr string, routes http.Handler) (*Server, error) {
	return newLocalInference(addr, routes, 40*time.Second, ListenerOptions{})
}

// NewLocalSyntheticWithOptions is NewLocalSynthetic with shared observability
// state: request identifiers, metrics, an access log, published readiness and
// the drain gate.
func NewLocalSyntheticWithOptions(addr string, routes http.Handler, opts ListenerOptions) (*Server, error) {
	return newLocalInference(addr, routes, 15*time.Second, opts)
}

// NewLocalProviderWithOptions is NewLocalProvider with shared observability
// state.
func NewLocalProviderWithOptions(addr string, routes http.Handler, opts ListenerOptions) (*Server, error) {
	return newLocalInference(addr, routes, 40*time.Second, opts)
}

func newLocalInference(addr string, routes http.Handler, writeTimeout time.Duration, opts ListenerOptions) (*Server, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || !ap.Addr().IsLoopback() || ap.Addr().Zone() != "" || ap.Port() == 0 || routes == nil {
		return nil, errors.New("local inference requires a numeric loopback inference address and nonzero port")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	if opts.Readiness != nil {
		// Readiness is the node's published state, not the inner handler's
		// assumption: a mode that cannot prove routable provider configuration
		// must not answer 200 here.
		mux.HandleFunc("GET /readyz", readinessHandler(opts.Readiness))
	}
	mux.Handle("/", routes)
	// The Host and Origin check runs first: it is a locality check, not
	// authentication, and it must not turn a foreign request into an
	// authentication challenge. Ingress authentication then applies to every
	// route except the probes, and the request rate limit applies after it, so
	// an unauthenticated request cannot spend an authenticated caller's tokens.
	guarded := opts.authenticated(opts.limited(mux))
	guard := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr || len(r.Header.Values("Origin")) != 0 {
			http.Error(w, "invalid local request", http.StatusForbidden)
			return
		}
		guarded.ServeHTTP(w, r)
	})
	return &Server{httpServer: &http.Server{
		Addr: addr, Handler: opts.wrap(observability.ListenerInference, guard),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: writeTimeout, IdleTimeout: 30 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}}, nil
}
