// Package codexflight executes a single, already-selected native Responses
// attempt. It has no default transport, public handler, login, or fallback.
package codexflight

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/codexwire"
	"github.com/codeasier/go-router/internal/oauthconnection"
)

var (
	ErrBinding  = errors.New("invalid Codex Responses binding")
	ErrSink     = errors.New("Codex Responses stream sink unavailable")
	ErrUnknown  = errors.New("Codex Responses dispatch outcome unknown; do not resend")
	ErrUpstream = errors.New("Codex Responses upstream response unavailable")
)

const maxDuration = 5 * time.Minute
const maxWireRequest = 2 << 20
const maxWireResponse = 32 << 20 // also enforced on actual bytes by codexwire.Read

// Send is a trusted, injected one-shot Responses operation. Its implementation
// must bind only to the authorized origin for key, never redirect, retry or
// fall back; honor ctx before/during I/O and return an interruptible body.
// Lite, Body and SessionID are the prepared wire values. No inbound headers,
// caller URL, external account selection or client OAuth implementation here.
type Send func(ctx context.Context, key oauthconnection.Key, token oauthconnection.Secret, request codexwire.Request) (*http.Response, error)

type Bridge struct {
	key     oauthconnection.Key
	scopeID string
	model   codexwire.Model
	manager *oauthconnection.Manager
	journal *attemptlog.Journal
	send    Send
	timeout time.Duration
}

// New binds a single model and connection; instantiate separate bridges for
// codex and codex-backup. Keys/catalog metadata come from the trusted router,
// not the body. Supply the same durable journal to all bridges in an instance.
func New(key oauthconnection.Key, model codexwire.Model, manager *oauthconnection.Manager, journal *attemptlog.Journal, send Send, timeout time.Duration) (*Bridge, error) {
	if (key.Provider != "codex" && key.Provider != "codex-backup") || !attemptlog.ValidRouteIDs(key.Provider, key.Account, key.Connection) ||
		strings.ContainsAny(key.Account+key.Connection, "/") || !attemptlog.ValidRouteIDs(key.Provider, model.Upstream, key.Connection) ||
		len(model.DefaultInstructions) > 1<<20 || manager == nil || journal == nil || send == nil || timeout <= 0 || timeout > maxDuration {
		return nil, ErrBinding
	}
	// Connection labels can be reused by another account or lane. Use an
	// unambiguous nonsecret namespace for both the cache and the journal.
	tuple, _ := json.Marshal([4]string{"codexflight:v1", key.Provider, key.Account, key.Connection})
	sum := sha256.Sum256(tuple)
	return &Bridge{key: key, scopeID: "cx_" + hex.EncodeToString(sum[:]), model: model, manager: manager, journal: journal, send: send, timeout: timeout}, nil
}

// Dispatch requires a stable locally allocated attempt ID (never an inbound
// header). Reusing the ID, including after process recovery, cannot call Send
// again. A fresh ID is not permission to retry an ambiguous request. A valid
// terminal event yields the same aggregate for either client mode; only a
// streaming request delivers events to emit. The sink must honor ctx.
// A recorded intent is not proof of remote acceptance, failure, or billing.
func (b *Bridge) Dispatch(ctx context.Context, attemptID, sessionHint string, raw []byte, emit func(context.Context, codexwire.Event) error) (codexwire.Result, error) {
	var zero codexwire.Result
	if b == nil || b.manager == nil || ctx == nil {
		return zero, ErrBinding
	}
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	prepared, err := codexwire.Prepare(raw, codexwire.Scope{Provider: b.key.Provider, Connection: b.scopeID, SessionHint: sessionHint}, b.model)
	if err != nil {
		return zero, err
	}
	if len(prepared.Body) > maxWireRequest {
		return zero, codexwire.ErrShape
	}
	var sink func(codexwire.Event) error
	if prepared.ClientStreams {
		if emit == nil {
			return zero, ErrSink
		}
		sink = func(e codexwire.Event) error {
			if emit(ctx, e) != nil {
				return ErrSink
			}
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	// First external effect is the durable inference fence. Even a missing
	// token may leave an intent; it cannot be interpreted as safe to replay.
	err = b.journal.RecordIntent(attemptlog.Intent{RequestID: attemptID, AttemptID: attemptID, Provider: b.key.Provider, Model: b.model.Upstream, ConnectionID: b.scopeID, Operation: "responses", BodyDigest: sha256.Sum256(prepared.Body)})
	if err != nil {
		return zero, err
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	token, err := b.manager.Access(ctx, b.key)
	if err != nil {
		return zero, err
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	resp, err := b.send(ctx, b.key, token, prepared)
	if err != nil || resp == nil || resp.Body == nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return zero, unknown(ctx, ErrUpstream)
	}
	if !validResponse(resp) {
		_ = resp.Body.Close()
		return zero, unknown(ctx, ErrUpstream)
	}
	result, err := codexwire.Read(ctx, resp.Body, sink) // takes ownership even on cancellation
	if err != nil {
		// An arbitrary body Read error or sink error may contain credentials.
		// Pass only fixed local classifications across this boundary.
		for _, safe := range []error{codexwire.ErrIncomplete, codexwire.ErrProvider, codexwire.ErrResponse, ErrSink} {
			if errors.Is(err, safe) {
				return zero, unknown(ctx, safe)
			}
		}
		return zero, unknown(ctx, ErrUpstream)
	}
	return result, nil
}

func unknown(ctx context.Context, cause error) error {
	return errors.Join(ErrUnknown, cause, ctx.Err())
}

func validResponse(r *http.Response) bool {
	if r.StatusCode != http.StatusOK || r.Uncompressed || r.ContentLength > maxWireResponse {
		return false
	}
	types := r.Header.Values("Content-Type")
	if len(types) != 1 {
		return false
	}
	med, params, err := mime.ParseMediaType(types[0])
	if err != nil || med != "text/event-stream" || len(params) > 1 {
		return false
	}
	if len(params) == 1 && !strings.EqualFold(params["charset"], "utf-8") {
		return false
	}
	enc := r.Header.Values("Content-Encoding")
	return len(enc) == 0 || len(enc) == 1 && strings.EqualFold(enc[0], "identity")
}
