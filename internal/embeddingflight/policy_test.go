//go:build linux || darwin

package embeddingflight

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/netpolicy"
)

// An operator-supplied Embeddings endpoint is a destination decision: an
// internal address is refused unless the caller opts in explicitly, and the
// refusal never echoes the endpoint or the credential.
func TestEmbeddingsRefusesNonPublicEndpointWithoutOptIn(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	l, err := attemptlog.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	for _, base := range []string{
		"https://127.0.0.1:8443/v1",
		"https://[::1]:8443/v1",
		"https://10.0.0.7/v1",
		"https://169.254.169.254/latest/meta-data",
		"https://100.100.100.200/latest/meta-data",
		"https://localhost:8443/v1",
	} {
		t.Run(base, func(t *testing.T) {
			route := Route{Provider: "custom-embedding-demo", Model: "alias", ConnectionID: "connection-1", UpstreamModel: "upstream-embed", BaseURL: base}
			h, err := New(route, syntheticKey, &http.Transport{}, l, time.Second, nil)
			if h != nil || err == nil {
				t.Fatal("internal endpoint accepted")
			}
			if !errors.Is(err, netpolicy.ErrBlocked) {
				t.Fatalf("refusal is not a destination refusal: %v", err)
			}
			if strings.Contains(err.Error(), base) || strings.Contains(err.Error(), syntheticKey) {
				t.Fatalf("refusal echoed configuration: %q", err.Error())
			}
			route.AllowPrivateUpstream = true
			if h, err := New(route, syntheticKey, &http.Transport{}, l, time.Second, nil); err != nil || h == nil {
				t.Fatalf("explicit opt-in refused the endpoint: %v", err)
			}
		})
	}

	// A public endpoint needs no opt-in.
	route := Route{Provider: "custom-embedding-demo", Model: "alias", ConnectionID: "connection-1", UpstreamModel: "upstream-embed", BaseURL: "https://api.example.com/v1"}
	if h, err := New(route, syntheticKey, &http.Transport{}, l, time.Second, nil); err != nil || h == nil {
		t.Fatalf("public endpoint refused: %v", err)
	}
}
