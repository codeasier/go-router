package main

import (
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/observability"
	"github.com/codeasier/go-router/internal/server"
)

// nodeObservability is the process-wide signal state shared by every listener
// and journal. The zero value disables instrumentation, which keeps a unit test
// that builds one pilot in isolation unchanged.
type nodeObservability struct {
	metrics   *observability.Metrics
	logger    *slog.Logger
	readiness *observability.Readiness
	drain     *observability.Drain
	attempts  *observability.AttemptObserver
}

func newNodeObservability(logger *slog.Logger) nodeObservability {
	metrics := observability.NewMetrics()
	return nodeObservability{
		metrics:   metrics,
		logger:    logger,
		readiness: observability.NewReadiness(),
		drain:     &observability.Drain{},
		attempts:  observability.NewAttemptObserver(metrics, logger),
	}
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
// node has stopped accepting work and must not report ready again.
func (o nodeObservability) publishReadiness(ready bool, reason string) {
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

// beginDrain gates new requests and publishes the draining state.
func (o nodeObservability) beginDrain() {
	if o.drain != nil {
		o.drain.Start()
	}
	if o.readiness != nil {
		o.readiness.Set(false, "draining")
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
