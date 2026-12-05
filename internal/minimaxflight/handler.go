// Package minimaxflight binds a single authorized MiniMax Code CN connection
// to a native Messages HTTP handler. It is not installed in the default mux.
package minimaxflight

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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/codeasier/go-router/internal/apierr"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/dispatcher"
	"github.com/codeasier/go-router/internal/minimaxcodewire"
	"github.com/codeasier/go-router/internal/oauthconnection"
	"github.com/codeasier/go-router/internal/protocol"
)

const (
	provider  = "minimax-code"
	host      = "agent.minimax.cn"
	endpoint  = "https://" + host + "/mavis/api/v1/llm/v1/messages"
	maxBody   = 1 << 20
	maxStream = 16 << 20
)

// Binding and all constructor arguments are operator-owned, never request
// parameters. Model is a native model ID. Effort is an optional resolved
// provider intent; with no override native thinking is preserved.
type Binding struct {
	Key           oauthconnection.Key
	Model, Effort string
	Timeout       time.Duration
}

type Handler struct {
	binding   Binding
	scope     string
	manager   *oauthconnection.Manager
	journal   *attemptlog.Journal
	transport *http.Transport
	observe   func(string, minimaxcodewire.Usage)
	slots     chan struct{}
	allocate  func() string
}

var errConfig = errors.New("invalid MiniMax Code CN binding")

// New requires a trusted, explicitly supplied TLS transport; no default
// network, proxy, cookies, client headers, desktop store, or OAuth login.
// The handler owns a clone. Observe is optional, nonblocking, concurrency-safe
// and receives only native observed counters (nil = not reported), never text.
func New(b Binding, manager *oauthconnection.Manager, j *attemptlog.Journal, t *http.Transport, observe func(string, minimaxcodewire.Usage)) (*Handler, error) {
	if manager == nil || j == nil || t == nil || t.Proxy != nil || t.DialTLS != nil || t.DialTLSContext != nil ||
		t.TLSClientConfig != nil && (t.TLSClientConfig.InsecureSkipVerify || t.TLSClientConfig.ServerName != "" && t.TLSClientConfig.ServerName != host) ||
		b.Key.Provider != provider || !attemptlog.ValidRouteIDs(provider, b.Key.Account, b.Key.Connection) || strings.ContainsAny(b.Key.Account+b.Key.Connection, "/:") ||
		b.Timeout <= 0 || b.Timeout > 5*time.Minute {
		return nil, errConfig
	}
	probe, _ := json.Marshal(map[string]any{"model": b.Model, "messages": []any{}})
	if _, e := minimaxcodewire.PrepareNative(probe, b.Model, b.Effort); e != nil {
		return nil, errConfig
	}
	key, _ := json.Marshal([4]string{"minimaxflight:v1", provider, b.Key.Account, b.Key.Connection})
	sum := sha256.Sum256(key)
	tr := t.Clone()
	// HTTP/1 POST with nonempty, non-rewindable body and no idempotency key.
	// No transport-level stream resubmission, redirects, compression or fallback.
	tr.Protocols = &http.Protocols{}
	tr.Protocols.SetHTTP1(true)
	tr.ForceAttemptHTTP2 = false
	tr.DisableCompression = true
	tr.DisableKeepAlives = true // never re-use a stale connection and internally replay this POST
	if tr.MaxResponseHeaderBytes <= 0 || tr.MaxResponseHeaderBytes > 64<<10 {
		tr.MaxResponseHeaderBytes = 64 << 10
	}
	return &Handler{binding: b, scope: "mm_" + hex.EncodeToString(sum[:]), manager: manager, journal: j, transport: tr, observe: observe, slots: make(chan struct{}, 16), allocate: func() string { var id [16]byte; rand.Read(id[:]); return hex.EncodeToString(id[:]) }}, nil
}

// CloseIdleConnections leaves the shared journal and credential owner alone.
func (h *Handler) CloseIdleConnections() { h.transport.CloseIdleConnections() }

func media(h http.Header, want string) bool {
	types := h.Values("Content-Type")
	if len(types) != 1 {
		return false
	}
	m, p, e := mime.ParseMediaType(types[0])
	return e == nil && m == want && (len(p) == 0 || len(p) == 1 && strings.EqualFold(p["charset"], "utf-8"))
}
func identity(h http.Header) bool {
	e := h.Values("Content-Encoding")
	return len(e) == 0 || len(e) == 1 && strings.EqualFold(e[0], "identity")
}
func failure(w http.ResponseWriter, ctx context.Context, code int, kind string) {
	writeFailure(w, ctx, code, kind, "")
}

func writeFailure(w http.ResponseWriter, ctx context.Context, code int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	// Only fixed local strings reach the error body.
	detail := map[string]string{"type": kind}
	if message != "" {
		detail["message"] = message
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": apierr.Detail(ctx, detail)})
}

// prepare checks the native ingress envelope, then delegates exact model and
// duplicate-key validation plus thinking projection to the pinned wire code.
func (h *Handler) prepare(raw []byte) ([]byte, bool, bool) {
	var obj map[string]json.RawMessage
	if !uniqueJSON(raw) || json.Unmarshal(raw, &obj) != nil {
		return nil, false, false
	}
	for _, k := range []string{"provider", "account", "connection", "endpoint", "baseURL", "url", "headers", "credentials", "api_key", "access_token", "providerSpecificData"} {
		if _, ok := obj[k]; ok {
			return nil, false, false
		}
	}
	var model string
	if json.Unmarshal(obj["model"], &model) != nil {
		return nil, false, false
	}
	if model == provider+"/"+h.binding.Model {
		obj["model"], _ = json.Marshal(h.binding.Model)
		raw, _ = json.Marshal(obj)
	} else if model != h.binding.Model {
		return nil, false, false
	}
	stream := false
	if s, ok := obj["stream"]; ok {
		switch string(s) {
		case "true":
			stream = true
		case "false":
		default:
			return nil, false, false
		}
	}
	var cap int64
	var messages []map[string]json.RawMessage
	if json.Unmarshal(obj["max_tokens"], &cap) != nil || cap < 1 || json.Unmarshal(obj["messages"], &messages) != nil || len(messages) == 0 {
		return nil, false, false
	}
	for _, m := range messages {
		var role string
		c := m["content"]
		if json.Unmarshal(m["role"], &role) != nil || (role != "user" && role != "assistant") || len(c) == 0 || (c[0] != '"' && c[0] != '[') {
			return nil, false, false
		}
	}
	body, e := minimaxcodewire.PrepareNative(raw, h.binding.Model, h.binding.Effort)
	return body, stream, e == nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h != nil && protocol.FormatForPath(r.URL.EscapedPath()) != "" && r.URL.EscapedPath() != "/v1/messages" {
		protocol.Wrap(provider, h.binding.Model, protocol.Messages, http.HandlerFunc(h.serveNative)).ServeHTTP(w, r)
		return
	}
	h.serveNative(w, r)
}
func (h *Handler) serveNative(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.EscapedPath() != "/v1/messages" {
		failure(w, r.Context(), 404, "unknown_route")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		failure(w, r.Context(), 405, "method_not_allowed")
		return
	}
	if r.URL.ForceQuery || r.URL.RawQuery != "" || r.Body == nil || !media(r.Header, "application/json") || !identity(r.Header) {
		failure(w, r.Context(), 400, "invalid_request")
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		failure(w, r.Context(), 503, "capacity_reached")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.binding.Timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
	defer rc.SetReadDeadline(time.Time{})
	defer rc.SetWriteDeadline(time.Time{})
	raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if e != nil {
		var sz *http.MaxBytesError
		if errors.As(e, &sz) {
			failure(w, r.Context(), 413, "request_too_large")
		} else {
			failure(w, r.Context(), 400, "invalid_request")
		}
		return
	}
	body, stream, ok := h.prepare(raw)
	if !ok {
		failure(w, r.Context(), 400, "invalid_request")
		return
	}
	if ctx.Err() != nil {
		failure(w, r.Context(), 504, "request_expired")
		return
	}
	out, e := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if e != nil {
		failure(w, r.Context(), 503, "binding_unavailable")
		return
	}
	out.GetBody = nil
	out.Header, e = minimaxcodewire.RequestMetadata(time.Now())
	if e != nil {
		failure(w, r.Context(), 503, "binding_unavailable")
		return
	}
	out.Header.Set("Content-Type", "application/json")
	out.Header.Set("Accept-Encoding", "identity")
	out.Header.Set("Anthropic-Version", "2023-06-01")
	out.Header.Set("User-Agent", "go-router")
	accept := "application/json"
	if stream {
		accept = "text/event-stream"
	}
	out.Header.Set("Accept", accept)
	id := h.allocate()
	attempt, e := dispatcher.Begin(ctx, h.journal, attemptlog.Intent{RequestID: id, AttemptID: id, Provider: provider, Model: h.binding.Model, ConnectionID: h.scope, Operation: "messages", BodyDigest: sha256.Sum256(body)})
	if e != nil {
		failure(w, r.Context(), 503, "intent_unavailable")
		return
	}
	defer attempt.EndHTTP()
	if ctx.Err() != nil {
		failure(w, r.Context(), 504, "request_expired")
		return
	}
	token, e := h.manager.Access(ctx, h.binding.Key)
	if e != nil {
		failure(w, r.Context(), 503, "credential_unavailable")
		return
	}
	if ctx.Err() != nil {
		failure(w, r.Context(), 504, "request_expired")
		return
	}
	out.Header.Set("Authorization", "Bearer "+token.Reveal())
	resp, e := attempt.RoundTrip(h.transport, out)
	if e != nil || resp == nil || resp.Body == nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		failure(w, r.Context(), 502, "dispatch_outcome_unknown")
		return
	}
	if resp.Uncompressed || !identity(resp.Header) {
		_ = resp.Body.Close()
		failure(w, r.Context(), 502, "upstream_invalid")
		return
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		code := resp.StatusCode
		if code < 400 || code > 599 {
			failure(w, r.Context(), 502, "upstream_invalid")
			return
		}
		if code == 402 || code == 403 {
			raw, e := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
			if e != nil || len(raw) > maxBody {
				failure(w, r.Context(), 502, "upstream_invalid")
				return
			}
			mapped, rewritten, err := minimaxcodewire.ClassifyRefusal(code, raw)
			if err != nil {
				failure(w, r.Context(), 502, "upstream_invalid")
				return
			}
			if rewritten {
				// Preserve the native quota error contract, not the provider's
				// potentially sensitive suffix (message, account, or balance).
				if mapped == http.StatusTooManyRequests {
					setRetryAfterHint(w, resp.Header)
				}
				writeFailure(w, r.Context(), mapped, "rate_limit_error", "usage limit reached")
				return
			}
		}
		if code == http.StatusTooManyRequests {
			setRetryAfterHint(w, resp.Header)
		}
		failure(w, r.Context(), code, "upstream_refused")
		return
	}
	limit := maxBody
	if stream {
		limit = maxStream
	}
	if !media(resp.Header, accept) || resp.ContentLength > int64(limit) {
		_ = resp.Body.Close()
		failure(w, r.Context(), 502, "upstream_invalid")
		return
	}
	var usage minimaxcodewire.Usage
	if stream {
		committed := false
		usage, e = minimaxcodewire.ScanSSE(ctx, resp.Body, limit, func(frame []byte) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !committed {
				w.Header().Set("Content-Type", accept)
				w.WriteHeader(200)
				committed = true
			}
			if n, e := w.Write(frame); e != nil {
				return e
			} else if n != len(frame) {
				return io.ErrShortWrite
			}
			return rc.Flush()
		})
		if e != nil {
			if committed {
				panic(http.ErrAbortHandler)
			} // no synthetic terminal, JSON or clean EOF
			failure(w, r.Context(), 502, "upstream_incomplete")
			return
		}
	} else {
		defer resp.Body.Close()
		raw, e := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		if e != nil || len(raw) > maxBody {
			failure(w, r.Context(), 502, "upstream_invalid")
			return
		}
		usage, e = minimaxcodewire.MessageUsage(raw)
		if e != nil || !messageEnvelope(raw) {
			failure(w, r.Context(), 502, "upstream_invalid")
			return
		}
		if ctx.Err() != nil {
			failure(w, r.Context(), 504, "request_expired")
			return
		}
		w.Header().Set("Content-Type", accept)
		w.WriteHeader(200)
		if n, e := w.Write(raw); e != nil || n != len(raw) || rc.Flush() != nil {
			return
		}
	}
	attempt.Completed(&attemptlog.Usage{InputTokens: usage.Input, OutputTokens: usage.Output, CachedInput: usage.CacheRead, CacheCreation: usage.CacheCreation})
	if h.observe != nil && ctx.Err() == nil {
		h.observe(id, usage)
	}
}

func messageEnvelope(raw []byte) bool {
	var o map[string]json.RawMessage
	if json.Unmarshal(raw, &o) != nil {
		return false
	}
	var id, role, model string
	return json.Unmarshal(o["id"], &id) == nil && id != "" && json.Unmarshal(o["role"], &role) == nil && role == "assistant" &&
		json.Unmarshal(o["model"], &model) == nil && model != "" && len(o["content"]) > 0 && o["content"][0] == '['
}

// Check before converting a namespaced body to its native model, so escaped
// duplicate keys can never silently select a different route or change intent.
func uniqueJSON(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var walk func(int) bool
	walk = func(depth int) bool {
		if depth > 64 {
			return false
		}
		tok, e := d.Token()
		if e != nil {
			return false
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for d.More() {
				k, e := d.Token()
				key, ok := k.(string)
				if !ok || e != nil || seen[key] || len(seen) >= 1024 {
					return false
				}
				seen[key] = true
				if !walk(depth + 1) {
					return false
				}
			}
			end, e := d.Token()
			return end == json.Delim('}') && e == nil
		case json.Delim('['):
			for d.More() {
				if !walk(depth + 1) {
					return false
				}
			}
			end, e := d.Token()
			return end == json.Delim(']') && e == nil
		}
		return true
	}
	if !walk(0) {
		return false
	}
	_, e := d.Token()
	return e == io.EOF
}
