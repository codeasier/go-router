package singlepilot

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/netpolicy"
	"github.com/codeasier/go-router/internal/openaichat"
)

// ManagedVolce returns a snapshot compiler for a single locally bound VolceAPI
// credential. All generations share the same transport and admission slots.
// Compiling never sends a request or records an intent.
func ManagedVolce(key string, log journal) (func([]catalog.Model) (Routes, error), error) {
	return ManagedVolceWithOptions(key, log, RouteOptions{})
}

func ManagedVolceWithOptions(key string, log journal, options RouteOptions) (func([]catalog.Model) (Routes, error), error) {
	if log == nil {
		return nil, errors.New("managed VolceAPI requires a dispatch journal")
	}
	input, err := openaichat.ParseClientRequest([]byte(`{"model":"startup"}`))
	if err != nil {
		return nil, err
	}
	probe, err := openaichat.PrepareVolceParsed("startup", input, nil)
	if err != nil {
		return nil, err
	}
	if _, err := probe.NewRequest(context.Background(), key); err != nil {
		return nil, err
	}
	slots, err := admissionSlots(options.MaxInFlight)
	if err != nil || len(options.ModelAliases) != 0 || len(options.Combos) != 0 || options.Observe != nil {
		return nil, errors.New("invalid managed VolceAPI route options")
	}
	return managedVolceCompiler(key, log, chatTransport(netpolicy.Policy{AllowPrivate: options.AllowPrivateUpstream}), slots), nil
}

func managedVolceCompiler(key string, log journal, transport http.RoundTripper, slots chan struct{}) func([]catalog.Model) (Routes, error) {
	return func(models []catalog.Model) (Routes, error) {
		if len(models) == 0 {
			return emptyVolceRoutes(), nil
		}
		names := make([]string, 0, len(models))
		policies := make(map[string]catalog.ModelPolicy, len(models))
		for _, m := range models {
			names = append(names, m.Name)
			policies[m.Name] = m.Policy
		}
		return configuredConnectionRoutes(log, transport, 30*time.Second, nil, slots, policies, Volce(names, key))
	}
}

func emptyVolceRoutes() Routes {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusServiceUnavailable, map[string]bool{"ready": false})
	})
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		reject(w, r.Context(), http.StatusNotFound, "unknown model")
	})
	return &routeSnapshot{handler: mux, registry: &catalog.Registry{}}
}
