package main

import (
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/ingress"
	"github.com/codeasier/go-router/internal/observability"
	"github.com/codeasier/go-router/internal/ratelimit"
	"github.com/codeasier/go-router/internal/server"
)

// readinessGate serializes readiness publication against the start of a drain.
// It is held by pointer so copying nodeObservability never copies a lock.
type readinessGate struct{ mu sync.Mutex }

// nodeObservability is the process-wide signal state shared by every listener
// and journal. The zero value disables instrumentation, which keeps a unit test
// that builds one pilot in isolation unchanged.
type nodeObservability struct {
	metrics   *observability.Metrics
	logger    *slog.Logger
	readiness *observability.Readiness
	drain     *observability.Drain
	attempts  *observability.AttemptObserver
	gate      *readinessGate
	ingress   *ingress.Authenticator
	limiter   *ratelimit.Limiter
}

func newNodeObservability(logger *slog.Logger) nodeObservability {
	metrics := observability.NewMetrics()
	return nodeObservability{
		metrics:   metrics,
		logger:    logger,
		readiness: observability.NewReadiness(),
		drain:     &observability.Drain{},
		attempts:  observability.NewAttemptObserver(metrics, logger),
		gate:      &readinessGate{},
	}
}

// lockReadiness returns a release function. A zero nodeObservability has no
// shared state to protect.
func (o nodeObservability) lockReadiness() func() {
	if o.gate == nil {
		return func() {}
	}
	o.gate.mu.Lock()
	return o.gate.mu.Unlock
}

// withIngress returns a copy that authenticates inference requests.
func (o nodeObservability) withIngress(auth *ingress.Authenticator) nodeObservability {
	o.ingress = auth
	return o
}

// withLimiter returns a copy that rate limits inference requests.
func (o nodeObservability) withLimiter(limiter *ratelimit.Limiter) nodeObservability {
	o.limiter = limiter
	return o
}

// listener returns the shared state for one listener. The listener name is not
// configurable: each server constructor knows which listener it builds.
func (o nodeObservability) listener() server.ListenerOptions {
	return server.ListenerOptions{
		Metrics:   o.metrics,
		Logger:    o.logger,
		Readiness: o.readiness,
		Drain:     o.drain,
	}
}

// inference returns the shared state for an inference listener: the signals of
// listener() plus ingress authentication and the request rate limit. The
// management and metrics listeners keep listener(): they authenticate
// separately, or are loopback-only by construction, and must not adopt the
// inference key set or spend the inference request budget.
func (o nodeObservability) inference() server.ListenerOptions {
	opts := o.listener()
	opts.Auth = o.ingress
	opts.Limiter = o.limiter
	return opts
}

func init() {
	// Importing net/http/pprof (through internal/server) registers profiles on
	// http.DefaultServeMux. This binary never serves the default mux, and
	// replacing it here keeps a future nil Handler from exposing process memory
	// on a listener that was never asked for profiles.
	http.DefaultServeMux = http.NewServeMux()
}

// journalOptions attaches the attempt observer to a dispatch journal.
func (o nodeObservability) journalOptions() attemptlog.Options {
	if o.attempts == nil {
		return attemptlog.Options{}
	}
	return attemptlog.Options{Observer: o.attempts}
}

// publishReadiness records the node's readiness. A drain in progress wins: the
// node has stopped accepting work and must not report ready again. The gate
// makes that decision atomic with the start of a drain, so a reload that races
// a shutdown cannot report ready afterwards.
func (o nodeObservability) publishReadiness(ready bool, reason string) {
	defer o.lockReadiness()()
	if o.drain != nil && o.drain.Draining() {
		return
	}
	if o.readiness != nil {
		o.readiness.Set(ready, reason)
	}
	if o.metrics != nil {
		o.metrics.SetReady(ready)
	}
}

// beginDrain withdraws readiness, then gates new requests and publishes the
// draining state. Readiness is withdrawn first and published before the drain
// gauge, so any scrape that observes a drain also observes an unready node.
func (o nodeObservability) beginDrain() {
	defer o.lockReadiness()()
	if o.readiness != nil {
		o.readiness.Set(false, "draining")
	}
	if o.drain != nil {
		o.drain.Start()
	}
	if o.metrics != nil {
		o.metrics.SetReady(false)
		o.metrics.SetDraining(true)
	}
}

// observeDrain records a completed drain.
func (o nodeObservability) observeDrain(duration time.Duration, forced bool) {
	if o.metrics != nil {
		o.metrics.ObserveDrain(duration, forced)
	}
	if o.logger != nil {
		o.logger.Info("drained", "duration_ms", duration.Milliseconds(), "forced", forced)
	}
}

// listenPort extracts the port of a listen address for conflict checks.
func listenPort(addr string) (uint16, bool) {
	if ap, err := netip.ParseAddrPort(addr); err == nil {
		return ap.Port(), true
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, false
	}
	parsed, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return 0, false
	}
	return uint16(parsed), true
}
