package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/embeddingflight"
	"github.com/codeasier/go-router/internal/netpolicy"
)

func ssrfJournal(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	j, err := attemptlog.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The shipped binary must refuse an internal upstream before it opens a
// journal or binds a listener, and the refusal must not disclose the endpoint
// or the credential.
func TestGenericChatRefusesNonPublicUpstream(t *testing.T) {
	t.Setenv("GO_ROUTER_GENERIC_CHAT_KEY", "fixture-upstream-key")
	for _, base := range []string{
		"https://169.254.169.254/latest/meta-data",
		"https://100.100.100.200/latest/meta-data",
		"https://10.1.2.3:8443/v1",
		"https://[::1]:8443/v1",
		"https://localhost:8443/v1",
	} {
		t.Run(base, func(t *testing.T) {
			dir := ssrfJournal(t, "chat")
			routes, cleanup, err := openProviderChat("custom", "one", base, "", "", "", "", dir, nil, openCodeGoFlags{}, nil, false, providerChatSettings{}, nodeObservability{})
			if routes != nil || cleanup != nil || err == nil {
				t.Fatal("internal upstream accepted")
			}
			if !errors.Is(err, netpolicy.ErrBlocked) {
				t.Fatalf("refusal is not a destination refusal: %v", err)
			}
			if strings.Contains(err.Error(), base) || strings.Contains(err.Error(), "fixture-upstream-key") {
				t.Fatalf("refusal echoed configuration: %q", err.Error())
			}
			// The journal must be free: nothing was opened for a refused start.
			j, err := attemptlog.Open(dir)
			if err != nil {
				t.Fatalf("journal remained locked after a refusal: %v", err)
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			// The same destination is accepted only with the explicit opt-in.
			routes, cleanup, err = openProviderChat("custom", "one", base, "", "", "", "", dir, nil, openCodeGoFlags{}, nil, false, providerChatSettings{allowPrivateUpstream: true}, nodeObservability{})
			if err != nil || routes == nil || cleanup == nil {
				t.Fatalf("explicit opt-in refused the destination: %v", err)
			}
			cleanup()
		})
	}
}

func TestEmbeddingsRefusesNonPublicEndpoint(t *testing.T) {
	t.Setenv("GO_ROUTER_EMBEDDINGS_KEY", "fixture-embeddings-key")
	dir := ssrfJournal(t, "embeddings")
	o := embeddingOptions{route: embeddingflight.Route{Provider: "custom-embedding-demo", Model: "alias", ConnectionID: "emb-1", BaseURL: "https://169.254.169.254/latest/meta-data"}, journal: dir}
	s, cleanup, err := prepareEmbeddings("127.0.0.1:0", o, nil, nodeObservability{})
	if s != nil || cleanup != nil || err == nil {
		t.Fatal("internal Embeddings endpoint accepted")
	}
	if !errors.Is(err, netpolicy.ErrBlocked) {
		t.Fatalf("refusal is not a destination refusal: %v", err)
	}
	if strings.Contains(err.Error(), "169.254.169.254") || strings.Contains(err.Error(), "fixture-embeddings-key") {
		t.Fatalf("refusal echoed configuration: %q", err.Error())
	}
	j, err := attemptlog.Open(dir)
	if err != nil {
		t.Fatalf("journal remained locked after a refusal: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
}
