// Explicitly enabled, single-connection custom Embeddings serving mode.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/embeddingflight"
	"github.com/codeasier/go-router/internal/netpolicy"
	"github.com/codeasier/go-router/internal/server"
	"github.com/codeasier/go-router/internal/singlepilot"
)

type embeddingOptions struct {
	route   embeddingflight.Route
	journal string
	// allowPrivateUpstream permits a non-public upstream destination. It is a
	// development and test switch, never a default.
	allowPrivateUpstream bool
}

func (o *embeddingOptions) flags(f *flag.FlagSet) {
	f.StringVar(&o.route.Provider, "embeddings-provider", "", "custom Embeddings provider namespace; numeric loopback listener only")
	f.StringVar(&o.route.Model, "embeddings-model", "", "public model within that namespace")
	f.StringVar(&o.route.UpstreamModel, "embeddings-upstream-model", "", "optional upstream model, defaults to public model without namespace")
	f.StringVar(&o.route.ConnectionID, "embeddings-connection", "", "stable, nonsecret local Embeddings connection ID")
	f.StringVar(&o.route.BaseURL, "embeddings-base-url", "", "one trusted operator-selected HTTPS Embeddings base URL or endpoint")
	f.StringVar(&o.journal, "embeddings-journal", "", "existing private dispatch journal for Embeddings")
}

// Explicit blanks, incomplete configuration, and mixing serving modes must not
// silently select another listener or leave an advertised model unroutable.
func embeddingMode(f *flag.FlagSet) (bool, error) {
	var enabled, invalid, other bool
	f.Visit(func(v *flag.Flag) {
		if strings.HasPrefix(v.Name, "embeddings-") {
			enabled = true
			if v.Value.String() == "" {
				invalid = true
			}
		} else {
			switch v.Name {
			case "generic-chat-provider", "generic-chat-base-url", "generic-chat-models", "generic-chat-journal", "volce-chat-models", "chat-model-alias", "generic-chat-protocol", "chat-max-in-flight", "allow-private-upstreams":
				if v.Value.String() == "" {
					invalid = true
				}
			case "addr":
			default:
				other = true
			}
		}
	})
	if enabled && (invalid || other || f.NArg() != 0) {
		return false, errors.New("Embeddings requires nonempty options and can only be combined with fully configured generic Chat or native VolceAPI Chat")
	}
	return enabled, nil
}

type embeddingChatFlags struct {
	provider, models, base, journal string
	headersJSON                     *string
	volceModels                     string
	aliases                         []singlepilot.ChatAlias
	settings                        providerChatSettings
}

func prepareEmbeddings(addr string, o embeddingOptions, chat *embeddingChatFlags, obs nodeObservability) (*server.Server, func(), error) {
	if _, ok := os.LookupEnv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL"); ok {
		return nil, nil, errors.New("Embeddings does not support the generic Chat strict proxy")
	}
	if chat != nil && chat.volceModels != "" &&
		(chat.provider != "" || chat.models != "" || chat.base != "" || chat.headersJSON != nil) {
		return nil, nil, errors.New("Embeddings cannot combine generic and native VolceAPI Chat")
	}
	key := os.Getenv("GO_ROUTER_EMBEDDINGS_KEY")
	if o.journal == "" || key == "" || strings.Contains(o.route.BaseURL, key) {
		return nil, nil, errors.New("invalid Embeddings configuration or missing credential")
	}
	if o.route.UpstreamModel == "" {
		o.route.UpstreamModel = o.route.Model
	}
	// The endpoint is operator-supplied: refuse a non-public destination before
	// the journal is opened, and enforce the same policy again at dial time so
	// a name cannot be rebound to an internal address afterwards.
	policy := netpolicy.Policy{AllowPrivate: o.allowPrivateUpstream}
	if err := policy.CheckBaseURL(o.route.BaseURL); err != nil {
		return nil, nil, err
	}
	o.route.AllowPrivateUpstream = o.allowPrivateUpstream
	// The handler pins the HTTPS destination and never follows redirects.
	// Explicit transport: do not inherit proxies, replay POSTs, or decompress
	// unbounded responses. TLS uses normal hostname and system trust checking.
	tr := policy.Apply(&http.Transport{
		DisableCompression: true, DisableKeepAlives: true, MaxConnsPerHost: 16,
		TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
	}, &net.Dialer{Timeout: 5 * time.Second})
	j, err := attemptlog.OpenWithOptions(o.journal, obs.journalOptions())
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { tr.CloseIdleConnections(); _ = j.Close() }
	h, err := embeddingflight.New(o.route, key, tr, j, 30*time.Second, nil)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	type publicModel struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	embeddingID := o.route.Provider + "/" + o.route.Model
	models := []publicModel{{embeddingID, "model", o.route.Provider}}
	mux := http.NewServeMux()
	mux.Handle("/v1/embeddings", h)
	if chat != nil {
		// The held nonblocking journal lock also rejects filesystem aliases
		// of this directory. Never open the same log under two lane owners.
		if chat.journal == o.journal {
			cleanup()
			return nil, nil, errors.New("Chat and Embeddings require separate journals")
		}
		routes, closeChat, err := openProviderChat(chat.provider, chat.models, chat.base, chat.volceModels, "", "", "", chat.journal, chat.headersJSON, openCodeGoFlags{}, nil, false, chat.settings, obs, chat.aliases...)
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		closeEmbedding := cleanup
		cleanup = func() { closeChat(); closeEmbedding() }
		// Discovery projects the same canonical model IDs the built handlers
		// accept. Only the inference endpoints, not discovery, are delegated.
		chatKey := os.Getenv("GO_ROUTER_GENERIC_CHAT_KEY")
		if chat.volceModels != "" {
			chatKey = os.Getenv("GO_ROUTER_VOLCE_CHAT_KEY")
		}
		if strings.Contains(embeddingID, chatKey) || strings.Contains(o.route.ConnectionID, chatKey) || strings.Contains(o.route.UpstreamModel, chatKey) || strings.Contains(o.route.BaseURL, chatKey) || strings.Contains(chat.base, key) {
			cleanup()
			return nil, nil, errors.New("credential overlaps with route configuration")
		}
		for _, alias := range chat.aliases {
			if strings.Contains(alias.Name, key) {
				cleanup()
				return nil, nil, errors.New("credential overlaps with route configuration")
			}
		}
		for _, model := range routes.Models() {
			if model.ID == embeddingID {
				cleanup()
				return nil, nil, errors.New("duplicate qualified Chat and Embeddings model ID")
			}
			if strings.Contains(model.ID, key) {
				cleanup()
				return nil, nil, errors.New("credential overlaps with route configuration")
			}
			models = append(models, publicModel{model.ID, "model", model.ProviderID})
		}
		slices.SortFunc(models, func(a, b publicModel) int { return strings.Compare(a.ID, b.ID) })
		mux.Handle("POST /v1/chat/completions", routes)
		mux.Handle("POST /v1/responses", routes)
		mux.Handle("POST /v1/messages", routes)
	}
	respond := func(value any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		}
	}
	mux.HandleFunc("GET /v1/models", respond(map[string]any{"object": "list", "data": models}))
	mux.HandleFunc("GET /readyz", respond(map[string]bool{"ready": true}))
	s, err := server.NewLocalProviderWithOptions(addr, mux, obs.inference())
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return s, cleanup, nil
}
