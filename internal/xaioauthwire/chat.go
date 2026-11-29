// Package xaioauthwire prepares the native xAI OAuth Chat data plane only.
// It does not discover accounts, obtain credentials, send requests or enable a
// listener. In particular, grok-cli and xAI API keys are not OAuth aliases.
package xaioauthwire

import (
	"errors"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/openaichat"
)

var (
	ErrScope = errors.New("xAI OAuth connection scope does not match")
	ErrModel = errors.New("model is not in the pinned xAI Chat catalog")
)

// Scope is trusted local routing metadata, never a client claim, OAuth secret,
// email, or upstream header. Account and Connection are opaque local IDs.
// Provider and AuthMode must be explicit because both OAuth and API-key
// connections use the same xai provider ID and wire endpoint.
type Scope struct {
	Provider, AuthMode, Account, Connection string
}

func (s Scope) valid() bool {
	return s.Provider == "xai" && s.AuthMode == "oauth" &&
		attemptlog.ValidRouteIDs(s.Provider, s.Account, s.Connection)
}

// ChatModel reports membership in the pinned registry's native Chat lane.
// Media and search endpoints, including model IDs seen only on those routes,
// must not silently ride an independently authorised Chat connection.
func ChatModel(model string) bool {
	switch model {
	case "grok-4.7", "grok-4.6", "grok-4.5", "grok-4", "grok-4-fast-reasoning", "grok-code-fast-1", "grok-3":
		return true
	}
	return false
}

// Plan holds no credentials. Its wire request (and the existing native JSON/SSE
// response projector) can only be obtained using the same complete scope.
type Plan struct {
	scope Scope
	wire  *openaichat.Prepared
}

func (*Plan) String() string     { return "xAI OAuth Chat plan (redacted)" }
func (p *Plan) GoString() string { return p.String() }

// Prepare is called after ordinary authenticated model selection. The model is
// the dispatcher-selected upstream model, not a client-chosen endpoint.
func Prepare(selected Scope, model string, input *openaichat.ParsedRequest, accept []string) (*Plan, error) {
	if !selected.valid() {
		return nil, ErrScope
	}
	if !ChatModel(model) {
		return nil, ErrModel
	}
	wire, err := openaichat.PrepareXAIParsed(model, input, accept)
	if err != nil {
		return nil, err
	}
	return &Plan{scope: selected, wire: wire}, nil
}

// ForConnection is the handoff to the dispatcher's credential owner. Supply
// metadata from the actual selected connection record, not from request input.
// The caller must atomically associate that record with its own credential;
// this check is not a credential store, account authenticator or transport.
func (p *Plan) ForConnection(actual Scope) (*openaichat.Prepared, error) {
	if p == nil || p.wire == nil || p.scope != actual {
		return nil, ErrScope
	}
	return p.wire, nil
}
