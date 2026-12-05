package main

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newConfigFlagSet registers the flag names the export and the override rules
// care about, so a test never mutates the process-wide command line.
func newConfigFlagSet(t *testing.T) *flag.FlagSet {
	t.Helper()
	fset := flag.NewFlagSet("config", flag.ContinueOnError)
	fset.String("addr", ":20128", "")
	fset.String("node-id", "", "")
	fset.String("config", "", "")
	fset.String("config-file", "", "")
	fset.String("admin-addr", "", "")
	fset.String("admin-store", "", "")
	fset.Bool("management-config-write", false, "")
	fset.String("metrics-addr", "", "")
	fset.Bool("pprof", false, "")
	fset.Duration("drain-timeout", 0, "")
	fset.Float64("ingress-rate-limit", 0, "")
	fset.Int("ingress-rate-burst", 0, "")
	fset.String("generic-chat-base-url", "", "")
	fset.String("volce-chat-models", "", "")
	fset.String("chat-model-alias", "", "")
	fset.Bool("version", false, "")
	fset.Bool("print-config", false, "")
	return fset
}

func TestEnvNameMapping(t *testing.T) {
	for flagName, want := range map[string]string{
		"addr":                    "GO_ROUTER_ADDR",
		"ingress-rate-limit":      "GO_ROUTER_INGRESS_RATE_LIMIT",
		"chat-max-in-flight":      "GO_ROUTER_CHAT_MAX_IN_FLIGHT",
		"allow-private-upstreams": "GO_ROUTER_ALLOW_PRIVATE_UPSTREAMS",
	} {
		if got := envName(flagName); got != want {
			t.Fatalf("envName(%q) = %q, want %q", flagName, got, want)
		}
	}
}

func TestEnvironmentOverridesAreAllowlistedAndNeverBeatAFlag(t *testing.T) {
	fset := newConfigFlagSet(t)
	if err := fset.Parse([]string{"-addr", "127.0.0.1:20130"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_ROUTER_ADDR", "127.0.0.1:1")
	t.Setenv("GO_ROUTER_NODE_ID", "node-from-env")
	t.Setenv("GO_ROUTER_CHAT_MODEL_ALIAS", "alias=volceapi/kimi-k3")
	t.Setenv("GO_ROUTER_VERSION", "true")
	t.Setenv("GO_ROUTER_PRINT_CONFIG", "true")

	explicit := map[string]bool{}
	fset.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	applied, err := applyEnvironmentOverrides(fset, explicit)
	if err != nil {
		t.Fatal(err)
	}
	if got := fset.Lookup("addr").Value.String(); got != "127.0.0.1:20130" {
		t.Fatalf("explicit flag was overridden: %q", got)
	}
	if got := fset.Lookup("node-id").Value.String(); got != "node-from-env" {
		t.Fatalf("allowlisted unset flag = %q, want the environment value", got)
	}
	// A routing input stays command-line only: an unrelated variable must never
	// decide which model a request reaches.
	if got := fset.Lookup("chat-model-alias").Value.String(); got != "" {
		t.Fatalf("routing input was configured from the environment: %q", got)
	}
	if fset.Lookup("version").Value.String() != "false" || fset.Lookup("print-config").Value.String() != "false" {
		t.Fatal("an action flag was configured from the environment")
	}
	if strings.Join(applied, ",") != "node-id" {
		t.Fatalf("applied = %v, want only node-id", applied)
	}
}

func TestEnvironmentOverrideRefusesAnUnparsableValueWithoutEchoingIt(t *testing.T) {
	fset := newConfigFlagSet(t)
	t.Setenv("GO_ROUTER_INGRESS_RATE_LIMIT", "not-a-number")
	applied, err := applyEnvironmentOverrides(fset, map[string]bool{})
	if err == nil {
		t.Fatal("an unparsable override was accepted")
	}
	if applied != nil && len(applied) != 0 {
		t.Fatalf("applied = %v, want none", applied)
	}
	if err.Error() != "invalid GO_ROUTER_INGRESS_RATE_LIMIT" {
		t.Fatalf("diagnostic = %q", err.Error())
	}
	if strings.Contains(err.Error(), "not-a-number") {
		t.Fatalf("diagnostic echoed the value: %q", err.Error())
	}
}

func TestExportRedactsSecretsAndReportsTheEffectiveConfiguration(t *testing.T) {
	dir := t.TempDir()
	artifact := filepath.Join(dir, "node.json")
	if err := os.WriteFile(artifact, []byte(`{"schema_version":1,"revision":"r1","providers":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fset := newConfigFlagSet(t)
	if err := fset.Parse([]string{"-node-id", "node-a", "-config", artifact, "-metrics-addr", "127.0.0.1:20133",
		"-ingress-rate-limit", "20", "-volce-chat-models", "kimi-k3"}); err != nil {
		t.Fatal(err)
	}
	const sentinel = "sentinel-secret-value-0123456789abcdef"
	t.Setenv("GO_ROUTER_INGRESS_KEYS", sentinel)
	t.Setenv("GO_ROUTER_MANAGEMENT_KEY", sentinel)

	raw, err := exportConfiguration(fset, configurationSources{EnvFlags: []string{"metrics-addr"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), sentinel) {
		t.Fatalf("export disclosed a secret:\n%s", raw)
	}
	var export struct {
		Version      string            `json:"version"`
		NodeID       string            `json:"node_id"`
		Capabilities []string          `json:"capabilities"`
		Flags        map[string]string `json:"flags"`
		Overrides    []string          `json:"environment_overrides"`
		Secrets      []struct {
			Name string `json:"name"`
			Set  bool   `json:"set"`
		} `json:"secrets"`
		Config *struct {
			Path     string `json:"path"`
			Revision string `json:"revision"`
			Digest   string `json:"digest"`
		} `json:"config"`
	}
	if err := json.Unmarshal(raw, &export); err != nil {
		t.Fatalf("unreadable export: %v\n%s", err, raw)
	}
	if export.NodeID != "node-a" || export.Flags["ingress-rate-limit"] != "20" || export.Flags["metrics-addr"] != "127.0.0.1:20133" {
		t.Fatalf("flags = %v", export.Flags)
	}
	if _, present := export.Flags["version"]; present {
		t.Fatal("export listed an action flag")
	}
	if len(export.Overrides) != 1 || export.Overrides[0] != "metrics-addr" {
		t.Fatalf("overrides = %v", export.Overrides)
	}
	if strings.Contains(string(raw), "configuration_file") {
		t.Fatalf("export reported a configuration file that was not used:\n%s", raw)
	}
	set := map[string]bool{}
	for _, secret := range export.Secrets {
		set[secret.Name] = secret.Set
	}
	if !set["GO_ROUTER_INGRESS_KEYS"] || !set["GO_ROUTER_MANAGEMENT_KEY"] || set["GO_ROUTER_VOLCE_CHAT_KEY"] {
		t.Fatalf("secret presence = %v", set)
	}
	if export.Config == nil || export.Config.Revision != "r1" || len(export.Config.Digest) != 64 {
		t.Fatalf("config artifact = %+v", export.Config)
	}
	for _, want := range []string{
		"listener:inference", "listener:metrics", "metrics:prometheus",
		"observability:request-ids", "observability:access-log",
		"lifecycle:readiness", "lifecycle:drain",
		"security:ingress-auth", "limits:request-rate",
		"provider:volce-chat", "protocol:chat", "protocol:responses", "protocol:messages",
	} {
		if !contains(export.Capabilities, want) {
			t.Fatalf("capabilities %v lack %q", export.Capabilities, want)
		}
	}
	if contains(export.Capabilities, "listener:management") || contains(export.Capabilities, "admin:status") {
		t.Fatalf("capabilities advertise a management listener that is not configured: %v", export.Capabilities)
	}
}

func TestCapabilitiesAreSortedUniqueAndProviderGated(t *testing.T) {
	fset := newConfigFlagSet(t)
	capabilities := nodeCapabilities(fset)
	for i := 1; i < len(capabilities); i++ {
		if capabilities[i-1] >= capabilities[i] {
			t.Fatalf("capabilities are not sorted and unique: %v", capabilities)
		}
	}
	for _, capability := range capabilities {
		if strings.HasPrefix(capability, "protocol:") || strings.HasPrefix(capability, "provider:") {
			t.Fatalf("a node without a provider advertised %q: %v", capability, capabilities)
		}
	}
	if err := fset.Parse([]string{"-generic-chat-base-url", "https://api.example.com/v1"}); err != nil {
		t.Fatal(err)
	}
	if !contains(nodeCapabilities(fset), "protocol:responses") {
		t.Fatalf("a configured provider did not advertise the client protocols: %v", nodeCapabilities(fset))
	}
}

func TestExportRefusesAnUnreadableConfigurationArtifact(t *testing.T) {
	fset := newConfigFlagSet(t)
	if err := fset.Parse([]string{"-config", filepath.Join(t.TempDir(), "missing.json")}); err != nil {
		t.Fatal(err)
	}
	if _, err := exportConfiguration(fset, configurationSources{}); err == nil {
		t.Fatal("a missing configuration artifact was accepted")
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
