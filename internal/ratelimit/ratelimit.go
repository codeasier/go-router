// Package ratelimit bounds the request rate of one inference listener.
//
// A Limiter is a token bucket over the monotonic clock: a request may proceed
// when a whole token is available, tokens refill at the configured rate and
// never exceed the burst capacity. It is deliberately coarse — one bucket per
// listener, not per key, per client or per route — because its job is to keep a
// caller from making the node do unbounded work, not to meter or bill anyone.
//
// Two deliberate limits:
//
//   - Liveness and readiness probes are exempt, so a supervisor or load
//     balancer can still observe a node that is shedding load. They expose no
//     request content, no model and no upstream.
//   - A nil Limiter disables limiting entirely. That is the existing
//     behaviour: a listener without a configured rate serves every request.
//
// The middleware is meant to run *inside* request instrumentation and *outside*
// the route mux, so a refused request still receives a request identifier, is
// counted in metrics and appears in the access log, and so it never reaches
// handler state. It runs after ingress authentication, so an unauthenticated
// request cannot spend the tokens of an authenticated caller.
package ratelimit

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/codeasier/go-router/internal/apierr"
)

// MaxRate and MaxBurst bound a configuration, so a typo cannot ask for an
// absurd refill or an unbounded bucket.
const (
	MaxRate  = 100000.0
	MaxBurst = 100000
)

// ErrInvalidRate and ErrInvalidBurst report a malformed configuration without
// echoing it.
var (
	ErrInvalidRate  = errors.New("ingress rate limit must be greater than zero and at most 100000 requests per second")
	ErrInvalidBurst = errors.New("ingress rate burst must be between 1 and 100000 requests")
)

// Limiter is one token bucket. It is safe for concurrent use.
type Limiter struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

// New validates a rate in requests per second and a burst capacity in
// requests. The bucket starts full: a configured burst is an allowance, not a
// warm-up penalty.
func New(rate float64, burst int) (*Limiter, error) {
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 || rate > MaxRate {
		return nil, ErrInvalidRate
	}
	if burst < 1 || burst > MaxBurst {
		return nil, ErrInvalidBurst
	}
	l := &Limiter{rate: rate, burst: float64(burst), tokens: float64(burst), now: time.Now}
	l.last = l.now()
	return l, nil
}

// Allow reports whether one request may proceed now. When it may not, it also
// returns how long until one whole token is available again. A refusal rounds
// that up to whole seconds for Retry-After, and never below one.
func (l *Limiter) Allow() (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if elapsed := now.Sub(l.last); elapsed > 0 {
		l.tokens = math.Min(l.burst, l.tokens+elapsed.Seconds()*l.rate)
		l.last = now
	}
	if l.tokens >= 1 {
		l.tokens--
		return true, 0
	}
	return false, time.Duration((1 - l.tokens) / l.rate * float64(time.Second))
}

// Wrap limits next. A refused request never reaches next, so no handler state
// changes and no upstream is contacted. A route for which exempt reports true
// always passes; a nil Limiter returns next unchanged.
func (l *Limiter) Wrap(next http.Handler, exempt func(path string) bool) http.Handler {
	if l == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if exempt != nil && exempt(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if allowed, wait := l.Allow(); !allowed {
			refuse(w, r, wait)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// refuse answers with a fixed envelope. It never echoes the path, a header or
// a body, and it carries the request identifier when instrumentation has
// already allocated one.
func refuse(w http.ResponseWriter, r *http.Request, wait time.Duration) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(wait)))
	// A refused request with a body is closed rather than drained, so a large
	// upload cannot hold the listener open.
	if r.ProtoMajor == 1 && r.ContentLength != 0 {
		w.Header().Set("Connection", "close")
	}
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write(apierr.Object(r.Context(), apierr.Pair("message", "rate limit exceeded")))
}

func retryAfterSeconds(wait time.Duration) int {
	seconds := int(math.Ceil(wait.Seconds()))
	if seconds < 1 {
		return 1
	}
	return seconds
}
