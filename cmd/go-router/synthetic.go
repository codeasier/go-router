package main

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/nodeconfig"
	"github.com/codeasier/go-router/internal/server"
	"github.com/codeasier/go-router/internal/syntheticchat"
)

// Prepare the fixed peer and journal once, not per reload. A candidate's
// registry and routes are published together only after validation succeeds.
func prepareSynthetic(addr, dir string, config *localConfiguration, logger *slog.Logger, obs nodeObservability) (*server.Server, func(), error) {
	if config == nil {
		return nil, nil, errors.New("synthetic mode requires a local configuration")
	}
	srv, err := server.NewLocalSyntheticWithOptions(addr, http.HandlerFunc(config.serveActive), obs.inference())
	if err != nil {
		return nil, nil, err
	}
	journal, err := attemptlog.OpenWithOptions(dir, obs.journalOptions())
	if err != nil {
		return nil, nil, errors.New("synthetic journal unavailable")
	}
	peer, err := syntheticchat.StartLocal()
	if err != nil {
		journal.Close()
		return nil, nil, err
	}
	config.buildRoutes = func(snapshot *nodeconfig.Snapshot) (*compiledRoutes, error) {
		for _, b := range snapshot.ProviderBindings() {
			if b.CredentialRef != "" || b.HasModelPolicy {
				return nil, errInvalidLocalConfig
			}
		}
		registry := snapshot.Catalog()
		// Only canonical IDs are exposed in the directory, upstream reply and
		// journal. Do not publish a configured management credential in them.
		for _, m := range registry.List() {
			if config.containsConfigSecret(m.ID) {
				return nil, errInvalidLocalConfig
			}
		}
		routes, err := peer.Routes(registry, journal, func(o syntheticchat.Observation) {
			logger.Info("synthetic dispatch", "request_id", o.RequestID, "execution", o.Execution, "complete", o.Complete)
		})
		if err != nil {
			return nil, err
		}
		return &compiledRoutes{Handler: routes, ready: routes.Ready}, nil
	}
	return srv, func() {
		peer.Close()
		journal.Close()
	}, nil
}
