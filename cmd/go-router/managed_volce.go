package main

import (
	"net/http"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/nodeconfig"
	"github.com/codeasier/go-router/internal/server"
	"github.com/codeasier/go-router/internal/singlepilot"
)

const (
	volceProvider  = "volceapi"
	volceTransport = "volce-chat"
	volceRef       = "local-volceapi"
)

func prepareManagedVolce(addr, dir string, config *localConfiguration, maxInFlight int, obs nodeObservability) (*server.Server, func(), error) {
	srv, err := server.NewLocalProviderWithOptions(addr, http.HandlerFunc(config.serveActive), obs.inference())
	if err != nil {
		return nil, nil, err
	}
	journal, err := attemptlog.OpenWithOptions(dir, obs.journalOptions())
	if err != nil {
		return nil, nil, err
	}
	compile, err := singlepilot.ManagedVolceWithOptions(config.providerKey, journal, singlepilot.RouteOptions{MaxInFlight: maxInFlight})
	if err != nil {
		journal.Close()
		return nil, nil, err
	}
	config.buildRoutes = func(snapshot *nodeconfig.Snapshot) (*compiledRoutes, error) {
		models, err := config.managedVolceModels(snapshot)
		if err != nil {
			return nil, err
		}
		routes, err := compile(models)
		if err != nil {
			return nil, err
		}
		return &compiledRoutes{Handler: routes, ready: len(models) != 0}, nil
	}
	return srv, func() { _ = journal.Close() }, nil
}

func (c *localConfiguration) managedVolceModels(snapshot *nodeconfig.Snapshot) ([]catalog.Model, error) {
	for _, b := range snapshot.ProviderBindings() {
		if b.ID != volceProvider || b.Transport != volceTransport || b.CredentialRef != volceRef || b.HasAliases || b.HasModelTransportOverride {
			return nil, errInvalidLocalConfig
		}
	}
	models := snapshot.Catalog().List()
	for _, m := range models {
		if c.containsConfigSecret(m.ID) {
			return nil, errInvalidLocalConfig
		}
	}
	return models, nil
}
