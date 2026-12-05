package main

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/codeasier/go-router/internal/nodeconfig"
	"github.com/codeasier/go-router/internal/version"
)

// actionFlags are one-shot operations, not serving configuration. An
// environment variable must never start one, replace one or turn one off, and
// the export leaves them out.
var actionFlags = map[string]bool{
	"version":                   true,
	"print-config":              true,
	"codex-login":               true,
	"init-synthetic-journal":    true,
	"init-generic-chat-journal": true,
	"init-provider-journal":     true,
}

// environmentFlags is the explicit set of serving flags an environment variable
// may override. It is an allowlist on purpose: a routing input such as
// -chat-model-alias stays command-line only, so an unrelated GO_ROUTER_*
// variable in the environment can never change which model a request reaches,
// and a variable that already has its own dedicated contract (every secret, the
// outbound header snapshot, the strict proxy URL) is never reinterpreted here.
var environmentFlags = map[string]bool{
	"addr": true, "admin-addr": true, "admin-store": true, "node-id": true,
	"config": true, "config-file": true, "synthetic-journal": true,
	"generic-chat-base-url": true, "generic-chat-provider": true, "generic-chat-models": true,
	"generic-chat-protocol": true, "generic-chat-journal": true, "chat-max-in-flight": true,
	"volce-chat-models": true, "xai-chat-models": true, "xai-responses": true,
	"xiaomi-chat-models": true, "xiaomi-chat-region": true,
	"opencode-go-chat-models": true, "opencode-go-chat-connection": true,
	"codex-journal": true, "codex-oauth-dir": true,
	"embeddings-base-url": true, "embeddings-connection": true, "embeddings-journal": true,
	"embeddings-model": true, "embeddings-provider": true, "embeddings-upstream-model": true,
	"metrics-addr": true, "pprof": true, "drain-timeout": true,
	"ingress-rate-limit": true, "ingress-rate-burst": true,
	"allow-private-upstreams": true, "management-config-write": true, "managed-volce-chat": true,
}

// secretVariables name every environment variable that can carry secret
// material. The export reports whether each is set, never its value.
var secretVariables = []string{
	"GO_ROUTER_INGRESS_KEYS",
	"GO_ROUTER_INGRESS_KEYS_FILE",
	"GO_ROUTER_MANAGEMENT_KEY",
	"GO_ROUTER_MANAGEMENT_SERVICE_KEYS",
	"GO_ROUTER_MANAGEMENT_WRITE_KEY",
	"GO_ROUTER_VOLCE_CHAT_KEY",
	"GO_ROUTER_XAI_CHAT_KEY",
	"GO_ROUTER_XIAOMI_CHAT_KEY",
	"GO_ROUTER_OPENCODE_GO_CHAT_KEY",
	"GO_ROUTER_GENERIC_CHAT_KEY",
	"GO_ROUTER_GENERIC_CHAT_HEADERS_JSON",
	"GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL",
}

// envName maps one flag to its environment override.
func envName(flagName string) string {
	return "GO_ROUTER_" + strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))
}

// applyEnvironmentOverrides applies GO_ROUTER_<FLAG> to every allowlisted
// serving flag the command line did not set, and returns the flags it changed.
// An explicit flag always wins, an environment value overrides the
// configuration file, and an unparsable value stops the node before anything is
// opened. The diagnostic names the variable and never echoes its value.
func applyEnvironmentOverrides(fset *flag.FlagSet, explicit map[string]bool) ([]string, error) {
	applied := []string{}
	var failure error
	fset.VisitAll(func(f *flag.Flag) {
		if failure != nil || explicit[f.Name] || !environmentFlags[f.Name] {
			return
		}
		raw, ok := os.LookupEnv(envName(f.Name))
		if !ok {
			return
		}
		if err := fset.Set(f.Name, raw); err != nil {
			failure = fmt.Errorf("invalid %s", envName(f.Name))
			return
		}
		applied = append(applied, f.Name)
	})
	sort.Strings(applied)
	return applied, failure
}

// nodeCapabilities reports what this node can do, derived from the effective
// configuration. The inventory is sorted and deduplicated so an operator or a
// fleet controller can compare nodes without reading their flags.
func nodeCapabilities(fset *flag.FlagSet) []string {
	set := map[string]bool{}
	value := func(name string) string {
		if f := fset.Lookup(name); f != nil {
			return f.Value.String()
		}
		return ""
	}
	provider := false
	for name, capability := range map[string]string{
		"generic-chat-base-url":   "provider:generic-chat",
		"volce-chat-models":       "provider:volce-chat",
		"xai-chat-models":         "provider:xai-chat",
		"xiaomi-chat-models":      "provider:xiaomi-chat",
		"opencode-go-chat-models": "provider:opencode-go-chat",
		"codex-journal":           "provider:codex",
		"synthetic-journal":       "provider:synthetic-chat",
		"embeddings-model":        "provider:embeddings",
	} {
		if value(name) != "" {
			set[capability] = true
			provider = true
		}
	}
	if value("managed-volce-chat") == "true" {
		set["provider:managed-volce"] = true
		provider = true
	}
	if provider {
		// The three client protocols are served only where a provider route
		// exists: a node with no provider must not advertise them.
		set["protocol:chat"] = true
		set["protocol:responses"] = true
		set["protocol:messages"] = true
	}
	set["listener:inference"] = true
	set["observability:request-ids"] = true
	set["observability:access-log"] = true
	set["lifecycle:readiness"] = true
	set["lifecycle:drain"] = true
	if value("admin-addr") != "" {
		set["listener:management"] = true
		set["admin:status"] = true
	}
	if value("management-config-write") == "true" {
		set["admin:config-write"] = true
	}
	if value("admin-store") != "" {
		set["admin:store"] = true
	}
	if value("metrics-addr") != "" {
		set["listener:metrics"] = true
		set["metrics:prometheus"] = true
	}
	if value("pprof") == "true" {
		set["metrics:pprof"] = true
	}
	if _, ok := os.LookupEnv("GO_ROUTER_INGRESS_KEYS"); ok {
		set["security:ingress-auth"] = true
	}
	if _, ok := os.LookupEnv("GO_ROUTER_INGRESS_KEYS_FILE"); ok {
		set["security:ingress-auth"] = true
	}
	if rate := value("ingress-rate-limit"); rate != "" && rate != "0" {
		set["limits:request-rate"] = true
	}
	out := make([]string, 0, len(set))
	for capability := range set {
		out = append(out, capability)
	}
	sort.Strings(out)
	return out
}

type secretReference struct {
	Name string `json:"name"`
	Set  bool   `json:"set"`
}

type configArtifact struct {
	Path     string `json:"path"`
	Revision string `json:"revision,omitempty"`
	Digest   string `json:"digest,omitempty"`
}

type configurationFile struct {
	Path  string   `json:"path"`
	Flags []string `json:"flags"`
}

type configurationExport struct {
	Version      string             `json:"version"`
	Commit       string             `json:"commit"`
	Built        string             `json:"built"`
	NodeID       string             `json:"node_id"`
	Capabilities []string           `json:"capabilities"`
	Flags        map[string]string  `json:"flags"`
	Overrides    []string           `json:"environment_overrides"`
	File         *configurationFile `json:"configuration_file,omitempty"`
	Secrets      []secretReference  `json:"secrets"`
	Config       *configArtifact    `json:"config,omitempty"`
}

// exportConfiguration renders the effective configuration with every secret
// reduced to a presence flag. It reads the node configuration artifact when one
// is configured, because its revision and digest are the node's applied
// identity; it opens no journal, binds no listener and contacts no upstream.
func exportConfiguration(fset *flag.FlagSet, sources configurationSources) ([]byte, error) {
	flags := map[string]string{}
	fset.VisitAll(func(f *flag.Flag) {
		if !actionFlags[f.Name] {
			flags[f.Name] = f.Value.String()
		}
	})
	secrets := make([]secretReference, 0, len(secretVariables))
	for _, name := range secretVariables {
		_, set := os.LookupEnv(name)
		secrets = append(secrets, secretReference{Name: name, Set: set})
	}
	overrides := sources.EnvFlags
	if overrides == nil {
		overrides = []string{}
	}
	export := configurationExport{
		Version:      version.Version,
		Commit:       version.Commit,
		Built:        version.Date,
		NodeID:       flags["node-id"],
		Capabilities: nodeCapabilities(fset),
		Flags:        flags,
		Overrides:    overrides,
		Secrets:      secrets,
	}
	if sources.FilePath != "" {
		fileFlags := sources.FileFlags
		if fileFlags == nil {
			fileFlags = []string{}
		}
		export.File = &configurationFile{Path: sources.FilePath, Flags: fileFlags}
	}
	if path := flags["config"]; path != "" {
		snapshot, err := nodeconfig.Load(path)
		if err != nil {
			return nil, err
		}
		digest := snapshot.Digest()
		export.Config = &configArtifact{Path: path, Revision: snapshot.Revision(), Digest: hex.EncodeToString(digest[:])}
	}
	return json.MarshalIndent(export, "", "  ")
}
