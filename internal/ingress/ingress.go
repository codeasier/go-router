// Package ingress authenticates callers of the inference plane.
//
// An operator configures a bounded set of service API keys; a request is
// served only when it presents one of them as `Authorization: Bearer <key>`.
// Keys are kept as SHA-256 digests and every digest is compared for every
// request, so neither the stored state nor the comparison order reveals which
// key matched. No key ever reaches a log, a metric, a response body or an error
// string.
//
// Two deliberate limits:
//
//   - Liveness and readiness probes (`/healthz`, `/readyz`) are exempt, so a
//     supervisor or load balancer can probe a node before it holds a key. They
//     expose no request content and no model.
//   - A nil Authenticator disables authentication entirely. That is the
//     existing behaviour: an inference listener without keys must stay on
//     loopback, because loopback and Host checks are not authentication.
//
// The middleware is meant to run *inside* request instrumentation, so a refusal
// still receives a request identifier, is counted in metrics and appears in the
// access log, and so a drain refuses work before any key is examined.
package ingress

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/codeasier/go-router/internal/observability"
)

// MaxKeys bounds the recognized key set so a misconfigured environment cannot
// turn one request into an unbounded comparison loop.
const MaxKeys = 64

// MinKeyLength and MaxKeyLength bound one service key. Short keys are refused
// because they are guessable; the upper bound matches the header limit.
const (
	MinKeyLength = 32
	MaxKeyLength = 256
)

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// ErrNoKeys reports an empty key set. Authentication without a key is not a
// weaker mode, it is no mode at all.
var ErrNoKeys = errors.New("ingress authentication requires at least one service key")

// ErrInvalidKey reports a malformed key without echoing it.
var ErrInvalidKey = errors.New("invalid ingress service key")

// probeRoutes are exempt from authentication: a supervisor must be able to
// observe a node without holding a credential.
var probeRoutes = map[string]bool{"/healthz": true, "/readyz": true}

// Authenticator holds the digests of the configured service keys.
type Authenticator struct {
	digests [][sha256.Size]byte
}

// New validates and retains a key set. Keys must be distinct, well formed and
// bounded; only their digests are kept.
func New(keys []string) (*Authenticator, error) {
	if len(keys) == 0 {
		return nil, ErrNoKeys
	}
	if len(keys) > MaxKeys {
		return nil, errors.New("too many ingress service keys")
	}
	a := &Authenticator{digests: make([][sha256.Size]byte, 0, len(keys))}
	for _, key := range keys {
		if len(key) < MinKeyLength || len(key) > MaxKeyLength || !keyPattern.MatchString(key) {
			return nil, ErrInvalidKey
		}
		digest := sha256.Sum256([]byte(key))
		for _, existing := range a.digests {
			if subtle.ConstantTimeCompare(existing[:], digest[:]) == 1 {
				return nil, errors.New("ingress service keys must be distinct")
			}
		}
		a.digests = append(a.digests, digest)
	}
	return a, nil
}

// Len reports how many keys are configured.
func (a *Authenticator) Len() int {
	if a == nil {
		return 0
	}
	return len(a.digests)
}

// String keeps the key set out of any formatted output.
func (a *Authenticator) String() string { return "ingress authenticator (redacted)" }

// GoString keeps the key set out of %#v output.
func (a *Authenticator) GoString() string { return a.String() }

// Wrap authenticates every request except the probe routes and passes an
// authorized request to next. A nil Authenticator returns next unchanged.
func (a *Authenticator) Wrap(next http.Handler) http.Handler {
	if a == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probeRoutes[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		if !a.authorized(r) {
			refuse(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authorized compares the presented bearer against every configured key, so
// the answer does not depend on which key matched first.
func (a *Authenticator) authorized(r *http.Request) bool {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(token) == 0 || len(token) > MaxKeyLength {
		return false
	}
	presented := sha256.Sum256([]byte(token))
	matched := 0
	for i := range a.digests {
		matched |= subtle.ConstantTimeCompare(presented[:], a.digests[i][:])
	}
	return matched == 1
}

// refuse answers with a fixed envelope. It never echoes the presented value,
// the path or any configured key, and it carries the request identifier when
// instrumentation has already allocated one.
func refuse(w http.ResponseWriter, r *http.Request) {
	envelope := map[string]any{"message": "unauthorized"}
	if id := observability.RequestID(r.Context()); id != "" {
		envelope["request_id"] = id
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("WWW-Authenticate", "Bearer")
	// A rejected request with a body is closed rather than drained, so a large
	// upload cannot hold the listener open.
	if r.ProtoMajor == 1 && r.ContentLength != 0 {
		w.Header().Set("Connection", "close")
	}
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": envelope})
}
