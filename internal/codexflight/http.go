package codexflight

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/codeasier/go-router/internal/apierr"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/codexauth"
	"github.com/codeasier/go-router/internal/codexcatal"
	"github.com/codeasier/go-router/internal/codexwire"
	"github.com/codeasier/go-router/internal/oauthconnection"
	"github.com/codeasier/go-router/internal/observability"
	"github.com/codeasier/go-router/internal/protocol"
	"github.com/codeasier/go-router/internal/singlepilot"
)

const codexTimeout = 110 * time.Second // reference's default build budget
const ingressLimit = 1 << 20

type codexRoute struct {
	bridge *Bridge
	opts   codexwire.UpstreamOptions
}

type listedModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

// Routes mounts immutable Codex routes and optionally keeps the existing Chat
// providers on the same loopback listener. Only the selected handler can send.
func Routes(store *codexauth.Store, journal *attemptlog.Journal, base singlepilot.Routes, aliases ...singlepilot.ChatAlias) (http.Handler, error) {
	routes := make(map[string]codexRoute)
	listed := make([]listedModel, 0)
	baseAliases := make(map[string]bool, len(aliases))
	for _, alias := range aliases {
		baseAliases[alias.Name] = true
	}
	if base != nil {
		for _, m := range base.Models() {
			if _, _, reserved := codexcatal.Lane(m.ID); reserved {
				return nil, errors.New("configured Chat provider collides with Codex aliases")
			}
			listed = append(listed, listedModel{m.ID, "model", m.ProviderID})
		}
	}
	for _, id := range []codexauth.LaneID{codexauth.Primary, codexauth.Backup} {
		lane, err := store.Lane(id)
		if err != nil {
			continue
		}
		alias := "cx"
		if id == codexauth.Backup {
			alias = "cx-new"
		}
		for _, name := range codexcatal.IDs() {
			_, model, opts, ok := codexcatal.Lookup(name)
			if !ok {
				return nil, ErrBinding
			}
			b, err := New(lane.Key(), model, lane.Manager(), journal, lane.Send, codexTimeout)
			if err != nil {
				return nil, err
			}
			routes[string(id)+"/"+name] = codexRoute{bridge: b, opts: opts}
			listed = append(listed, listedModel{alias + "/" + name, "model", string(id)})
		}
	}
	if len(routes) == 0 {
		return nil, ErrBinding
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ready": true})
	})
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": listed})
	})
	mux.HandleFunc("GET /v1/models/{model...}", func(w http.ResponseWriter, r *http.Request) {
		model := r.PathValue("model")
		provider, name, ok := codexcatal.InferenceLane(model)
		if _, ok := routes[provider+"/"+name]; ok {
			writeJSON(w, http.StatusOK, listedModel{model, "model", provider})
			return
		}
		if !ok && base != nil {
			base.ServeHTTP(w, r)
			return
		}
		writeFailure(w, r.Context(), http.StatusNotFound, "model_not_found", "Unknown Codex model")
	})
	// Bound parsing and dispatch for Codex ingress. When sharing a listener,
	// unrelated Chat models still keep their original provider admission gate.
	slots := make(chan struct{}, 16)
	serve := func(w http.ResponseWriter, r *http.Request) {
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 || r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeFailure(w, r.Context(), http.StatusBadRequest, "invalid_request", "Expected a JSON request")
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ingressLimit))
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				writeFailure(w, r.Context(), http.StatusRequestEntityTooLarge, "body_too_large", "Inference request too large")
			} else {
				writeFailure(w, r.Context(), http.StatusBadRequest, "invalid_request", "Invalid inference request")
			}
			return
		}
		model, err := codexwire.RouteModel(raw)
		if err != nil {
			writeFailure(w, r.Context(), http.StatusBadRequest, "invalid_request", "A valid model is required")
			return
		}
		provider, name, reserved := codexcatal.InferenceLane(model)
		compact := r.URL.Path == "/v1/responses/compact"
		if base != nil && (!reserved && !compact || r.URL.Path == "/v1/chat/completions" && baseAliases[model]) {
			fallback := r.Clone(r.Context())
			fallback.Body = io.NopCloser(bytes.NewReader(raw))
			base.ServeHTTP(w, fallback)
			return
		}
		baseName, _, opts, found := codexcatal.Lookup(name)
		route, enabled := routes[provider+"/"+baseName]
		if !reserved || !found || !enabled {
			writeFailure(w, r.Context(), http.StatusNotFound, "model_not_found", "Unknown or unconfigured Codex model")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeFailure(w, r.Context(), http.StatusServiceUnavailable, "service_unavailable", "Codex inference capacity reached")
			return
		}
		// Catalog options are immutable. Only ingress mode, its allowed hints,
		// and the resolved thinking suffix vary per request.
		resolved := route.opts
		resolved.EffortOverride, resolved.LegacyEffort = opts.EffortOverride, opts.LegacyEffort
		resolved.Headers, resolved.Compact = r.Header, compact
		resolved.Format = codexwire.FormatResponses
		if r.URL.Path == "/v1/chat/completions" {
			resolved.Format = codexwire.FormatChat
		}
		if r.URL.Path == "/v1/messages" {
			protocol.Wrap(provider, model, protocol.Responses, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				converted, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ingressLimit))
				if err != nil {
					writeFailure(w, r.Context(), 400, "invalid_request", "Invalid Messages request")
					return
				}
				serveCodex(w, r, route.bridge, converted, model, resolved)
			})).ServeHTTP(w, withBody(r, raw))
			return
		}
		serveCodex(w, r, route.bridge, raw, model, resolved)
	}
	mux.HandleFunc("POST /v1/responses", serve)
	mux.HandleFunc("POST /v1/responses/compact", serve)
	mux.HandleFunc("POST /v1/chat/completions", serve)
	mux.HandleFunc("POST /v1/messages", serve)
	if base != nil {
		mux.Handle("/", base)
	}
	return mux, nil
}
func withBody(r *http.Request, raw []byte) *http.Request {
	clone := r.Clone(r.Context())
	clone.Body = io.NopCloser(bytes.NewReader(raw))
	return clone
}

func serveCodex(w http.ResponseWriter, r *http.Request, bridge *Bridge, raw []byte, model string, opts codexwire.UpstreamOptions) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		writeFailure(w, r.Context(), http.StatusServiceUnavailable, "service_unavailable", "Could not allocate a dispatch ID")
		return
	}
	id := hex.EncodeToString(nonce[:])
	rc := http.NewResponseController(w)
	// Extend only the Codex request beyond the default provider write budget.
	_ = rc.SetWriteDeadline(time.Now().Add(codexTimeout + 5*time.Second))
	started, writeFailed := false, false
	chat := opts.Format == codexwire.FormatChat
	var chatStream *codexwire.ChatStream
	if chat {
		chatStream = codexwire.NewChatStream(model, "chatcmpl-"+id)
	}
	start := func() {
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			started = true
		}
	}
	refreshWriteDeadline := func() {
		_ = rc.SetWriteDeadline(time.Now().Add(streamIdleTimeout + 5*time.Second))
	}
	emit := func(ctx context.Context, e codexwire.Event) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		refreshWriteDeadline()
		var err error
		if chat {
			var chunks []any
			chunks, err = chatStream.Map(e)
			if err != nil {
				return err
			}
			for _, chunk := range chunks {
				b, err := json.Marshal(chunk)
				if err != nil {
					return err
				}
				start()
				if _, err = fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
					writeFailed = true
					return err
				}
			}
			if len(chunks) == 0 {
				return nil
			}
		} else {
			start()
			// SSE data may span lines on ingress; re-frame one compact JSON
			// value without changing upstream event contents or names.
			var compact bytes.Buffer
			if err = json.Compact(&compact, e.Data); err != nil {
				return err
			}
			if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, compact.Bytes()); err != nil {
				writeFailed = true
				return err
			}
		}
		err = rc.Flush()
		writeFailed = err != nil
		return err
	}
	result, err := bridge.DispatchUpstreamRequest(r.Context(), observability.RequestID(r.Context()), id, raw, opts, refreshWriteDeadline, emit)
	if r.Context().Err() != nil || writeFailed {
		return
	}
	if err != nil {
		status, code, message := classifyFailure(err)
		if !started {
			var upstream *codexauth.UpstreamError
			if status == http.StatusTooManyRequests && errors.As(err, &upstream) && !upstream.RetryAt.IsZero() {
				if wait := time.Until(upstream.RetryAt); wait > 0 {
					w.Header().Set("Retry-After", strconv.FormatInt(int64((wait+time.Second-1)/time.Second), 10))
				}
			}
			writeFailure(w, r.Context(), status, code, message)
			return
		}
		payload := failure(r.Context(), status, code, message)
		if !chat {
			payload = map[string]any{"type": "response.failed", "response": map[string]any{"status": "failed", "error": payload["error"]}}
			_, _ = io.WriteString(w, "event: response.failed\n")
		}
		b, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		_ = rc.Flush()
		return
	}
	if started {
		if !chat {
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			_ = rc.Flush()
		}
		return
	}
	if opts.Compact {
		writeJSON(w, http.StatusOK, result.Native)
	} else if chat {
		writeJSON(w, http.StatusOK, codexwire.ChatResult(result, model))
	} else {
		writeJSON(w, http.StatusOK, result)
	}
}

func classifyFailure(err error) (status int, code, message string) {
	var upstream *codexauth.UpstreamError
	switch {
	case errors.Is(err, codexwire.ErrShape):
		return 400, "invalid_request", "Invalid Codex request"
	case errors.Is(err, context.DeadlineExceeded):
		return 504, "gateway_timeout", "Codex attempt timed out"
	case errors.Is(err, oauthconnection.ErrReconcile):
		return 503, "oauth_reauthorization_required", "Codex OAuth authorization needs operator reconciliation"
	case errors.Is(err, oauthconnection.ErrUnavailable):
		return 503, "oauth_unavailable", "Codex OAuth authorization is unavailable"
	case errors.Is(err, codexwire.ErrCapacity):
		return 503, "service_unavailable", "Selected Codex model is at capacity"
	case errors.Is(err, codexwire.ErrIncomplete):
		return 502, "incomplete_response", "Codex stream ended before completion"
	case errors.As(err, &upstream) && upstream.StatusCode >= 400 && upstream.StatusCode <= 599:
		return upstream.StatusCode, upstream.Code, "Codex upstream rejected the request"
	case errors.Is(err, ErrUnknown):
		return 502, "upstream_error", "Codex attempt did not produce a valid completion"
	default:
		return 503, "service_unavailable", "Codex dispatch unavailable"
	}
}

func failure(ctx context.Context, status int, code, message string) map[string]any {
	kind := "invalid_request_error"
	if status >= 500 {
		kind = "server_error"
	}
	return map[string]any{"error": apierr.Detail(ctx, map[string]string{"message": message, "type": kind, "code": code})}
}

func writeFailure(w http.ResponseWriter, ctx context.Context, status int, code, message string) {
	writeJSON(w, status, failure(ctx, status, code, message))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
