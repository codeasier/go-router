package repohygiene

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}

// The committed tree, including every fixture and document, must contain no
// credential-shaped material, no private key and no personal home path.
func TestRepositoryHasNoCredentialShapedMaterial(t *testing.T) {
	findings, err := Scan(moduleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Errorf("%s", f)
	}
	if len(findings) != 0 {
		t.Fatalf("%d findings", len(findings))
	}
}

// The scanner must actually detect each shape, otherwise the clean result above
// proves nothing.
func TestScannerDetectsEveryRule(t *testing.T) {
	positives := map[string]string{
		"openai-style secret key":   "sk-" + strings.Repeat("a", 24),
		"aws access key id":         "AKIA" + strings.Repeat("Q", 16),
		"github token":              "ghp_" + strings.Repeat("b", 36),
		"github fine-grained token": "github_pat_" + strings.Repeat("c", 24),
		"slack token":               "xoxb-" + strings.Repeat("d", 12),
		"google api key":            "AIza" + strings.Repeat("e", 35),
		"gitlab token":              "glpat-" + strings.Repeat("f", 22),
		"npm token":                 "npm_" + strings.Repeat("g", 36),
		"stripe live key":           "sk_live_" + strings.Repeat("h", 18),
		"json web token":            "eyJ" + strings.Repeat("i", 10) + "." + strings.Repeat("j", 10) + "." + strings.Repeat("k", 10),
		"private key block":         "-----BEGIN " + "RSA" + " PRIVATE KEY-----",
		"personal home path":        "see /home/" + "operator/config",
	}
	dir := t.TempDir()
	for name, sample := range positives {
		if err := os.WriteFile(filepath.Join(dir, strings.ReplaceAll(name, " ", "_")+".txt"), []byte("prefix "+sample+" suffix\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"server.key", "bundle.pem", "local.env", "production.sqlite", "id_ed25519", ".env.local"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("harmless\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Skipped directories and oversized or binary files must not be scanned.
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", "pkg", "leak.txt"), []byte("sk-"+strings.Repeat("z", 24)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), append([]byte("sk-"+strings.Repeat("y", 24)), 0x00), 0o600); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("sk-"+strings.Repeat("x", 24)+"\n", 40000)
	if err := os.WriteFile(filepath.Join(dir, "huge.txt"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}

	findings, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, f := range findings {
		seen[f.Rule]++
	}
	for name := range positives {
		if seen[name] == 0 {
			t.Errorf("rule %q did not fire", name)
		}
	}
	if seen["forbidden file name"] != 6 {
		t.Errorf("forbidden file names = %d, want 6", seen["forbidden file name"])
	}
	for _, f := range findings {
		if strings.HasPrefix(f.Path, "node_modules") || f.Path == "blob.bin" || f.Path == "huge.txt" {
			t.Errorf("scanned a file that must be skipped: %s", f)
		}
	}
}

// A rule must not match its own source text, or the scanner would report the
// file that defines it.
func TestRulesDoNotMatchTheirOwnSource(t *testing.T) {
	for _, r := range rules {
		if r.pattern.MatchString(r.source) {
			t.Errorf("rule %q matches its own source", r.name)
		}
		if r.name == "" || r.source == "" {
			t.Errorf("rule %q is incomplete", r.name)
		}
	}
	if got, want := len(Rules()), len(rules)+1; got != want {
		t.Fatalf("Rules() = %d, want %d", got, want)
	}
}

// The synthetic markers this repository uses on purpose must never be findings.
func TestSyntheticFixtureMarkersAreNotFindings(t *testing.T) {
	dir := t.TempDir()
	markers := []string{
		`Authorization: Bearer fixture-upstream-key`,
		`"Bearer synthetic-client-only"`,
		`GO_ROUTER_MANAGEMENT_KEY=synthetic-management-key-0123456789`,
		`"mock-node-a-Bearer-key-0123456789"`,
		`"fixture-preflight-a-0123456789abcdef"`,
		`https://user:fixture@127.0.0.1:8443/v1`,
		`token@example`,
	}
	if err := os.WriteFile(filepath.Join(dir, "markers.txt"), []byte(strings.Join(markers, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	findings, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Errorf("synthetic marker reported: %s", f)
	}
}
