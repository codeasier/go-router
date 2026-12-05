package main

import (
	"errors"
	"os"
	"strings"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/netpolicy"
	"github.com/codeasier/go-router/internal/server"
	"github.com/codeasier/go-router/internal/singlepilot"
)

type openCodeGoFlags struct {
	models, connectionID string
}

type providerChatSettings struct {
	upstreamProtocol string
	maxInFlight      int
	// allowPrivateUpstream permits a non-public upstream destination. It is a
	// development and test switch, never a default.
	allowPrivateUpstream bool
}

func prepareProviderChat(addr, provider, models, base, volce, xai, xiaomi, region, dir string, headersJSON *string, openCode openCodeGoFlags, xaiOAuth *operatorXAIOAuth, xaiResponses bool, settings providerChatSettings, obs nodeObservability, aliases ...singlepilot.ChatAlias) (*server.Server, func(), error) {
	routes, cleanup, err := openProviderChat(provider, models, base, volce, xai, xiaomi, region, dir, headersJSON, openCode, xaiOAuth, xaiResponses, settings, obs, aliases...)
	if err != nil {
		return nil, nil, err
	}
	srv, err := server.NewLocalProviderWithOptions(addr, routes, obs.inference())
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return srv, cleanup, nil
}

func openProviderChat(provider, models, base, volce, xai, xiaomi, region, dir string, headersJSON *string, openCode openCodeGoFlags, xaiOAuth *operatorXAIOAuth, xaiResponses bool, settings providerChatSettings, obs nodeObservability, aliases ...singlepilot.ChatAlias) (singlepilot.Routes, func(), error) {
	generic := provider != "" || models != "" || base != ""
	native := volce != "" || xai != "" || xiaomi != "" || openCode.models != "" || xaiOAuth != nil
	if xaiResponses && (xai == "" || xaiOAuth != nil) {
		return nil, nil, errors.New("xAI Responses requires a static xAI Chat connection")
	}
	if xaiOAuth != nil && xai != "" {
		return nil, nil, errors.New("xAI API-key and OAuth modes cannot share the same namespace")
	}
	if (openCode.models == "") != (openCode.connectionID == "") {
		return nil, nil, errors.New("OpenCode Go Chat requires both models and a nonsecret connection ID")
	}
	if region != "" && xiaomi == "" {
		return nil, nil, errors.New("Xiaomi region requires Xiaomi Chat models")
	}
	if dir == "" || (!generic && !native) || len(models) > 16<<10 || len(volce) > 16<<10 || len(xai) > 16<<10 || len(xiaomi) > 16<<10 || len(openCode.models) > 16<<10 {
		return nil, nil, errors.New("provider Chat requires a journal and bounded model lists")
	}
	if generic && (provider == "" || models == "" || base == "") {
		return nil, nil, errors.New("generic Chat requires provider, models and endpoint")
	}
	if generic {
		// The endpoint is operator-supplied: refuse a non-public destination
		// before a journal is opened or a listener is bound.
		if err := (netpolicy.Policy{AllowPrivate: settings.allowPrivateUpstream}).CheckBaseURL(base); err != nil {
			return nil, nil, err
		}
	}
	if !generic && headersJSON != nil {
		return nil, nil, errors.New("outbound headers require a generic Chat connection")
	}
	if !generic && settings.upstreamProtocol != "" {
		return nil, nil, errors.New("generic upstream protocol requires a generic connection")
	}
	options := singlepilot.ChatOptions{HeadersJSON: headersJSON, ModelAliases: aliases, UpstreamProtocol: settings.upstreamProtocol, MaxInFlight: settings.maxInFlight, AllowPrivateUpstream: settings.allowPrivateUpstream}
	if proxy, configured := os.LookupEnv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL"); configured {
		if native {
			return nil, nil, errors.New("the generic strict proxy cannot be combined with a native Chat connection")
		}
		options.StrictProxy = &proxy
	}
	var oauthConnection singlepilot.Connection
	if xaiOAuth != nil {
		var err error
		oauthConnection, err = xaiOAuth.connection()
		if err != nil {
			return nil, nil, err
		}
	}
	journal, err := attemptlog.OpenWithOptions(dir, obs.journalOptions())
	if err != nil {
		return nil, nil, err
	}
	closeJournal := func() { _ = journal.Close() }
	var names []string
	var key string
	if generic {
		names, key = strings.Split(models, ","), os.Getenv("GO_ROUTER_GENERIC_CHAT_KEY")
	}
	var routes singlepilot.Routes
	if !native {
		routes, err = singlepilot.NewConfigured(provider, names, base, key, journal, options)
	} else {
		var connections []singlepilot.Connection
		if xaiOAuth != nil {
			connections = append(connections, oauthConnection)
		}
		if volce != "" {
			connections = append(connections, singlepilot.Volce(strings.Split(volce, ","), os.Getenv("GO_ROUTER_VOLCE_CHAT_KEY")))
		}
		if xai != "" {
			constructor := singlepilot.XAI
			if xaiResponses {
				constructor = singlepilot.XAIWithResponses
			}
			connections = append(connections, constructor(strings.Split(xai, ","), os.Getenv("GO_ROUTER_XAI_CHAT_KEY")))
		}
		if xiaomi != "" {
			c, err := singlepilot.Xiaomi(strings.Split(xiaomi, ","), region, os.Getenv("GO_ROUTER_XIAOMI_CHAT_KEY"))
			if err != nil {
				closeJournal()
				return nil, nil, err
			}
			connections = append(connections, c)
		}
		if openCode.models != "" {
			c, err := singlepilot.OpenCodeGo(openCode.connectionID, strings.Split(openCode.models, ","), os.Getenv("GO_ROUTER_OPENCODE_GO_CHAT_KEY"))
			if err != nil {
				closeJournal()
				return nil, nil, err
			}
			connections = append(connections, c)
		}
		if generic {
			c, configErr := singlepilot.GenericWithProtocol(provider, names, base, key, settings.upstreamProtocol, headersJSON)
			if configErr != nil {
				closeJournal()
				return nil, nil, configErr
			}
			connections = append(connections, c)
		}
		routes, err = singlepilot.NewConnectionsWithOptions(journal, singlepilot.RouteOptions{ModelAliases: aliases, MaxInFlight: settings.maxInFlight, AllowPrivateUpstream: settings.allowPrivateUpstream}, connections...)
	}
	if err != nil {
		closeJournal()
		return nil, nil, err
	}
	return routes, closeJournal, nil
}
