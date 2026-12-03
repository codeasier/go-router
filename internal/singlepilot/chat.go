// Package singlepilot wires configured generic and native Chat connections into single-node inference.
package singlepilot

import (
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

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/openaichat"
	codec "github.com/codeasier/go-router/internal/protocol"
)

const maxBody = 256 << 10

type journal interface {
	RecordIntent(attemptlog.Intent) error
}

// Routes serves a validated Chat snapshot. Models returns the exact canonical
// routes handled by this instance, rather than re-parsing launch options.
type Routes interface {
	http.Handler
	Models() []catalog.Model
}

type routeSnapshot struct {
	handler  http.Handler
	registry *catalog.Registry
}

func (r *routeSnapshot) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.handler.ServeHTTP(w, req)
}

func (r *routeSnapshot) Models() []catalog.Model { return r.registry.List() }

// New serves one operator-configured Chat connection with an immutable catalog
// and no fallback or retry. The caller owns the listener and journal lifetime.
func New(provider string, names []string, baseURL, key string, log journal) (http.Handler, error) {
	return routes(provider, names, baseURL, key, log, chatTransport(), 30*time.Second)
}

// ChatOptions is an explicit operator snapshot. A nil value leaves its
// feature disabled; present-but-empty configuration is not a fallback.
type ChatOptions struct {
	StrictProxy      *string
	HeadersJSON      *string
	ModelAliases     []ChatAlias
	UpstreamProtocol string
	MaxInFlight      int
}

func (ChatOptions) String() string   { return "generic Chat options (redacted)" }
func (ChatOptions) GoString() string { return "generic Chat options (redacted)" }

// NewConfigured selects headers and transport for the same fixed Chat
// connection. No request, model or client header may modify these options.
func NewConfigured(provider string, names []string, baseURL, key string, log journal, options ChatOptions) (Routes, error) {
	c, err := GenericWithProtocol(provider, names, baseURL, key, options.UpstreamProtocol, options.HeadersJSON)
	if err != nil {
		return nil, err
	}
	var transport http.RoundTripper
	if options.StrictProxy != nil {
		proxy, err := strictProxyOrigin(*options.StrictProxy)
		if err != nil {
			return nil, err
		}
		transport = newStrictProxyTransport(proxy, strictProxySetupTimeout)
	} else {
		transport = chatTransport()
	}
	slots, err := admissionSlots(options.MaxInFlight)
	if err != nil {
		return nil, err
	}
	return connectionRoutesWithSlots(log, transport, 30*time.Second, options.ModelAliases, slots, c)
}

const (
	xiaomiProviderID     = "xiaomi-tokenplan"
	xiaomiLegacyProvider = "xiaomi-tokenplan-cn"
)

// Connection is an immutable operator-defined Chat connection.
type Connection struct {
	id, key            string
	openCodeConnection string
	xaiOAuth           *xaiOAuthBinding
	xaiResponses       bool
	models             []string
	aliases            []string
	headers            map[string]string
	baseURL, region    string
	upstreamProtocol   string
	prepare            func(string, *openaichat.ParsedRequest, []string) (*openaichat.Prepared, error)
}

func (Connection) String() string     { return "Chat connection (redacted)" }
func (c Connection) GoString() string { return c.String() }

// Generic builds a connection without optional outbound headers.
func Generic(provider string, names []string, baseURL, key string) (Connection, error) {
	return GenericConfigured(provider, names, baseURL, key, nil)
}

// GenericConfigured parses an operator header snapshot belonging exclusively
// to this fixed generic connection. Native connections cannot opt into it.
func GenericConfigured(provider string, names []string, baseURL, key string, headersJSON *string) (Connection, error) {
	return GenericWithProtocol(provider, names, baseURL, key, codec.Chat, headersJSON)
}

// GenericWithProtocol pins the connection's upstream independently of client input.
func GenericWithProtocol(provider string, names []string, baseURL, key, upstream string, headersJSON *string) (Connection, error) {
	if upstream == "" {
		upstream = codec.Chat
	}
	if upstream != codec.Chat && upstream != codec.Responses {
		return Connection{}, errors.New("generic upstream protocol must be chat or responses")
	}
	var headers map[string]string
	if headersJSON != nil {
		var err error
		headers, err = parseCustomHeaders(*headersJSON)
		if err != nil {
			return Connection{}, err
		}
	}
	switch strings.ToLower(provider) {
	case "openrouter", "volceapi", "xai", xiaomiProviderID, xiaomiLegacyProvider, "opencode-go", "minimax-code":
		return Connection{}, errors.New("reserved provider ID")
	}
	adapter, err := openaichat.New(baseURL)
	if err != nil {
		return Connection{}, err
	}
	return Connection{id: provider, key: key, models: append([]string(nil), names...), headers: headers, baseURL: strings.TrimSuffix(baseURL, "/"), upstreamProtocol: upstream, prepare: adapter.PrepareParsed}, nil
}

func Volce(names []string, key string) Connection {
	return Connection{id: "volceapi", key: key, models: append([]string(nil), names...), prepare: openaichat.PrepareVolceParsed}
}

func XAI(names []string, key string) Connection {
	return Connection{id: "xai", key: key, models: append([]string(nil), names...), prepare: openaichat.PrepareXAIParsed}
}

// XAIWithResponses opts the same fixed API-key connection into text Responses.
func XAIWithResponses(names []string, key string) Connection {
	c := XAI(names, key)
	c.xaiResponses = true
	return c
}

func Xiaomi(names []string, region, key string) (Connection, error) {
	if region != "" && region != "sgp" && region != "cn" && region != "ams" {
		return Connection{}, errors.New("invalid Xiaomi Chat region")
	}
	// The legacy suffix is a client model namespace, not a region override.
	return Connection{id: xiaomiProviderID, aliases: []string{xiaomiLegacyProvider}, key: key, region: region, models: append([]string(nil), names...), prepare: func(model string, input *openaichat.ParsedRequest, accept []string) (*openaichat.Prepared, error) {
		return openaichat.PrepareXiaomiParsed(region, model, input, accept)
	}}, nil
}

// OpenCodeGo configures a single API-key native Chat connection. Its stable,
// nonsecret identity seeds only connection-local fallback, not explicit client sessions.
func OpenCodeGo(connectionID string, names []string, key string) (Connection, error) {
	const provider = "opencode-go"
	if !attemptlog.ValidRouteIDs(provider, provider, connectionID) || strings.ContainsAny(connectionID, "/:") || strings.EqualFold(connectionID, provider) {
		return Connection{}, errors.New("invalid OpenCode Go connection ID")
	}
	for _, name := range names {
		if strings.EqualFold(connectionID, name) || !codec.KnownModel(provider, name) {
			return Connection{}, errors.New("invalid OpenCode Go Chat model or connection ID")
		}
	}
	return Connection{id: provider, openCodeConnection: connectionID, key: key, models: append([]string(nil), names...)}, nil
}

func (c Connection) connectionID() string {
	if c.xaiOAuth != nil {
		return c.xaiOAuth.key.Connection
	}
	if c.openCodeConnection != "" {
		return c.openCodeConnection
	}
	return c.id
}

// Keep the selected provider wrapper intact: OpenCode Go adds its dedicated
// session in NewRequest. All other adapters see only Accept, not ingress headers.
type preparedChat interface {
	BodyDigest() [sha256.Size]byte
	NewRequest(context.Context, string) (*http.Request, error)
	DecodeMedia(context.Context, *http.Response, func(string, []byte) error) (openaichat.Observation, error)
}

func (c Connection) prepareChat(model string, input *openaichat.ParsedRequest, headers http.Header, resolver *openaichat.OpenCodeGoSessionResolver) (preparedChat, error) {
	if c.xaiOAuth != nil {
		return c.xaiOAuth.prepare(model, input, headers.Values("Accept"))
	}
	if c.openCodeConnection != "" {
		session, err := resolver.Resolve(c.openCodeConnection, headers, input)
		if err != nil {
			return nil, err
		}
		return openaichat.PrepareOpenCodeGoParsed(model, input, headers.Values("Accept"), session)
	}
	return c.prepare(model, input, headers.Values("Accept"))
}

func NewConnections(log journal, connections ...Connection) (Routes, error) {
	return connectionRoutes(log, chatTransport(), 30*time.Second, connections...)
}

// NewConnectionsWithAliases adds a Chat-only lookup over immutable connections.
func NewConnectionsWithAliases(log journal, aliases []ChatAlias, connections ...Connection) (Routes, error) {
	return connectionRoutesWithAliases(log, chatTransport(), 30*time.Second, aliases, connections...)
}

type RouteOptions struct {
	MaxInFlight  int
	ModelAliases []ChatAlias
}

// NewConnectionsWithOptions shares one admission bound across all selected routes.
func NewConnectionsWithOptions(log journal, options RouteOptions, connections ...Connection) (Routes, error) {
	slots, err := admissionSlots(options.MaxInFlight)
	if err != nil {
		return nil, err
	}
	return connectionRoutesWithSlots(log, chatTransport(), 30*time.Second, options.ModelAliases, slots, connections...)
}

const DefaultMaxInFlight = 16
const MaxInFlightLimit = 16384

func admissionSlots(limit int) (chan struct{}, error) {
	if limit == 0 {
		limit = DefaultMaxInFlight
	}
	if limit < 1 || limit > MaxInFlightLimit {
		return nil, errors.New("invalid Chat admission limit")
	}
	return make(chan struct{}, limit), nil
}

func routes(provider string, names []string, baseURL, key string, log journal, transport http.RoundTripper, timeout time.Duration) (http.Handler, error) {
	c, err := Generic(provider, names, baseURL, key)
	if err != nil {
		return nil, err
	}
	return connectionRoutes(log, transport, timeout, c)
}

func connectionRoutes(log journal, transport http.RoundTripper, timeout time.Duration, connections ...Connection) (Routes, error) {
	return connectionRoutesWithAliases(log, transport, timeout, nil, connections...)
}

func connectionRoutesWithAliases(log journal, transport http.RoundTripper, timeout time.Duration, definitions []ChatAlias, connections ...Connection) (Routes, error) {
	return connectionRoutesWithSlots(log, transport, timeout, definitions, make(chan struct{}, DefaultMaxInFlight), connections...)
}

func connectionRoutesWithSlots(log journal, transport http.RoundTripper, timeout time.Duration, definitions []ChatAlias, slots chan struct{}, connections ...Connection) (Routes, error) {
	return configuredConnectionRoutes(log, transport, timeout, definitions, slots, nil, connections...)
}

func configuredConnectionRoutes(log journal, transport http.RoundTripper, timeout time.Duration, definitions []ChatAlias, slots chan struct{}, managedVolce map[string]catalog.ModelPolicy, connections ...Connection) (Routes, error) {
	if log == nil || transport == nil || len(connections) == 0 || len(connections) > 16 || timeout <= 0 {
		return nil, errors.New("invalid Chat connections")
	}
	specs := make([]catalog.ProviderSpec, 0, len(connections))
	byID := make(map[string]Connection, len(connections))
	var resolver *openaichat.OpenCodeGoSessionResolver
	usedConnectionIDs := make(map[string]bool, len(connections))
	for _, c := range connections {
		if c.xaiOAuth != nil && !c.validXAIOAuth() {
			return nil, errors.New("invalid xAI OAuth Chat connection")
		}
		cid := c.connectionID()
		if usedConnectionIDs[cid] {
			return nil, errors.New("duplicate Chat connection ID")
		}
		usedConnectionIDs[cid] = true
		if c.openCodeConnection != "" && resolver == nil {
			resolver = openaichat.NewOpenCodeGoSessionResolver()
		}
		if len(c.models) == 0 || len(c.models) > 128 || (c.prepare == nil && c.openCodeConnection == "" && c.xaiOAuth == nil) {
			return nil, errors.New("invalid Chat connection")
		}
		models := make([]catalog.ModelSpec, 0, len(c.models))
		parsed, err := openaichat.ParseClientRequest([]byte(`{"model":"startup"}`))
		if err != nil {
			return nil, err
		}
		for _, name := range c.models {
			id := c.id + "/" + name
			if !attemptlog.ValidRouteIDs(c.id, id, cid) {
				return nil, errors.New("configured Chat route ID cannot be recorded in the journal")
			}
			for _, candidate := range connections {
				if candidate.key != "" && (strings.Contains(id, candidate.key) || strings.Contains(cid, candidate.key)) {
					return nil, errors.New("provider credential overlaps with a model or connection ID")
				}
			}
			var probe preparedChat
			if c.upstreamProtocol == codec.Responses || c.openCodeConnection != "" && !openaichat.OpenCodeGoChatModel(name) {
				raw, _ := json.Marshal(map[string]any{"model": "startup", "messages": []any{map[string]string{"role": "user", "content": "startup"}}, "stream": false})
				input, _ := openaichat.ParseClientRequest(raw)
				probe, _, err = c.prepareProtocol(context.Background(), name, codec.Chat, raw, input, http.Header{"Accept": {"application/json"}, "X-Session-Id": {"startup"}}, resolver)
			} else {
				probe, err = c.prepareChat(name, parsed, http.Header{"Accept": {"application/json"}, "X-Session-Id": {"startup"}}, resolver)
			}
			if err != nil {
				return nil, err
			}
			// Static secrets are validated at startup. OAuth routes prepare the
			// fixed provider plan but may not touch the credential store here.
			if c.xaiOAuth == nil {
				if _, err = probe.NewRequest(context.Background(), c.key); err != nil {
					return nil, err
				}
			}
			models = append(models, catalog.ModelSpec{ID: name, Policy: managedVolce[name]})
		}
		specs = append(specs, catalog.ProviderSpec{ID: c.id, Aliases: c.aliases, Transport: "provider-chat", Models: models})
		byID[c.id] = c
	}
	registry, err := catalog.New(specs)
	if err != nil {
		return nil, err
	}
	aliases, err := validateChatAliases(registry, definitions, connections)
	if err != nil {
		return nil, err
	}
	type listedModel struct {
		ID              string `json:"id"`
		Object          string `json:"object"`
		OwnedBy         string `json:"owned_by"`
		Protocol        string `json:"protocol,omitempty"`
		ContextWindow   int    `json:"context_window,omitempty"`
		MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
	}
	models := make([]listedModel, 0)
	for _, m := range registry.List() {
		entry := listedModel{ID: m.ID, Object: "model", OwnedBy: m.ProviderID}
		if managedVolce != nil {
			entry.Protocol = m.Policy.ProtocolSetting()
			entry.ContextWindow, entry.MaxOutputTokens = m.Policy.ContextWindow, m.Policy.MaxOutputTokens
		}
		models = append(models, entry)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]bool{"ready": true})
	})
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]any{"object": "list", "data": models})
	})
	dispatch := func(w http.ResponseWriter, r *http.Request) {
		var protocol string
		switch r.URL.EscapedPath() {
		case "/v1/chat/completions":
			protocol = catalog.ProtocolChat
		case "/v1/responses":
			protocol = catalog.ProtocolResponses
		case "/v1/messages":
			protocol = catalog.ProtocolMessages
		default:
			reject(w, 404, "unknown route")
			return
		}
		native := protocol != catalog.ProtocolChat
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 || r.URL.RawQuery != "" || r.URL.ForceQuery {
			reject(w, 400, "invalid Chat request")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			reject(w, 503, "inference capacity reached")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			var size *http.MaxBytesError
			if errors.As(err, &size) {
				reject(w, 413, "Chat body too large")
			} else {
				reject(w, 400, "invalid Chat body")
			}
			return
		}
		// Check structure before lookup, then apply the real route's model and
		// stream negotiation once, before recording intent or dispatching.
		parse := openaichat.ParseClientRequest
		if native {
			parse = openaichat.ParseVolceNative
		}
		input, err := parse(body)
		if err != nil {
			reject(w, 400, "invalid Chat body")
			return
		}
		model, aliased := aliases[input.Model()]
		if protocol != catalog.ProtocolChat || !aliased {
			model, err = registry.Lookup(input.Model())
			if err != nil {
				reject(w, 404, "unknown model")
				return
			}
		}
		connection := byID[model.ProviderID]
		target := protocol
		if managedVolce != nil {
			target = model.Policy.TargetProtocol(protocol)
		}
		var request preparedChat
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		if managedVolce != nil {
			request, err = openaichat.PrepareVolceConverted(ctx, model.Name, protocol, target, body, input, model.Policy, r.Header)
		} else if protocol == catalog.ProtocolResponses && connection.xaiResponses {
			input, err = openaichat.ParseXAIResponses(body)
			if err != nil {
				reject(w, 400, "invalid Responses body")
				return
			}
			request, err = openaichat.PrepareXAIResponses(model.Name, input, r.Header.Values("Accept"))
		} else if native || connection.upstreamProtocol == codec.Responses || connection.openCodeConnection != "" && !openaichat.OpenCodeGoChatModel(model.Name) {
			request, target, err = connection.prepareProtocol(ctx, model.Name, protocol, body, input, r.Header, resolver)
		} else {
			request, err = connection.prepareChat(model.Name, input, r.Header, resolver)
		}
		if err != nil {
			reject(w, 400, "invalid Chat body")
			return
		}
		converted := target != protocol
		var nonce [16]byte
		if _, err = rand.Read(nonce[:]); err != nil {
			reject(w, 503, "could not allocate request ID")
			return
		}
		id := hex.EncodeToString(nonce[:])
		if ctx.Err() != nil {
			return
		}
		if err = log.RecordIntent(attemptlog.Intent{RequestID: id, AttemptID: id, Provider: model.ProviderID,
			Model: model.ID, ConnectionID: connection.connectionID(), Operation: target, BodyDigest: request.BodyDigest()}); err != nil {
			reject(w, 503, "dispatch journal unavailable")
			return
		}
		if ctx.Err() != nil {
			return
		}
		outbound, err := connection.newOutbound(ctx, request)
		if err != nil {
			if ctx.Err() == nil {
				reject(w, 503, "upstream configuration unavailable")
			} else {
				upstreamFailure(w, ctx, err)
			}
			return
		}
		// Apply only the selected route's operator snapshot, only to its
		// origin request. Native routes have no generic header snapshot;
		// the transport never consumes it as CONNECT headers either.
		for name, value := range connection.headers {
			outbound.Header.Set(name, value)
		}
		outbound.Header.Set("Accept-Encoding", "identity")
		if ctx.Err() != nil {
			return
		}
		response, err := transport.RoundTrip(outbound)
		if err != nil {
			upstreamFailure(w, ctx, err)
			return
		}
		started := false
		observation, err := request.DecodeMedia(ctx, response, func(media string, data []byte) error {
			if !started {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", media)
				started = true
			}
			if _, err := w.Write(data); err != nil {
				return err
			}
			if media == "text/event-stream" {
				return http.NewResponseController(w).Flush()
			}
			return nil
		})
		if err != nil && started && (managedVolce != nil || converted || connection.upstreamProtocol == codec.Responses) {
			// Never report a partial native stream as a clean HTTP completion.
			panic(http.ErrAbortHandler)
		}
		if err != nil && !started {
			if ctx.Err() == nil && errors.Is(err, openaichat.ErrHTTPStatus) {
				switch {
				case observation.HTTPStatus == http.StatusTooManyRequests:
					reject(w, http.StatusTooManyRequests, "upstream rate limited")
					return
				case managedVolce != nil && (observation.HTTPStatus == http.StatusBadRequest ||
					observation.HTTPStatus == http.StatusNotFound || observation.HTTPStatus == http.StatusUnprocessableEntity):
					reject(w, observation.HTTPStatus, "upstream rejected this request for the configured model and protocol")
					return
				case connection.openCodeConnection != "" && observation.HTTPStatus == http.StatusBadRequest:
					// Keep the native request-error classification, not the
					// provider's body, headers, or a new dispatch attempt.
					reject(w, http.StatusBadRequest, "upstream rejected Chat request")
					return
				}
			}
			upstreamFailure(w, ctx, err)
		}
		// An interrupted stream ends without a fabricated [DONE] or a second call.
	}
	mux.HandleFunc("POST /v1/chat/completions", dispatch)
	mux.HandleFunc("POST /v1/responses", dispatch)
	mux.HandleFunc("POST /v1/messages", dispatch)
	return &routeSnapshot{handler: mux, registry: registry}, nil
}

func reply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func reject(w http.ResponseWriter, status int, message string) {
	reply(w, status, map[string]any{"error": map[string]string{"message": message}})
}

func upstreamFailure(w http.ResponseWriter, ctx context.Context, err error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	var timeout interface{ Timeout() bool }
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		reject(w, 504, "upstream timeout")
		return
	}
	reject(w, 502, "invalid upstream response")
}
