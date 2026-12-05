package main

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfigurationFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "go-router.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func explicitFlags(fset *flag.FlagSet) map[string]bool {
	explicit := map[string]bool{}
	fset.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	return explicit
}

func TestConfigurationFileAppliesScalarValues(t *testing.T) {
	path := writeConfigurationFile(t, `
addr: 127.0.0.1:20130
node-id: node-from-file
pprof: true
ingress-rate-limit: 20
drain-timeout: 30s
`)
	fset := newConfigFlagSet(t)
	if err := fset.Parse([]string{"-config-file", path}); err != nil {
		t.Fatal(err)
	}
	sources, err := applyConfiguration(fset)
	if err != nil {
		t.Fatal(err)
	}
	if sources.FilePath != path {
		t.Fatalf("file path = %q", sources.FilePath)
	}
	if strings.Join(sources.FileFlags, ",") != "addr,drain-timeout,ingress-rate-limit,node-id,pprof" {
		t.Fatalf("file flags = %v", sources.FileFlags)
	}
	for name, want := range map[string]string{
		"addr":               "127.0.0.1:20130",
		"node-id":            "node-from-file",
		"pprof":              "true",
		"ingress-rate-limit": "20",
		"drain-timeout":      "30s",
	} {
		if got := fset.Lookup(name).Value.String(); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	if len(sources.EnvFlags) != 0 {
		t.Fatalf("environment flags = %v, want none", sources.EnvFlags)
	}
}

func TestConfigurationPrecedenceIsFlagThenEnvironmentThenFile(t *testing.T) {
	path := writeConfigurationFile(t, "addr: 127.0.0.1:1\nnode-id: from-file\nmetrics-addr: 127.0.0.1:2\n")
	fset := newConfigFlagSet(t)
	if err := fset.Parse([]string{"-config-file", path, "-addr", "127.0.0.1:3"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_ROUTER_NODE_ID", "from-env")

	sources, err := applyConfiguration(fset)
	if err != nil {
		t.Fatal(err)
	}
	if got := fset.Lookup("addr").Value.String(); got != "127.0.0.1:3" {
		t.Fatalf("explicit flag lost to the file: %q", got)
	}
	if got := fset.Lookup("node-id").Value.String(); got != "from-env" {
		t.Fatalf("environment lost to the file: %q", got)
	}
	if got := fset.Lookup("metrics-addr").Value.String(); got != "127.0.0.1:2" {
		t.Fatalf("file value was not applied: %q", got)
	}
	// The file applied every key the command line left unset; the environment
	// then overrode one of them. Both lists are reported so a diff between two
	// nodes shows where each value came from.
	if strings.Join(sources.FileFlags, ",") != "metrics-addr,node-id" {
		t.Fatalf("file flags = %v", sources.FileFlags)
	}
	if strings.Join(sources.EnvFlags, ",") != "node-id" {
		t.Fatalf("environment flags = %v", sources.EnvFlags)
	}
}

func TestConfigurationFilePathMayComeFromTheEnvironment(t *testing.T) {
	path := writeConfigurationFile(t, "node-id: from-file\n")
	fset := newConfigFlagSet(t)
	if err := fset.Parse(nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_ROUTER_CONFIG_FILE", path)
	sources, err := applyConfiguration(fset)
	if err != nil {
		t.Fatal(err)
	}
	if sources.FilePath != path || fset.Lookup("node-id").Value.String() != "from-file" {
		t.Fatalf("sources = %+v, node-id = %q", sources, fset.Lookup("node-id").Value.String())
	}
}

func TestConfigurationFileRefusesWhatItMayNotCarry(t *testing.T) {
	for name, body := range map[string]string{
		"unknown key":        "not-a-flag: 1\n",
		"action flag":        "version: true\n",
		"routing input":      "chat-model-alias: bare=volceapi/kimi-k3\n",
		"its own path":       "config-file: /etc/other.yaml\n",
		"duplicate key":      "addr: 127.0.0.1:1\naddr: 127.0.0.1:2\n",
		"mapping value":      "addr:\n  host: 127.0.0.1\n",
		"sequence value":     "addr:\n  - 127.0.0.1:1\n",
		"null value":         "addr: ~\n",
		"two documents":      "addr: 127.0.0.1:1\n---\nnode-id: second\n",
		"root sequence":      "- addr\n",
		"not yaml":           "addr: [unclosed\n",
		"unparsable value":   "ingress-rate-limit: not-a-number\n",
		"secret-looking key": "GO_ROUTER_INGRESS_KEYS: abc\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := writeConfigurationFile(t, body)
			fset := newConfigFlagSet(t)
			if err := fset.Parse([]string{"-config-file", path}); err != nil {
				t.Fatal(err)
			}
			_, err := applyConfiguration(fset)
			if err == nil {
				t.Fatalf("accepted %s", name)
			}
			if strings.Contains(err.Error(), "127.0.0.1:2") || strings.Contains(err.Error(), "not-a-number") || strings.Contains(err.Error(), "kimi-k3") {
				t.Fatalf("diagnostic echoed a value: %q", err.Error())
			}
		})
	}
}

func TestConfigurationFileMustBeAReadableRegularFile(t *testing.T) {
	fset := newConfigFlagSet(t)
	if err := fset.Parse([]string{"-config-file", filepath.Join(t.TempDir(), "missing.yaml")}); err != nil {
		t.Fatal(err)
	}
	if _, err := applyConfiguration(fset); err == nil {
		t.Fatal("a missing configuration file was accepted")
	}

	dir := t.TempDir()
	fset = newConfigFlagSet(t)
	if err := fset.Parse([]string{"-config-file", dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := applyConfiguration(fset); err == nil {
		t.Fatal("a directory was accepted as a configuration file")
	}

	oversized := filepath.Join(dir, "big.yaml")
	if err := os.WriteFile(oversized, []byte("addr: "+strings.Repeat("x", maxConfigurationFileBytes)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fset = newConfigFlagSet(t)
	if err := fset.Parse([]string{"-config-file", oversized}); err != nil {
		t.Fatal(err)
	}
	if _, err := applyConfiguration(fset); err == nil {
		t.Fatal("an oversized configuration file was accepted")
	}
}

func TestExportReportsTheConfigurationFile(t *testing.T) {
	path := writeConfigurationFile(t, "node-id: from-file\n")
	fset := newConfigFlagSet(t)
	if err := fset.Parse([]string{"-config-file", path}); err != nil {
		t.Fatal(err)
	}
	sources, err := applyConfiguration(fset)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := exportConfiguration(fset, sources)
	if err != nil {
		t.Fatal(err)
	}
	var export struct {
		File *struct {
			Path  string   `json:"path"`
			Flags []string `json:"flags"`
		} `json:"configuration_file"`
		Flags map[string]string `json:"flags"`
	}
	if err := json.Unmarshal(raw, &export); err != nil {
		t.Fatalf("unreadable export: %v\n%s", err, raw)
	}
	if export.File == nil || export.File.Path != path || len(export.File.Flags) != 1 || export.File.Flags[0] != "node-id" {
		t.Fatalf("configuration_file = %+v", export.File)
	}
	if export.Flags["node-id"] != "from-file" {
		t.Fatalf("flags = %v", export.Flags)
	}
}
