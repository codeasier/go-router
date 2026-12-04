package observability

import (
	"strings"
	"sync/atomic"
)

const (
	reasonUninitialized = "readiness not initialized"
	reasonUnspecified   = "unspecified"
	maxReasonLength     = 96
)

type readinessState struct {
	ready  bool
	reason string
}

// Readiness is the node's published readiness, separate from process liveness.
// It is set from configuration evidence and from drain state; it never reports a
// process that is merely running as ready to serve inference.
type Readiness struct {
	state atomic.Pointer[readinessState]
}

// NewReadiness returns a readiness that starts unready. A caller must publish
// positive evidence before the node reports ready.
func NewReadiness() *Readiness {
	r := &Readiness{}
	r.state.Store(&readinessState{ready: false, reason: reasonUninitialized})
	return r
}

// Set publishes readiness with a bounded, non-secret reason. A reason is only
// ever an internal constant: sanitize it anyway so a future caller cannot leak
// free text into a header, log or metric.
func (r *Readiness) Set(ready bool, reason string) {
	if r == nil {
		return
	}
	if reason == "" {
		reason = reasonUnspecified
	}
	r.state.Store(&readinessState{ready: ready, reason: sanitizeReason(reason)})
}

// State returns the current readiness and reason. A nil Readiness is unready.
func (r *Readiness) State() (bool, string) {
	if r == nil {
		return false, reasonUninitialized
	}
	state := r.state.Load()
	if state == nil {
		return false, reasonUninitialized
	}
	return state.ready, state.reason
}

func sanitizeReason(reason string) string {
	var b strings.Builder
	for _, r := range reason {
		if r < 0x20 || r > 0x7e {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= maxReasonLength {
			break
		}
	}
	trimmed := strings.TrimSpace(b.String())
	if trimmed == "" {
		return reasonUnspecified
	}
	return trimmed
}

// Drain records that the node stopped accepting new work. It never cancels or
// truncates an in-flight response; it only gates requests that start later.
type Drain struct {
	draining atomic.Bool
}

// Start marks the drain as begun and reports whether this call started it.
func (d *Drain) Start() bool {
	if d == nil {
		return false
	}
	return d.draining.CompareAndSwap(false, true)
}

// Draining reports whether the drain has begun.
func (d *Drain) Draining() bool {
	if d == nil {
		return false
	}
	return d.draining.Load()
}
