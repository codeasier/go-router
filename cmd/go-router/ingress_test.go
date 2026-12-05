package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/ingress"
)

const (
	ingressKeyOne = "cmd-ingress-fixture-key-0123456789abcd"
	ingressKeyTwo = "cmd-ingress-fixture-key-ef0123456789abcd"
)

func TestIngressAuthenticatorIsOptInAndValidated(t *testing.T) {
	t.Setenv("GO_ROUTER_INGRESS_KEYS", "")
	t.Setenv("GO_ROUTER_INGRESS_KEYS_FILE", "")
	os.Unsetenv("GO_ROUTER_INGRESS_KEYS")
	os.Unsetenv("GO_ROUTER_INGRESS_KEYS_FILE")
	auth, err := ingressAuthenticator()
	if err != nil || auth != nil {
		t.Fatalf("unconfigured = %v %v, want no authenticator", auth, err)
	}

	// A present-but-empty variable is a configuration statement, not a
	// silent fallback to an unauthenticated listener.
	t.Setenv("GO_ROUTER_INGRESS_KEYS", "")
	if auth, err := ingressAuthenticator(); err == nil || auth != nil {
		t.Fatalf("empty variable = %v %v, want a refusal", auth, err)
	}
	t.Setenv("GO_ROUTER_INGRESS_KEYS", "too-short")
	if _, err := ingressAuthenticator(); !errors.Is(err, ingress.ErrInvalidKey) {
		t.Fatalf("short key = %v, want ErrInvalidKey", err)
	}
	t.Setenv("GO_ROUTER_INGRESS_KEYS", ingressKeyOne+",")
	if _, err := ingressAuthenticator(); !errors.Is(err, ingress.ErrInvalidKey) {
		t.Fatalf("trailing comma = %v, want ErrInvalidKey", err)
	}
	t.Setenv("GO_ROUTER_INGRESS_KEYS", ingressKeyOne+","+ingressKeyOne)
	if _, err := ingressAuthenticator(); err == nil || strings.Contains(err.Error(), ingressKeyOne) {
		t.Fatalf("duplicate keys = %v, want a refusal that does not echo the key", err)
	}
	t.Setenv("GO_ROUTER_INGRESS_KEYS", ingressKeyOne+","+ingressKeyTwo)
	auth, err = ingressAuthenticator()
	if err != nil || auth == nil || auth.Len() != 2 {
		t.Fatalf("valid set = %v %v", auth, err)
	}
}

func TestIngressKeyFileMustBePrivateAndRegular(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys")
	if err := os.WriteFile(path, []byte("# rotation window\n"+ingressKeyOne+"\n\n"+ingressKeyTwo+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_ROUTER_INGRESS_KEYS_FILE", path)
	os.Unsetenv("GO_ROUTER_INGRESS_KEYS")
	auth, err := ingressAuthenticator()
	if err != nil || auth == nil || auth.Len() != 2 {
		t.Fatalf("private key file = %v %v", auth, err)
	}

	// A group- or world-readable key file is refused.
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingressAuthenticator(); !errors.Is(err, errIngressKeyFile) {
		t.Fatalf("readable key file = %v, want errIngressKeyFile", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}

	// A symlink is refused even when it points at a private file.
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_ROUTER_INGRESS_KEYS_FILE", link)
	if _, err := ingressAuthenticator(); !errors.Is(err, errIngressKeyFile) {
		t.Fatalf("symlinked key file = %v, want errIngressKeyFile", err)
	}

	// A directory, a relative path and an empty path are refused.
	t.Setenv("GO_ROUTER_INGRESS_KEYS_FILE", dir)
	if _, err := ingressAuthenticator(); !errors.Is(err, errIngressKeyFile) {
		t.Fatalf("directory = %v, want errIngressKeyFile", err)
	}
	t.Setenv("GO_ROUTER_INGRESS_KEYS_FILE", "relative/keys")
	if _, err := ingressAuthenticator(); !errors.Is(err, errIngressKeyFile) {
		t.Fatalf("relative path = %v, want errIngressKeyFile", err)
	}
	t.Setenv("GO_ROUTER_INGRESS_KEYS_FILE", "")
	if _, err := ingressAuthenticator(); !errors.Is(err, errIngressKeyFile) {
		t.Fatalf("empty path = %v, want errIngressKeyFile", err)
	}

	// An oversized file is refused rather than truncated into a partial key.
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, []byte(strings.Repeat("#\n", maxIngressKeyFileBytes)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_ROUTER_INGRESS_KEYS_FILE", big)
	if _, err := ingressAuthenticator(); !errors.Is(err, errIngressKeyFile) {
		t.Fatalf("oversized file = %v, want errIngressKeyFile", err)
	}

	// Both sources combine, which is how a key is rotated without a gap.
	t.Setenv("GO_ROUTER_INGRESS_KEYS_FILE", path)
	t.Setenv("GO_ROUTER_INGRESS_KEYS", ingressKeyOne)
	if auth, err := ingressAuthenticator(); err == nil || auth != nil {
		t.Fatalf("overlapping sources = %v %v, want a duplicate refusal", auth, err)
	}
	t.Setenv("GO_ROUTER_INGRESS_KEYS", "cmd-ingress-fixture-key-3333333333333333")
	auth, err = ingressAuthenticator()
	if err != nil || auth == nil || auth.Len() != 3 {
		t.Fatalf("combined sources = %v %v", auth, err)
	}
}

func TestLoopbackListen(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:20128": true,
		"[::1]:20128":     true,
		"127.5.6.7:1":     true,
		":20128":          false,
		"0.0.0.0:20128":   false,
		"[::]:20128":      false,
		"192.0.2.1:20128": false,
		"localhost:20128": false,
		"not-an-address":  false,
	} {
		if got := loopbackListen(addr); got != want {
			t.Errorf("loopbackListen(%q) = %v, want %v", addr, got, want)
		}
	}
}
