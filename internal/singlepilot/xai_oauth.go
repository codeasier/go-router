// The single-node OAuth data plane is opt-in at construction. There is no
// registry default, command-line/config switch or provider login in this package.
package singlepilot

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/oauthconnection"
	"github.com/codeasier/go-router/internal/openaichat"
	"github.com/codeasier/go-router/internal/xaioauthwire"
)

type xaiOAuthBinding struct {
	key     oauthconnection.Key
	manager *oauthconnection.Manager
}

// XAIOAuth configures one native xAI Chat connection. Both the key and the
// manager come from the operator, never from a request. An xAI API-key route
// and an OAuth route cannot own the same catalog namespace in one instance.
func XAIOAuth(names []string, key oauthconnection.Key, manager *oauthconnection.Manager) (Connection, error) {
	c := Connection{id: "xai", models: append([]string(nil), names...), xaiOAuth: &xaiOAuthBinding{key, manager}}
	if !c.validXAIOAuth() {
		return Connection{}, errors.New("invalid xAI OAuth Chat connection")
	}
	return c, nil
}

func (c Connection) validXAIOAuth() bool {
	b := c.xaiOAuth
	if b == nil || b.manager == nil || c.id != "xai" || b.key.Provider != c.id ||
		c.key != "" || c.headers != nil || c.openCodeConnection != "" || c.prepare != nil ||
		len(c.models) == 0 || len(c.models) > 128 ||
		!attemptlog.ValidRouteIDs(c.id, b.key.Account, b.key.Connection) ||
		strings.Contains(b.key.Account, "/") || strings.Contains(b.key.Connection, "/") {
		return false
	}
	for _, name := range c.models {
		if !xaioauthwire.ChatModel(name) {
			return false
		}
	}
	return true
}

func (b *xaiOAuthBinding) prepare(model string, input *openaichat.ParsedRequest, accept []string) (preparedChat, error) {
	scope := xaioauthwire.Scope{Provider: b.key.Provider, AuthMode: "oauth", Account: b.key.Account, Connection: b.key.Connection}
	plan, err := xaioauthwire.Prepare(scope, model, input, accept)
	if err != nil {
		return nil, err
	}
	// This binding is also the exact lookup key used below. The manager
	// rejects records with a different key before exposing any credential.
	return plan.ForConnection(scope)
}

func (c Connection) newOutbound(ctx context.Context, request preparedChat) (*http.Request, error) {
	if c.xaiOAuth == nil {
		return request.NewRequest(ctx, c.key)
	}
	b := c.xaiOAuth
	token, err := b.manager.Access(ctx, b.key)
	if err != nil {
		return nil, err
	}
	return request.NewRequest(ctx, token.Reveal())
}
