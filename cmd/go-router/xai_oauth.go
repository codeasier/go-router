package main

import (
	"errors"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/oauthconnection"
	"github.com/codeasier/go-router/internal/singlepilot"
)

// operatorXAIOAuth is an in-process startup dependency, not a file/flag schema.
// Only an operator-side provisioner may supply a store and an authorized xAI
// exchange. Neither the request, existing static-key flags, nor generic proxy
// settings may choose the OAuth account, endpoint, or refresh implementation.
type operatorXAIOAuth struct {
	account, connectionID string // stable nonsecret operator IDs
	// A non-nil snapshot replaces explicit IDs. It must already be scoped
	// and authorized by the operator; startup consumes it once, without
	// retaining it or looking up any record. The caller must not mutate it
	// concurrently with startup.
	candidates    []oauthconnection.LocalCandidate
	models        []string
	store         *oauthconnection.FileStore // already open; no implicit creation
	exchange      oauthconnection.Exchange
	refreshBefore time.Duration // policy supplied by the trusted provisioner
}

func (o *operatorXAIOAuth) connection() (singlepilot.Connection, error) {
	if o == nil || o.store == nil || len(o.models) == 0 || len(o.models) > 128 {
		return singlepilot.Connection{}, errors.New("invalid xAI OAuth operator configuration")
	}
	const provider = "xai"
	key := oauthconnection.Key{Provider: provider, Account: o.account, Connection: o.connectionID}
	if o.candidates != nil {
		if o.account != "" || o.connectionID != "" {
			return singlepilot.Connection{}, errors.New("xAI OAuth requires one operator binding source")
		}
		selected, err := oauthconnection.SelectLocalConnection(provider, o.candidates)
		if err != nil {
			return singlepilot.Connection{}, err
		}
		// The selector checks generic OAuth IDs and caps the snapshot.
		// Validate every spelling for this route, not just the winning one.
		for _, c := range o.candidates {
			if !attemptlog.ValidRouteIDs(provider, c.Key.Account, c.Key.Connection) {
				return singlepilot.Connection{}, oauthconnection.ErrBinding
			}
		}
		key = selected
	}
	m, err := oauthconnection.New(provider, o.store, o.exchange, time.Now, o.refreshBefore)
	if err != nil {
		return singlepilot.Connection{}, err
	}
	return singlepilot.XAIOAuth(o.models, key, m)
}
