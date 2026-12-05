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
	"slices"
	"strings"
	"time"

	"github.com/codeasier/go-router/internal/apierr"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/dispatcher"
	"github.com/codeasier/go-router/internal/netpolicy"
	"github.com/codeasier/go-router/internal/observability"
	"github.com/codeasier/go-router/internal/openaichat"
	codec "github.com/codeasier/go-router/internal/protocol"
	"github.com/codeasier/go-router/internal/routing"
)

const maxBody = 256 << 10

type journal interface {
	dispatcher.Log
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
	configured, err := NewConfigured(provider, names, baseURL, key, log, ChatOptions{})
	if err != nil {
		return nil, err
	}
	return configured, nil
}

// ChatOptions is an explicit operator snapshot. A nil value leaves its
// feature disabled; present-but-empty configuration is not a fallback.
type ChatOptions struct {
	StrictProxy      *string
	HeadersJSON      *string
	ModelAliases     []ChatAlias
	UpstreamProtocol string
	MaxInFlight      int
	// AllowPrivateUpstream permits a loopback, private, link-local, shared,
	// reserved or multicast upstream. It exists for local development and
	// tests; the default refuses every non-public destination.
	AllowPrivateUpstream bool
}

func (ChatOptions) String() string   { return "generic Chat options (redacted)" }
func (ChatOptions) GoString() string { return "generic Chat options (redacted)" }

// NewConfigured selects headers and transport for the same fixed Chat
// connection. No request, model or client header may modify these options.
func NewConfigured(provider string, names []string, baseURL, key string, log journal, options ChatOptions) (Routes, error) {
	// The upstream is operator-supplied, so its destination is checked before
	// anything is opened. A strict proxy resolves the upstream itself, which is
	// why this check must not depend on the transport.
	policy := netpolicy.Policy{AllowPrivate: options.AllowPrivateUpstream}
	if err := policy.CheckBaseURL(baseURL); err != nil {
		return nil, err
	}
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
		transport = chatTransport(policy)
	}
	slots, err := admissionSlots(options.MaxInFlight)
	if err != nil {
		return nil, err
	}
	return routedConnectionRoutes(log, transport, 30*time.Second, options.ModelAliases, slots, nil, RouteOptions{ModelAliases: options.ModelAliases}, c)
}

const (
	xiaomiProviderID     = "xiaomi-tokenplan"
	xiaomiLegacyProvider = "xiaomi-tokenplan-cn"
)

// Connection is an immutable operator-defined Chat connection.
type Connection struct {
	id, key            string
	connection         string // explicit nonsecret connection ID; empty keeps the provider ID
	openCodeConnection string
	xaiOAuth           *xaiOAuthBinding
	xaiResponses       bool
	models             []string
	aliases            []string
	headers            map[string]string
	baseURL, region    string
	upstreamProtocol   string
	priority           uint32 // fill-first order among a model's connections; 0 is unset
	disabled           bool   // ineligible in this snapshot; still validated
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
	switch {
	case c.connection != "":
		return c.connection
	case c.xaiOAuth != nil:
		return c.xaiOAuth.key.Connection
	case c.openCodeConnection != "":
		return c.openCodeConnection
	}
	return c.id
}

// GenericConnection is GenericWithProtocol plus an explicit nonsecret
// connection ID, so one provider namespace can own several operator-selected
// connections (accounts) in a single instance. The ID is recorded in every
// attempt and must be unique across the instance; it is never a credential.
func GenericConnection(provider, connectionID string, names []string, baseURL, key, upstream string, headersJSON *string) (Connection, error) {
	c, err := GenericWithProtocol(provider, names, baseURL, key, upstream, headersJSON)
	if err != nil {
		return Connection{}, err
	}
	if !attemptlog.ValidRouteIDs(provider, provider, connectionID) {
		return Connection{}, errors.New("invalid generic Chat connection ID")
	}
	c.connection = connectionID
	return c, nil
}

// Scheduled returns a copy with explicit fill-first priority and eligibility.
// Priority is only required, and only compared, when a model has more than one
// connection: smaller values are attempted first and equal active priorities
// are rejected at startup. It selects nothing by itself and reads no state.
func (c Connection) Scheduled(priority uint32, active bool) (Connection, error) {
	if c.id == "" {
		return Connection{}, errors.New("invalid Chat connection")
	}
	c.priority, c.disabled = priority, !active
	return c, nil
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
	return connectionRoutes(log, chatTransport(netpolicy.Policy{}), 30*time.Second, connections...)
}

// NewConnectionsWithAliases adds a Chat-only lookup over immutable connections.
func NewConnectionsWithAliases(log journal, aliases []ChatAlias, connections ...Connection) (Routes, error) {
	return connectionRoutesWithAliases(log, chatTransport(netpolicy.Policy{}), 30*time.Second, aliases, connections...)
}

// RouteOptions is an immutable operator snapshot. Combos publish ordered
// target lists; Observe, if set, receives one nonblocking per-request summary
// of durable attempt facts and must be concurrency-safe. Observe is not
// settlement and must not retry, schedule or mutate routing state.
type RouteOptions struct {
	MaxInFlight  int
	ModelAliases []ChatAlias
	Combos       []routing.Combo
	Observe      func(routing.Summary)
	// AllowPrivateUpstream permits a non-public upstream destination. Native
	// connections use fixed public providers, so this only matters when an
	// operator-supplied generic connection shares the snapshot.
	AllowPrivateUpstream bool
}

// NewConnectionsWithOptions shares one admission bound across all selected routes.
func NewConnectionsWithOptions(log journal, options RouteOptions, connections ...Connection) (Routes, error) {
	slots, err := admissionSlots(options.MaxInFlight)
	if err != nil {
		return nil, err
	}
	return routedConnectionRoutes(log, chatTransport(netpolicy.Policy{AllowPrivate: options.AllowPrivateUpstream}), 30*time.Second, options.ModelAliases, slots, nil, options, connections...)
}

const DefaultMaxInFlight = 16
const MaxInFlightLimit = 16384

// maxChatConnections bounds one instance's operator snapshot. Routing itself
// bounds the per-request plan; this bounds startup validation and probing.
const maxChatConnections = 64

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
	return routedConnectionRoutes(log, transport, timeout, definitions, slots, nil, RouteOptions{ModelAliases: definitions}, connections...)
}

func configuredConnectionRoutes(log journal, transport http.RoundTripper, timeout time.Duration, definitions []ChatAlias, slots chan struct{}, managedVolce map[string]catalog.ModelPolicy, connections ...Connection) (Routes, error) {
	return routedConnectionRoutes(log, transport, timeout, definitions, slots, managedVolce, RouteOptions{ModelAliases: definitions}, connections...)
}

type routeKey struct{ provider, connection string }

// routedConnectionRoutes compiles one immutable routing snapshot: a catalog
// namespace per provider, a journal-unique connection ID per connection, and
// optional combos over canonical model IDs. Compiling never sends a request,
// reads a credential store or records an intent.
func routedConnectionRoutes(log journal, transport http.RoundTripper, timeout time.Duration, definitions []ChatAlias, slots chan struct{}, managedVolce map[string]catalog.ModelPolicy, options RouteOptions, connections ...Connection) (Routes, error) {
	if log == nil || transport == nil || len(connections) == 0 || len(connections) > maxChatConnections || timeout <= 0 {
		return nil, errors.New("invalid Chat connections")
	}
	type providerGroup struct {
		spec      catalog.ProviderSpec
		modelSeen map[string]bool
		aliasSeen map[string]bool
		oauth     bool
		count     int
	}
	var order []string
	groups := make(map[string]*providerGroup, len(connections))
	byRoute := make(map[routeKey]Connection, len(connections))
	var routes []routing.Route
	var resolver *openaichat.OpenCodeGoSessionResolver
	usedConnectionIDs := make(map[string]bool, len(connections))
	parsed, err := openaichat.ParseClientRequest([]byte(`{"model":"startup"}`))
	if err != nil {
		return nil, err
	}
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
		group := groups[c.id]
		if group == nil {
			group = &providerGroup{spec: catalog.ProviderSpec{ID: c.id, Transport: "provider-chat"}, modelSeen: map[string]bool{}, aliasSeen: map[string]bool{}}
			groups[c.id] = group
			order = append(order, c.id)
		}
		// Several connections may share one provider namespace only when they
		// use the same credential mode. Mixing an OAuth binding with a static
		// key keeps the namespace ambiguous and fails closed.
		if group.count > 0 && group.oauth != (c.xaiOAuth != nil) {
			return nil, errors.New("ambiguous dual-mode Chat provider")
		}
		group.oauth, group.count = c.xaiOAuth != nil, group.count+1
		for _, alias := range c.aliases {
			if !group.aliasSeen[alias] {
				group.aliasSeen[alias] = true
				group.spec.Aliases = append(group.spec.Aliases, alias)
			}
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
			if !group.modelSeen[name] {
				group.modelSeen[name] = true
				group.spec.Models = append(group.spec.Models, catalog.ModelSpec{ID: name, Policy: managedVolce[name]})
			}
			routes = append(routes, routing.Route{Provider: c.id, Model: id, ConnectionID: cid, Priority: c.priority, Active: !c.disabled})
			byRoute[routeKey{c.id, cid}] = c
		}
	}
	specs := make([]catalog.ProviderSpec, 0, len(order))
	for _, id := range order {
		specs = append(specs, groups[id].spec)
	}
	registry, err := catalog.New(specs)
	if err != nil {
		return nil, err
	}
	aliases, err := validateChatAliases(registry, definitions, connections)
	if err != nil {
		return nil, err
	}
	if err := routing.Validate(routes, options.Combos); err != nil {
		return nil, err
	}
	comboNames := make(map[string]bool, len(options.Combos))
	for _, combo := range options.Combos {
		if _, err := registry.LookupProvider(combo.Name); err == nil {
			return nil, errors.New("combo name collides with a provider")
		}
		if _, err := registry.Lookup(combo.Name); err == nil {
			return nil, errors.New("combo name collides with a model")
		}
		if _, exists := aliases[combo.Name]; exists {
			return nil, errors.New("combo name collides with a Chat alias")
		}
		comboNames[combo.Name] = true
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
	// Combos are routable names, not upstream models: list them so clients can
	// select one, and never advertise them as a provider's model.
	comboIDs := make([]string, 0, len(options.Combos))
	for _, combo := range options.Combos {
		comboIDs = append(comboIDs, combo.Name)
	}
	slices.Sort(comboIDs)
	for _, name := range comboIDs {
		models = append(models, listedModel{ID: name, Object: "model", OwnedBy: "combo"})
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
			reject(w, r.Context(), 404, "unknown route")
			return
		}
		native := protocol != catalog.ProtocolChat
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 || r.URL.RawQuery != "" || r.URL.ForceQuery {
			reject(w, r.Context(), 400, "invalid Chat request")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			reject(w, r.Context(), 503, "inference capacity reached")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			var size *http.MaxBytesError
			if errors.As(err, &size) {
				reject(w, r.Context(), 413, "Chat body too large")
			} else {
				reject(w, r.Context(), 400, "invalid Chat body")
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
			reject(w, r.Context(), 400, "invalid Chat body")
			return
		}
		// Resolve the published name to an ordered attempt plan. Aliases stay
		// Chat-only; combos and canonical models resolve on every protocol.
		var plan []routing.Route
		if model, aliased := aliases[input.Model()]; aliased && protocol == catalog.ProtocolChat {
			plan, err = routing.Resolve(model.ID, routes, options.Combos)
		} else if comboNames[input.Model()] {
			plan, err = routing.Resolve(input.Model(), routes, options.Combos)
		} else {
			model, lookupErr := registry.Lookup(input.Model())
			if lookupErr != nil {
				reject(w, r.Context(), 404, "unknown model")
				return
			}
			plan, err = routing.Resolve(model.ID, routes, options.Combos)
		}
		if err != nil || len(plan) == 0 {
			reject(w, r.Context(), 404, "unknown model")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		var facts []routing.Fact
		if options.Observe != nil {
			defer func() { options.Observe(routing.Summarize(facts)) }()
		}
		wrote, dispatched := false, false
		var last attemptlog.Execution
		for _, route := range plan {
			connection, known := byRoute[routeKey{route.Provider, route.ConnectionID}]
			model, lookupErr := registry.Lookup(route.Model)
			if !known || lookupErr != nil {
				reject(w, r.Context(), 503, "route configuration unavailable")
				return
			}
			// Each target negotiates its own model, protocol and session from
			// the same validated client body, before recording any intent.
			attemptInput := input
			target := protocol
			if managedVolce != nil {
				target = model.Policy.TargetProtocol(protocol)
			}
			var request preparedChat
			var prepareErr error
			switch {
			case managedVolce != nil:
				request, prepareErr = openaichat.PrepareVolceConverted(ctx, model.Name, protocol, target, body, attemptInput, model.Policy, r.Header)
			case protocol == catalog.ProtocolResponses && connection.xaiResponses:
				attemptInput, prepareErr = openaichat.ParseXAIResponses(body)
				if prepareErr == nil {
					request, prepareErr = openaichat.PrepareXAIResponses(model.Name, attemptInput, r.Header.Values("Accept"))
				}
			case native || connection.upstreamProtocol == codec.Responses || connection.openCodeConnection != "" && !openaichat.OpenCodeGoChatModel(model.Name):
				request, target, prepareErr = connection.prepareProtocol(ctx, model.Name, protocol, body, attemptInput, r.Header, resolver)
			default:
				request, prepareErr = connection.prepareChat(model.Name, attemptInput, r.Header, resolver)
			}
			if prepareErr != nil {
				// Nothing was recorded or sent for this target. A later target
				// may still express the same request; if none can, the request
				// is reported as an invalid body below.
				continue
			}
			converted := target != protocol
			var nonce [16]byte
			if _, err = rand.Read(nonce[:]); err != nil {
				reject(w, r.Context(), 503, "could not allocate request ID")
				return
			}
			attemptID := hex.EncodeToString(nonce[:])
			// One request may attempt several targets. The request ID stays the
			// node's own identifier for the whole chain so logs and journal
			// records correlate, while every attempt keeps a unique ID. Without a
			// request-scoped identifier (a handler built outside the instrumented
			// listener) both stay the same, as before.
			requestID := observability.RequestID(r.Context())
			if requestID == "" {
				requestID = attemptID
			}
			if ctx.Err() != nil {
				return
			}
			attempt, err := dispatcher.Begin(ctx, log, attemptlog.Intent{RequestID: requestID, AttemptID: attemptID, Provider: model.ProviderID,
				Model: model.ID, ConnectionID: connection.connectionID(), Operation: target, BodyDigest: request.BodyDigest()})
			if err != nil {
				reject(w, r.Context(), 503, "dispatch journal unavailable")
				return
			}
			dispatched = true
			// One attempt, one final observation: every exit below persists it,
			// and a failed required write aborts the response instead of ending
			// it cleanly. Continuing to another target requires proof that this
			// attempt did not execute.
			next := func() bool {
				defer func() {
					if attempt.Finish() != nil {
						panic(http.ErrAbortHandler)
					}
					facts = append(facts, routing.Fact{Provider: model.ProviderID, Model: model.ID, ConnectionID: connection.connectionID(), Outcome: attempt.Outcome()})
				}()
				if ctx.Err() != nil {
					return false
				}
				outbound, err := connection.newOutbound(ctx, request)
				if err != nil {
					if ctx.Err() != nil {
						upstreamFailure(w, ctx, err)
						return false
					}
					// Credential or setup failure before the executor: this
					// attempt provably sent nothing.
					return !wrote
				}
				// Apply only the selected route's operator snapshot, only to its
				// origin request. Native routes have no generic header snapshot;
				// the transport never consumes it as CONNECT headers either.
				for name, value := range connection.headers {
					outbound.Header.Set(name, value)
				}
				outbound.Header.Set("Accept-Encoding", "identity")
				if ctx.Err() != nil {
					return false
				}
				response, err := attempt.RoundTrip(transport, outbound)
				if err != nil {
					if errors.Is(err, attemptlog.ErrInvalid) || errors.Is(err, dispatcher.ErrState) {
						reject(w, r.Context(), 503, "upstream configuration unavailable")
						return false
					}
					if dispatcher.FallbackAllowed(attempt.Outcome().Execution) && !wrote && ctx.Err() == nil {
						return true
					}
					if attempt.Outcome().Execution == attemptlog.RejectedWithoutExecution && ctx.Err() == nil {
						reject(w, r.Context(), http.StatusBadGateway, "upstream rejected this request without execution")
						return false
					}
					upstreamFailure(w, ctx, err)
					return false
				}
				started := false
				streamed := false
				observation, err := request.DecodeMedia(ctx, response, func(media string, data []byte) error {
					if !started {
						w.Header().Set("Cache-Control", "no-store")
						w.Header().Set("Content-Type", media)
						started = true
						streamed = media == "text/event-stream"
						wrote = true
					}
					if _, err := w.Write(data); err != nil {
						return err
					}
					if media == "text/event-stream" {
						return http.NewResponseController(w).Flush()
					}
					return nil
				})
				if err == nil && observation.Complete {
					usage := dispatcher.ChatUsage(observation.Usage, observation.UsageDetails)
					if usage == nil {
						usage = dispatcher.MessagesUsage(observation.MessagesUsage)
					}
					attempt.Completed(usage)
				}
				if err != nil && started && (managedVolce != nil || converted || connection.upstreamProtocol == codec.Responses) {
					// Never report a partial native stream as a clean HTTP completion.
					panic(http.ErrAbortHandler)
				}
				if err != nil && started {
					// The remaining lane already committed frames to a Chat
					// client. Ending it cleanly would let that client read a
					// truncated stream as a completed response, so the stream
					// ends with one identified error event and never a
					// fabricated [DONE].
					reportStreamFailure(w, r.Context(), streamed, err)
					return false
				}
				if err != nil && !started {
					if ctx.Err() == nil && errors.Is(err, openaichat.ErrHTTPStatus) {
						switch {
						case observation.HTTPStatus == http.StatusTooManyRequests:
							reject(w, r.Context(), http.StatusTooManyRequests, "upstream rate limited")
							return false
						case managedVolce != nil && (observation.HTTPStatus == http.StatusBadRequest ||
							observation.HTTPStatus == http.StatusNotFound || observation.HTTPStatus == http.StatusUnprocessableEntity):
							reject(w, r.Context(), observation.HTTPStatus, "upstream rejected this request for the configured model and protocol")
							return false
						case connection.openCodeConnection != "" && observation.HTTPStatus == http.StatusBadRequest:
							// Keep the native request-error classification, not the
							// provider's body, headers, or a new dispatch attempt.
							reject(w, r.Context(), http.StatusBadRequest, "upstream rejected Chat request")
							return false
						}
					}
					upstreamFailure(w, ctx, err)
				}
				// A completed, interrupted or unclassified attempt may have
				// executed: never continue to another target, and never
				// fabricate a [DONE] for an interrupted stream.
				return false
			}()
			last = attempt.Outcome().Execution
			if !next {
				return
			}
		}
		if !dispatched {
			reject(w, r.Context(), 400, "invalid Chat body")
			return
		}
		if last == attemptlog.RejectedWithoutExecution {
			reject(w, r.Context(), http.StatusBadGateway, "upstream rejected this request without execution")
			return
		}
		reject(w, r.Context(), http.StatusServiceUnavailable, "upstream configuration unavailable")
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

func reject(w http.ResponseWriter, ctx context.Context, status int, message string) {
	reply(w, status, map[string]any{"error": apierr.Detail(ctx, map[string]string{"message": message})})
}

func upstreamFailure(w http.ResponseWriter, ctx context.Context, err error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	var timeout interface{ Timeout() bool }
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		reject(w, ctx, 504, "upstream timeout")
		return
	}
	reject(w, ctx, 502, "invalid upstream response")
}

// reportStreamFailure ends an interrupted Chat stream with one identified SSE
// error event. It writes nothing when the committed media was not an event
// stream, when the client is already gone, or when the failure was delivering
// bytes to that client. The event carries a fixed code and message: an upstream
// body, status or header is never forwarded, and no terminal frame is invented.
func reportStreamFailure(w http.ResponseWriter, clientCtx context.Context, streamed bool, err error) {
	if !streamed || clientCtx.Err() != nil || errors.Is(err, openaichat.ErrDelivery) {
		return
	}
	code, message := "invalid_upstream_response", "invalid upstream response"
	switch {
	case errors.Is(err, openaichat.ErrUpstreamError):
		code, message = "upstream_error", "upstream reported an error during the stream"
	case errors.Is(err, openaichat.ErrIncompleteSSE):
		code, message = "incomplete_upstream_stream", "upstream stream did not complete"
	}
	if _, writeErr := w.Write(apierr.Frame("error", apierr.Object(clientCtx,
		apierr.Pair("code", code), apierr.Pair("message", message)))); writeErr != nil {
		return
	}
	_ = http.NewResponseController(w).Flush()
}
