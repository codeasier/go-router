// Explicitly enabled, single-connection custom Embeddings serving mode.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/embeddingflight"
	"github.com/codeasier/go-router/internal/server"
)

type embeddingOptions struct {
	route   embeddingflight.Route
	journal string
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
		} else if v.Name != "addr" {
			other = true
		}
	})
	if enabled && (invalid || other || f.NArg() != 0) {
		return false, errors.New("Embeddings requires nonempty options and cannot be combined with another serving mode")
	}
	return enabled, nil
}

func prepareEmbeddings(addr string, o embeddingOptions) (*server.Server, func(), error) {
	if _, ok := os.LookupEnv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL"); ok {
		return nil, nil, errors.New("Embeddings does not support the generic Chat strict proxy")
	}
	key := os.Getenv("GO_ROUTER_EMBEDDINGS_KEY")
	if o.journal == "" || key == "" || strings.Contains(o.route.BaseURL, key) {
		return nil, nil, errors.New("invalid Embeddings configuration or missing credential")
	}
	if o.route.UpstreamModel == "" {
		o.route.UpstreamModel = o.route.Model
	}
	// The handler pins the HTTPS destination and never follows redirects.
	// Explicit transport: do not inherit proxies, replay POSTs, or decompress
	// unbounded responses. TLS uses normal hostname and system trust checking.
	tr := &http.Transport{
		DialContext:        (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		DisableCompression: true, DisableKeepAlives: true, MaxConnsPerHost: 16,
		TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
	}
	j, err := attemptlog.Open(o.journal)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { tr.CloseIdleConnections(); _ = j.Close() }
	h, err := embeddingflight.New(o.route, key, tr, j, 30*time.Second, nil)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	model := map[string]string{"object": "model", "id": o.route.Provider + "/" + o.route.Model, "owned_by": o.route.Provider}
	mux := http.NewServeMux()
	mux.Handle("/v1/embeddings", h)
	respond := func(value any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		}
	}
	mux.HandleFunc("GET /v1/models", respond(map[string]any{"object": "list", "data": []map[string]string{model}}))
	mux.HandleFunc("GET /readyz", respond(map[string]bool{"ready": true}))
	s, err := server.NewLocalProvider(addr, mux)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return s, cleanup, nil
}
