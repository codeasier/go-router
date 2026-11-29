package main

import (
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/server"
	"github.com/codeasier/go-router/internal/singlepilot"
)

func prepareProviderChat(addr, provider, models, base, volce, xai, xiaomi, region, dir string, headersJSON *string) (*server.Server, func(), error) {
	generic := provider != "" || models != "" || base != ""
	native := volce != "" || xai != "" || xiaomi != ""
	if region != "" && xiaomi == "" {
		return nil, nil, errors.New("Xiaomi region requires Xiaomi Chat models")
	}
	if dir == "" || (!generic && !native) || len(models) > 16<<10 || len(volce) > 16<<10 || len(xai) > 16<<10 || len(xiaomi) > 16<<10 {
		return nil, nil, errors.New("provider Chat requires a journal and bounded model lists")
	}
	if generic && (provider == "" || models == "" || base == "") {
		return nil, nil, errors.New("generic Chat requires provider, models and endpoint")
	}
	if !generic && headersJSON != nil {
		return nil, nil, errors.New("outbound headers require a generic Chat connection")
	}
	options := singlepilot.ChatOptions{HeadersJSON: headersJSON}
	if proxy, configured := os.LookupEnv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL"); configured {
		if native {
			return nil, nil, errors.New("the generic strict proxy cannot be combined with a native Chat connection")
		}
		options.StrictProxy = &proxy
	}
	journal, err := attemptlog.Open(dir)
	if err != nil {
		return nil, nil, err
	}
	closeJournal := func() { _ = journal.Close() }
	names, key := strings.Split(models, ","), os.Getenv("GO_ROUTER_GENERIC_CHAT_KEY")
	var routes http.Handler
	if !native {
		routes, err = singlepilot.NewConfigured(provider, names, base, key, journal, options)
	} else {
		var connections []singlepilot.Connection
		if volce != "" {
			connections = append(connections, singlepilot.Volce(strings.Split(volce, ","), os.Getenv("GO_ROUTER_VOLCE_CHAT_KEY")))
		}
		if xai != "" {
			connections = append(connections, singlepilot.XAI(strings.Split(xai, ","), os.Getenv("GO_ROUTER_XAI_CHAT_KEY")))
		}
		if xiaomi != "" {
			c, err := singlepilot.Xiaomi(strings.Split(xiaomi, ","), region, os.Getenv("GO_ROUTER_XIAOMI_CHAT_KEY"))
			if err != nil {
				closeJournal()
				return nil, nil, err
			}
			connections = append(connections, c)
		}
		if generic {
			c, configErr := singlepilot.GenericConfigured(provider, names, base, key, headersJSON)
			if configErr != nil {
				closeJournal()
				return nil, nil, configErr
			}
			connections = append(connections, c)
		}
		routes, err = singlepilot.NewConnections(journal, connections...)
	}
	if err != nil {
		closeJournal()
		return nil, nil, err
	}
	srv, err := server.NewLocalProvider(addr, routes)
	if err != nil {
		closeJournal()
		return nil, nil, err
	}
	return srv, closeJournal, nil
}
