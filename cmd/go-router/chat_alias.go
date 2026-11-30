package main

import (
	"strings"

	"github.com/codeasier/go-router/internal/singlepilot"
)

// Keep flag diagnostics generic: flag prints the raw input if Set returns an
// error, and a mistyped route argument could contain a credential.
type chatAliasFlags struct {
	definitions []singlepilot.ChatAlias
	invalid     bool
}

func (a *chatAliasFlags) String() string {
	if a == nil || len(a.definitions) == 0 && !a.invalid {
		return ""
	}
	return "[configured]"
}

func (a *chatAliasFlags) Set(raw string) error {
	if a.invalid {
		return nil
	}
	if len(raw) > 257 || len(a.definitions) >= singlepilot.MaxChatAliases {
		a.invalid = true
		return nil
	}
	name, target, found := strings.Cut(raw, "=")
	if !found || name == "" || target == "" || strings.Contains(target, "=") {
		a.invalid = true
		return nil
	}
	a.definitions = append(a.definitions, singlepilot.ChatAlias{Name: name, Target: target})
	return nil
}
