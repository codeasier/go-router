package singlepilot

import (
	"errors"
	"strings"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/catalog"
)

const (
	MaxChatAliases   = 64
	chatAliasIDLimit = 128
)

// ChatAlias is local operator metadata, never an upstream override. Target is
// an already enabled canonical provider/model; Name is a single bare name.
type ChatAlias struct{ Name, Target string }

var errChatAliases = errors.New("invalid explicit Chat model alias configuration")

func validateChatAliases(registry *catalog.Registry, definitions []ChatAlias, connections []Connection) (map[string]catalog.Model, error) {
	if len(definitions) == 0 {
		return nil, nil
	}
	if len(definitions) > MaxChatAliases {
		return nil, errChatAliases
	}
	aliases := make(map[string]catalog.Model, len(definitions))
	for _, d := range definitions {
		if len(d.Name) > chatAliasIDLimit || len(d.Target) > chatAliasIDLimit ||
			!attemptlog.ValidRouteIDs(d.Name, d.Name, d.Name) || strings.ContainsAny(d.Name, "/:") ||
			d.Name == xiaomiLegacyProvider || d.Name == d.Target {
			return nil, errChatAliases
		}
		if _, exists := aliases[d.Name]; exists {
			return nil, errChatAliases
		}
		if _, err := registry.LookupProvider(d.Name); err == nil {
			return nil, errChatAliases
		}
		// Only a canonical qualified output is allowed. In particular, this
		// does not compose aliases or resolve Xiaomi's legacy prefix twice.
		model, err := registry.Lookup(d.Target)
		if err != nil || model.ID != d.Target {
			return nil, errChatAliases
		}
		for _, c := range connections {
			if c.key != "" && strings.Contains(d.Name, c.key) {
				return nil, errChatAliases
			}
		}
		aliases[d.Name] = model
	}
	return aliases, nil
}
