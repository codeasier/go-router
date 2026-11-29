package main

import (
	"errors"
	"time"

	"github.com/codeasier/go-router/internal/oauthconnection"
	"github.com/codeasier/go-router/internal/singlepilot"
)

// operatorXAIOAuth is an in-process startup dependency, not a file/flag schema.
// Only an operator-side provisioner may supply a store and an authorized xAI
// exchange. Neither the request, existing static-key flags, nor generic proxy
// settings may choose the OAuth account, endpoint, or refresh implementation.
type operatorXAIOAuth struct {
	account, connectionID string // stable nonsecret operator IDs
	models                []string
	store                 *oauthconnection.FileStore // already open; no implicit creation
	exchange              oauthconnection.Exchange
	refreshBefore         time.Duration // policy supplied by the trusted provisioner
}

func (o *operatorXAIOAuth) connection() (singlepilot.Connection, error) {
	if o == nil || o.store == nil || len(o.models) == 0 || len(o.models) > 128 {
		return singlepilot.Connection{}, errors.New("invalid xAI OAuth operator configuration")
	}
	const provider = "xai"
	m, err := oauthconnection.New(provider, o.store, o.exchange, time.Now, o.refreshBefore)
	if err != nil {
		return singlepilot.Connection{}, err
	}
	return singlepilot.XAIOAuth(o.models, oauthconnection.Key{Provider: provider, Account: o.account, Connection: o.connectionID}, m)
}
