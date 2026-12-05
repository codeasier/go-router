// Package traeflight binds an explicitly authenticated CN SOLO route to a
// one-shot transport. No import, zero value or incoming request enables it.
package traeflight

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
	"sync"
	"time"

	"github.com/codeasier/go-router/internal/apierr"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/dispatcher"
	"github.com/codeasier/go-router/internal/oauthconnection"
	"github.com/codeasier/go-router/internal/openaichat"
	"github.com/codeasier/go-router/internal/protocol"
	enterprise "github.com/codeasier/go-router/internal/traeenterprisewire"
	personal "github.com/codeasier/go-router/internal/traewire"
)

const maxRequest = 256 << 10
const maxResponse = 8 << 20

// Owner is stable trusted tenant/connection metadata. Generation must change
// on credential rotation. Model is pinned separately in the constructor.
type Owner struct{ Tenant, Provider, Connection, Generation string }
type Credential struct {
	Owner Owner
	Token oauthconnection.Secret
}

// Identify must return the already-authenticated/authorized local principal's
// route grant, not information read from inbound headers/body by this package.
// Lookup obtains a credential plus its independently stored owner.
type Identify func(context.Context) (Owner, error)
type Lookup func(context.Context, Owner) (Credential, error)

// Send is the explicitly granted, credential-aware transport. It must honor
// cancellation, send exactly one POST to URL, not follow redirects or retry,
// and return an interruptible response body owned by the handler. No default
// implementation acquires or imitates a vendor client/device identity.
type Send func(context.Context, Outbound, oauthconnection.Secret) (*http.Response, error)
type Outbound struct {
	URL, AttemptID string
	Owner          Owner
	Body           []byte
}

type Handler struct {
	owner        Owner
	catalog      *boundCatalog
	model, scope string
	identify     Identify
	lookup       Lookup
	send         Send
	journal      *attemptlog.Journal
	timeout      time.Duration
}

var errBinding = errors.New("invalid Trae route binding")
var errInput = errors.New("unsupported Trae chat request")

func New(owner Owner, model string, identify Identify, lookup Lookup, send Send, log *attemptlog.Journal, timeout time.Duration) (*Handler, error) {
	if (owner.Provider != "trae" && owner.Provider != enterprise.Provider) || !attemptlog.ValidRouteIDs(owner.Tenant, model, owner.Connection) || !attemptlog.ValidRouteIDs(owner.Provider, owner.Generation, owner.Connection) || strings.ContainsAny(owner.Tenant+owner.Connection+owner.Generation, "/:") || identify == nil || lookup == nil || send == nil || log == nil || timeout <= 0 || timeout > 5*time.Minute {
		return nil, errBinding
	}
	tuple, _ := json.Marshal([5]string{"traeflight1", owner.Tenant, owner.Provider, owner.Connection, owner.Generation})
	digest := sha256.Sum256(tuple)
	return &Handler{owner: owner, model: model, scope: "tr_" + hex.EncodeToString(digest[:]), identify: identify, lookup: lookup, send: send, journal: log, timeout: timeout}, nil
}

func oneType(headers http.Header, want string) bool {
	values := headers.Values("Content-Type")
	if len(values) != 1 {
		return false
	}
	mt, p, err := mime.ParseMediaType(values[0])
	return err == nil && mt == want && (len(p) == 0 || len(p) == 1 && strings.EqualFold(p["charset"], "utf-8"))
}

func identity(headers http.Header) bool {
	a := headers.Values("Content-Encoding")
	return len(a) == 0 || len(a) == 1 && strings.EqualFold(a[0], "identity")
}

func fail(w http.ResponseWriter, ctx context.Context, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(apierr.Object(ctx, apierr.Pair("type", "api_error"), apierr.Pair("message", "Trae request not completed")))
}

// ServeHTTP is an opt-in handler, not registered in the server. It handles a
// single model and route. All client routing/transport overrides are rejected.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h != nil && protocol.FormatForPath(r.URL.EscapedPath()) != "" && r.URL.EscapedPath() != "/v1/chat/completions" {
		protocol.Wrap(h.owner.Provider, h.model, protocol.Chat, http.HandlerFunc(h.serveNative)).ServeHTTP(w, r)
		return
	}
	h.serveNative(w, r)
}
func (h *Handler) serveNative(w http.ResponseWriter, r *http.Request) {
	if h == nil || h.journal == nil {
		fail(w, r.Context(), 503)
		return
	}
	if r.URL.Path != "/v1/chat/completions" || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		fail(w, r.Context(), 404)
		return
	}
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		fail(w, r.Context(), 405)
		return
	}
	if !oneType(r.Header, "application/json") || !identity(r.Header) {
		fail(w, r.Context(), 415)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()
	grant, err := h.identify(ctx)
	if err != nil || grant != h.owner {
		fail(w, r.Context(), 403)
		return
	}
	if r.ContentLength > maxRequest || r.Body == nil {
		fail(w, r.Context(), 400)
		return
	}
	// An active timeout must also release a slow body read. Concurrent Read and
	// Close must be supported by net/http request bodies.
	stopInput := context.AfterFunc(ctx, func() { _ = r.Body.Close() })
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequest+1))
	stopInput()
	if err != nil || len(raw) > maxRequest || ctx.Err() != nil {
		fail(w, r.Context(), 400)
		return
	}
	stream, err := h.validate(raw)
	if err != nil {
		fail(w, r.Context(), 400)
		return
	}
	// Credential binding is checked before projecting either lane. Never
	// synthesize authenticated ownership from the user's chosen model or route.
	cred, err := h.lookup(ctx, h.owner)
	if ctx.Err() != nil || err != nil || cred.Owner != h.owner || cred.Token.Reveal() == "" {
		fail(w, r.Context(), 503)
		return
	}
	if h.catalog != nil && !h.catalog.valid(cred.Owner, time.Now()) {
		fail(w, r.Context(), 503)
		return
	}
	flight, err := h.prepare(ctx, raw, cred.Owner)
	if err != nil || len(flight.body) > 2*maxRequest {
		fail(w, r.Context(), 400)
		return
	}
	if ctx.Err() != nil {
		fail(w, r.Context(), 503)
		return
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	id := "tr_" + hex.EncodeToString(nonce[:])
	attempt, err := dispatcher.Begin(ctx, h.journal, attemptlog.Intent{RequestID: id, AttemptID: id, Provider: h.owner.Provider, ConnectionID: h.scope, Model: h.model, Operation: "chat", BodyDigest: sha256.Sum256(flight.body)})
	if err != nil {
		fail(w, r.Context(), 503)
		return
	}
	defer attempt.EndHTTP()
	if ctx.Err() != nil || (h.catalog != nil && !h.catalog.valid(cred.Owner, time.Now())) {
		fail(w, r.Context(), 503)
		return
	}
	response, err := attempt.Send(func(ctx context.Context) (*http.Response, error) {
		return h.send(ctx, Outbound{URL: flight.url, Owner: h.owner, AttemptID: id, Body: flight.body}, cred.Token)
	})
	if err != nil || response == nil || response.Body == nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		fail(w, r.Context(), 502)
		return
	}
	closeUpstream := sync.OnceFunc(func() { _ = response.Body.Close() })
	defer closeUpstream()
	if response.StatusCode != http.StatusOK {
		status := 502
		switch {
		case response.StatusCode == 401 || response.StatusCode == 403:
			status = 401
		case response.StatusCode == 402 || response.StatusCode == 429:
			status = response.StatusCode
		case response.StatusCode >= 400 && response.StatusCode < 500:
			status = 400
		}
		fail(w, r.Context(), status)
		return
	}
	if response.Uncompressed || response.ContentLength > maxResponse || !identity(response.Header) || !oneType(response.Header, "text/event-stream") {
		fail(w, r.Context(), 502)
		return
	}
	unblock := context.AfterFunc(ctx, closeUpstream)
	defer unblock()
	if serveEvents(ctx, w, response.Body, flight.decode, flight.responseModel, id, stream) {
		attempt.Completed(nil)
	}
}

func (h *Handler) validate(raw []byte) (bool, error) {
	parsed, err := openaichat.ParseClientRequest(raw)
	if err != nil || parsed.Model() != h.model {
		return false, errInput
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false, errInput
	}
	for k := range fields {
		switch k {
		case "model", "messages", "stream", "reasoning_effort":
		default:
			return false, errInput
		}
	}
	if fields["reasoning_effort"] != nil {
		var s *string
		if json.Unmarshal(fields["reasoning_effort"], &s) != nil || s == nil {
			return false, errInput
		}
	}
	return bytes.Equal(bytes.TrimSpace(fields["stream"]), []byte("true")), nil
}

type event struct {
	kind, text, thought, finish string
	tools                       bool
	usage                       map[string]any
	status                      int
}
type decoder func(string, []byte) (event, error)

type flightPlan struct {
	url           string
	body          []byte
	decode        decoder
	responseModel string
}

func (h *Handler) prepare(ctx context.Context, raw []byte, ac Owner) (flightPlan, error) {
	// Keep the request-facing label on the legacy path. With a catalog,
	// mirror the pinned SOLO executor: response.model is the sent model.
	responseModel := h.model
	if h.owner.Provider == "trae" {
		p, err := personal.Bind(h.owner.Provider, ac.Provider)
		if err != nil {
			return flightPlan{}, err
		}
		url, _, err := p.Endpoints()
		if err != nil {
			return flightPlan{}, err
		}
		var target personal.Target
		if h.catalog != nil {
			target = h.catalog.personal
			responseModel = target.ConfigName
		} else {
			target, err = p.Resolve([5]json.RawMessage{}, h.model)
		}
		if err != nil {
			return flightPlan{}, err
		}
		body, err := p.PrepareText(target, raw)
		decode := func(name string, b []byte) (event, error) {
			e, err := p.DecodeEvent(name, b)
			return event{e.Type, e.Text, e.Reasoning, e.Finish, len(e.Calls) > 0, e.Usage, e.Status}, err
		}
		return flightPlan{url, body, decode, responseModel}, err
	}
	c, err := enterprise.Bind(enterpriseOwner(h.owner), enterpriseOwner(ac))
	if err != nil {
		return flightPlan{}, err
	}
	var cat enterprise.Catalog
	if h.catalog != nil {
		cat = h.catalog.enterprise
	} else {
		cat, err = c.Catalog(nil)
	}
	if err != nil {
		return flightPlan{}, err
	}
	input, err := enterpriseText(raw)
	if err != nil {
		return flightPlan{}, err
	}
	body, wireModel, err := c.EncodeWithModel(ctx, cat, h.model, input)
	if h.catalog != nil {
		responseModel = wireModel
	}
	decode := func(name string, b []byte) (event, error) {
		e, err := enterprise.DecodeEvent(name, b)
		return event{e.Type, e.Text, e.Reasoning, e.Finish, len(e.Tools) > 0, e.Usage, e.Status}, err
	}
	return flightPlan{enterprise.ChatURL, body, decode, responseModel}, err
}

// Use only the text subset, never interpret unnormalized user-supplied
// tool or multimodal fields as the enterprise codec's Prepared input.
func enterpriseText(raw []byte) (enterprise.Prepared, error) {
	var in struct {
		Messages  []map[string]json.RawMessage
		Reasoning string `json:"reasoning_effort"`
	}
	if json.Unmarshal(raw, &in) != nil || in.Messages == nil {
		return enterprise.Prepared{}, errInput
	}
	p := enterprise.Prepared{ReasoningEffort: in.Reasoning}
	for _, m := range in.Messages {
		for k := range m {
			if k != "role" && k != "content" && k != "name" {
				return p, errInput
			}
		}
		var role, content *string
		if json.Unmarshal(m["role"], &role) != nil || role == nil || json.Unmarshal(m["content"], &content) != nil || content == nil {
			return p, errInput
		}
		r := *role
		if r == "developer" {
			r = "system"
		}
		if r != "user" && r != "assistant" && r != "system" {
			return p, errInput
		}
		msg := map[string]any{"role": r, "content": []any{map[string]string{"type": "text", "text": *content}}}
		if v, ok := m["name"]; ok {
			var n *string
			if json.Unmarshal(v, &n) != nil || n == nil {
				return p, errInput
			}
			msg["name"] = *n
		}
		row, err := json.Marshal(msg)
		if err != nil {
			return p, err
		}
		p.Messages = append(p.Messages, row)
	}
	return p, nil
}
