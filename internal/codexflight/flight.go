// Package codexflight routes Codex ingress and executes one authorized Responses
// attempt for the selected model and lane, without fallback.
package codexflight

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/codexauth"
	"github.com/codeasier/go-router/internal/codeximage"
	"github.com/codeasier/go-router/internal/codexwire"
	"github.com/codeasier/go-router/internal/dispatcher"
	"github.com/codeasier/go-router/internal/oauthconnection"
)

var (
	ErrBinding  = errors.New("invalid Codex Responses binding")
	ErrSink     = errors.New("Codex Responses stream sink unavailable")
	ErrUnknown  = errors.New("Codex Responses dispatch outcome unknown; do not resend")
	ErrUpstream = errors.New("Codex Responses upstream response unavailable")
)

const maxDuration = 5 * time.Minute
const maxWireResponse = 32 << 20 // also enforced on actual bytes by codexwire.Read
const streamIdleTimeout = 6 * time.Minute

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
	return b.dispatch(ctx, attemptID, attemptID, sessionHint, raw, nil, nil, emit)
}

// DispatchUpstream runs the pinned normalization path for the HTTP ingress.
// The route still comes entirely from this bridge's immutable binding.
func (b *Bridge) DispatchUpstream(ctx context.Context, attemptID string, raw []byte, opts codexwire.UpstreamOptions, streamReady func(), emit func(context.Context, codexwire.Event) error) (codexwire.Result, error) {
	return b.dispatch(ctx, attemptID, attemptID, "", raw, &opts, streamReady, emit)
}

// DispatchUpstreamRequest is DispatchUpstream with the node's own request
// identifier, so an attempt record correlates with the HTTP request that caused
// it. An empty requestID falls back to the attempt ID.
func (b *Bridge) DispatchUpstreamRequest(ctx context.Context, requestID, attemptID string, raw []byte, opts codexwire.UpstreamOptions, streamReady func(), emit func(context.Context, codexwire.Event) error) (codexwire.Result, error) {
	if requestID == "" {
		requestID = attemptID
	}
	return b.dispatch(ctx, requestID, attemptID, "", raw, &opts, streamReady, emit)
}

func (b *Bridge) dispatch(ctx context.Context, requestID, attemptID, sessionHint string, raw []byte, opts *codexwire.UpstreamOptions, streamReady func(), emit func(context.Context, codexwire.Event) error) (final codexwire.Result, finalErr error) {
	var zero codexwire.Result
	if b == nil || b.manager == nil || ctx == nil {
		return zero, ErrBinding
	}
	// The HTTP path spends the build budget through envelope validation, then
	// keeps the parent cancellation and switches a stream to an idle budget.
	// Legacy Dispatch still bounds the complete exchange with the caller timeout.
	var buildTimer *time.Timer
	var abort context.CancelCauseFunc
	if opts != nil {
		ctx, abort = context.WithCancelCause(ctx)
		buildTimer = time.AfterFunc(b.timeout, func() { abort(context.DeadlineExceeded) })
		defer func() {
			buildTimer.Stop()
			if finalErr != nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				finalErr = errors.Join(finalErr, context.DeadlineExceeded)
			}
			abort(nil)
		}()
	} else {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.timeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	scope := codexwire.Scope{Provider: b.key.Provider, Connection: b.scopeID, SessionHint: sessionHint}
	var prepared codexwire.Request
	var err error
	operation := "responses"
	if opts == nil {
		prepared, err = codexwire.Prepare(raw, scope, b.model)
	} else {
		imageCtx, stopImages := context.WithTimeout(ctx, 15*time.Second)
		defer stopImages()
		opts.FetchImage = func(url string) (string, bool) { return codeximage.Fetch(imageCtx, url) }
		var request codexwire.UpstreamRequest
		request, err = codexwire.PrepareUpstream(raw, scope, b.model, *opts)
		stopImages()
		prepared = request.Request
		if opts.Format == codexwire.FormatChat {
			operation = "chat"
		} else if opts.Compact {
			operation = "responses-compact"
		}
	}
	if err != nil {
		return zero, err
	}
	if len(prepared.Body) > codexwire.MaxOutboundBody {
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
	// Before the credentialed dispatch, record the durable inference fence. Even a missing
	// token may leave an intent; it cannot be interpreted as safe to replay.
	attempt, err := dispatcher.Begin(ctx, b.journal, attemptlog.Intent{RequestID: requestID, AttemptID: attemptID, Provider: b.key.Provider, Model: b.model.Upstream, ConnectionID: b.scopeID, Operation: operation, BodyDigest: sha256.Sum256(prepared.Body)})
	if err != nil {
		return zero, err
	}
	defer func() {
		if err := attempt.Finish(); err != nil {
			final, finalErr = zero, errors.Join(finalErr, err)
		}
	}()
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
	resp, err := attempt.Send(func(ctx context.Context) (*http.Response, error) { return b.send(ctx, b.key, token, prepared) })
	if err != nil || resp == nil || resp.Body == nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		// Only the first-party sender's fixed classifications are safe to
		// expose. An injected sender's arbitrary error can carry credentials.
		if safe, ok := err.(*codexauth.UpstreamError); ok && safe != nil {
			return zero, unknown(ctx, safe)
		}
		return zero, unknown(ctx, ErrUpstream)
	}
	media := "text/event-stream"
	if prepared.Compact {
		media = "application/json"
	}
	if !validResponseType(resp, media) {
		_ = resp.Body.Close()
		return zero, unknown(ctx, ErrUpstream)
	}
	var result codexwire.Result
	if prepared.Compact {
		result, err = codexwire.ReadCompact(resp.Body)
	} else {
		body := resp.Body
		if buildTimer != nil && prepared.ClientStreams {
			if !buildTimer.Stop() || ctx.Err() != nil {
				_ = body.Close()
				return zero, unknown(ctx, context.DeadlineExceeded)
			}
			if streamReady != nil {
				streamReady()
			}
			body = idleBody{ReadCloser: body, abort: abort}
		}
		result, err = codexwire.Read(ctx, body, sink) // takes ownership even on cancellation
	}
	if err != nil {
		// An arbitrary body Read error or sink error may contain credentials.
		// Pass only fixed local classifications across this boundary.
		for _, safe := range []error{codexwire.ErrIncomplete, codexwire.ErrProvider, codexwire.ErrCapacity, codexwire.ErrResponse, ErrSink} {
			if errors.Is(err, safe) {
				return zero, unknown(ctx, safe)
			}
		}
		return zero, unknown(ctx, ErrUpstream)
	}
	var usage *attemptlog.Usage
	if u := result.Usage; u != nil {
		usage = &attemptlog.Usage{InputTokens: u.Input, OutputTokens: u.Output, TotalTokens: u.Total, CachedInput: u.CachedInput, ReasoningOutput: u.ReasoningOutput}
	}
	attempt.Completed(usage)
	return result, nil
}

type idleBody struct {
	io.ReadCloser
	abort context.CancelCauseFunc
}

func (b idleBody) Read(p []byte) (int, error) {
	timer := time.AfterFunc(streamIdleTimeout, func() { b.abort(context.DeadlineExceeded) })
	defer timer.Stop()
	return b.ReadCloser.Read(p)
}

func unknown(ctx context.Context, cause error) error {
	return errors.Join(ErrUnknown, cause, ctx.Err())
}

func validResponseType(r *http.Response, media string) bool {
	if r.StatusCode != http.StatusOK || r.Uncompressed || r.ContentLength > maxWireResponse {
		return false
	}
	types := r.Header.Values("Content-Type")
	if len(types) != 1 {
		return false
	}
	med, params, err := mime.ParseMediaType(types[0])
	if err != nil || med != media || len(params) > 1 {
		return false
	}
	if len(params) == 1 && !strings.EqualFold(params["charset"], "utf-8") {
		return false
	}
	enc := r.Header.Values("Content-Encoding")
	return len(enc) == 0 || len(enc) == 1 && strings.EqualFold(enc[0], "identity")
}
