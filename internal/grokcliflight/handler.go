// Package grokcliflight binds an already-authorized local route to one native
// Responses dispatch. It has no default registration, credential, or transport.
package grokcliflight

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/codeasier/go-router/internal/apierr"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/dispatcher"
	"github.com/codeasier/go-router/internal/grokcliwire"
	"github.com/codeasier/go-router/internal/oauthconnection"
	"github.com/codeasier/go-router/internal/protocol"
)

const (
	provider = "grok-cli"
	endpoint = "https://cli-chat-proxy.grok.com/v1/responses"
	maxTotal = 32 << 20
)

var ErrBinding = errors.New("invalid Grok CLI flight binding")

type Handler struct {
	key          oauthconnection.Key
	model, scope string
	manager      *oauthconnection.Manager
	journal      *attemptlog.Journal
	transport    http.RoundTripper
	timeout      time.Duration
	newID        func() string
	sessions     *SessionTurns
}

// New binds an immutable local model and credential tuple. The embedding
// server must authenticate/authorize callers before handing requests here.
// Supply a trusted single-operation transport which neither retries, redirects,
// injects credentials, nor reroutes to a different authority, and honors ctx.
// The package never uses http.DefaultClient/Transport or forwarded headers.
func New(key oauthconnection.Key, model string, manager *oauthconnection.Manager, journal *attemptlog.Journal, transport http.RoundTripper, timeout time.Duration) (*Handler, error) {
	if key.Provider != provider || !attemptlog.ValidRouteIDs(key.Provider, key.Account, key.Connection) || strings.ContainsAny(key.Account+key.Connection, "/") || manager == nil || journal == nil || transport == nil || timeout <= 0 || timeout > 5*time.Minute {
		return nil, ErrBinding
	}
	if _, err := grokcliwire.Prepare(model, []byte(`{"input":"verify"}`)); err != nil {
		return nil, ErrBinding
	}
	// Same connection name can occur under different accounts.
	tuple, _ := json.Marshal([4]string{"grokcliflight:v1", key.Provider, key.Account, key.Connection})
	sum := sha256.Sum256(tuple)
	return &Handler{key: key, model: model, scope: "gk_" + hex.EncodeToString(sum[:]), manager: manager, journal: journal, transport: transport, timeout: timeout, newID: rand.Text}, nil
}
func media(h http.Header, want string) bool {
	types := h.Values("Content-Type")
	if len(types) != 1 {
		return false
	}
	typ, p, err := mime.ParseMediaType(types[0])
	if err != nil || typ != want || (len(p) != 0 && (len(p) != 1 || !strings.EqualFold(p["charset"], "utf-8"))) {
		return false
	}
	return identity(h)
}
func identity(h http.Header) bool {
	e := h.Values("Content-Encoding")
	return len(e) == 0 || len(e) == 1 && strings.EqualFold(e[0], "identity")
}
func reject(w http.ResponseWriter, ctx context.Context, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(apierr.Object(ctx, apierr.Pair("code", code)))
}

// ServeHTTP serves exactly POST /v1/responses. Neither request headers nor
// payload can select another account, model, host or attempt ID.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h != nil && protocol.FormatForPath(r.URL.EscapedPath()) != "" && r.URL.EscapedPath() != "/v1/responses" {
		protocol.Wrap(provider, h.model, protocol.Responses, http.HandlerFunc(h.serveNative)).ServeHTTP(w, r)
		return
	}
	h.serveNative(w, r)
}
func (h *Handler) serveNative(w http.ResponseWriter, r *http.Request) {
	if r.URL.EscapedPath() != "/v1/responses" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		reject(w, r.Context(), 404, "route_not_found")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		reject(w, r.Context(), 405, "method_not_allowed")
		return
	}
	if h == nil || h.newID == nil {
		reject(w, r.Context(), 503, "route_unavailable")
		return
	}
	if !media(r.Header, "application/json") {
		reject(w, r.Context(), 415, "unsupported_media_type")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, grokcliwire.MaxBody+1))
	if err != nil {
		reject(w, r.Context(), 400, "invalid_request")
		return
	}
	if len(raw) > grokcliwire.MaxBody {
		reject(w, r.Context(), 413, "request_too_large")
		return
	}
	body, err := grokcliwire.Prepare(h.model, raw)
	if err != nil {
		reject(w, r.Context(), 400, "invalid_request")
		return
	}
	// Read only after Prepare has rejected ambiguous JSON. The native handler
	// expects an explicit matching model, not a default selected by the body.
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		reject(w, r.Context(), 400, "invalid_request")
		return
	}
	var model string
	if json.Unmarshal(fields["model"], &model) != nil || model != h.model {
		reject(w, r.Context(), 400, "model_not_bound")
		return
	}
	stream := false
	if s, ok := fields["stream"]; ok {
		switch string(bytes.TrimSpace(s)) {
		case "true":
			stream = true
		case "false":
		default:
			reject(w, r.Context(), 400, "invalid_stream")
			return
		}
	}
	// Only inference/response I/O use this deadline. The embedding HTTP server
	// owns inbound read and downstream write deadlines.
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()
	if ctx.Err() != nil {
		return
	}
	var session string
	var fromInput uint64
	if h.sessions != nil {
		fromInput, err = grokcliwire.UserTurns(body)
		if err != nil {
			reject(w, r.Context(), 400, "invalid_request")
			return
		}
		session = h.sessions.session(h.scope, sessionHint(fields))
		if !h.sessions.reserve(session) {
			reject(w, r.Context(), 409, "session_unavailable")
			return
		}
		defer h.sessions.release(session)
	}
	id := h.newID()
	attempt, err := dispatcher.Begin(ctx, h.journal, attemptlog.Intent{RequestID: id, AttemptID: id, Provider: h.key.Provider, Model: h.model, ConnectionID: h.scope, Operation: "responses", BodyDigest: sha256.Sum256(body)})
	if err != nil {
		reject(w, r.Context(), 503, "journal_unavailable")
		return
	}
	defer attempt.EndHTTP()
	tok, err := h.manager.Access(ctx, h.key)
	if err != nil || ctx.Err() != nil {
		reject(w, r.Context(), 503, "credential_unavailable")
		return
	}
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		reject(w, r.Context(), 503, "route_unavailable")
		return
	}
	out.GetBody = nil // no automatic body replay, including a failed reused connection
	out.Header.Set("Authorization", "Bearer "+tok.Reveal())
	out.Header.Set("Content-Type", "application/json")
	out.Header.Set("Accept", "text/event-stream")
	out.Header.Set("Accept-Encoding", "identity")
	if h.sessions != nil {
		if ctx.Err() != nil {
			return
		}
		out.Header.Set("X-Grok-Session-Id", session)
		out.Header.Set("X-Grok-Conv-Id", session)
		out.Header.Set("X-Grok-Req-Id", requestID())
		out.Header.Set("X-Grok-Turn-Idx", strconv.FormatUint(h.sessions.next(session, fromInput), 10))
	}
	resp, err := attempt.RoundTrip(h.transport, out)
	if err != nil || resp == nil || resp.Body == nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		reject(w, r.Context(), 502, "upstream_outcome_unknown")
		return
	}
	closeOnce := sync.OnceFunc(func() { _ = resp.Body.Close() })
	stop := context.AfterFunc(ctx, closeOnce)
	defer func() { stop(); closeOnce() }()
	if resp.Uncompressed || !identity(resp.Header) {
		reject(w, r.Context(), 502, "upstream_response_invalid")
		return
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusPaymentRequired {
			code := "upstream_payment_required"
			if resp.ContentLength <= grokcliwire.MaxFrame {
				b, e := io.ReadAll(io.LimitReader(resp.Body, grokcliwire.MaxFrame+1))
				if e == nil && grokcliwire.SpendingLimit(402, b) {
					code = "spending_limit"
				}
			}
			reject(w, r.Context(), 402, code)
			return
		}
		reject(w, r.Context(), 502, "upstream_rejected")
		return
	}
	if resp.ContentLength > maxTotal || !media(resp.Header, "text/event-stream") {
		reject(w, r.Context(), 502, "upstream_response_invalid")
		return
	}
	var started bool
	emit := func(frame []byte) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			started = true
		}
		n, e := w.Write(frame)
		if e != nil {
			return e
		}
		if n != len(frame) {
			return io.ErrShortWrite
		}
		return http.NewResponseController(w).Flush()
	}
	terminal, e := relay(ctx, resp.Body, stream, emit)
	if e != nil {
		if r.Context().Err() != nil {
			return
		}
		code := "upstream_incomplete"
		if errors.Is(e, errProviderFailed) {
			code = "upstream_failed"
		}
		if !started {
			reject(w, r.Context(), 502, code)
		} else { // Never complete a truncated/failed stream.
			_, _ = w.Write(apierr.Frame("error", apierr.Flat(r.Context(), apierr.Pair("type", "error"), apierr.Pair("code", code))))
		}
		return
	}
	attempt.Completed(nil)
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(terminal)
	}
}
