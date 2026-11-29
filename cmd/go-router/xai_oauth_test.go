package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/oauthconnection"
)

const xaiPilotHost = "127.0.0.1:20128"

func TestOperatorXAIOAuthNeedsTrustedDependencies(t *testing.T) {
	var nilOperator *operatorXAIOAuth
	for _, o := range []*operatorXAIOAuth{nilOperator, {}, {account: "acct", connectionID: "slot", models: []string{"grok-4"}}} {
		if _, err := o.connection(); err == nil {
			t.Error("accepted metadata without a trusted source")
		}
	}
}

func TestOperatorXAIOAuthStartup(t *testing.T) {
	ctx := t.Context()
	privateDir := func() string {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	store, err := oauthconnection.InitializeFileStore(ctx, privateDir(), bytes.Repeat([]byte{0x36}, 32))
	if errors.Is(err, oauthconnection.ErrFileStoreUnsupported) {
		t.Skip("requires a supported local filesystem for the encrypted store")
	}
	if err != nil {
		t.Fatal(err)
	}
	journal := privateDir()
	j, err := attemptlog.Create(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	// Use fixture values only. The explicit OAuth call has no dependency on
	// the existing API-key env, even if one is configured for another mode.
	t.Setenv("GO_ROUTER_XAI_CHAT_KEY", "fixture-static-xai")
	t.Setenv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL", "")
	if err := os.Unsetenv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL"); err != nil {
		t.Fatal(err)
	}
	bound := oauthconnection.Key{Provider: "xai", Account: "operator-acct", Connection: "operator-slot"}
	calls := 0
	operator := operatorXAIOAuth{
		account: bound.Account, connectionID: bound.Connection, models: []string{"grok-4"}, store: store,
		exchange: func(_ context.Context, k oauthconnection.Key, r oauthconnection.Secret) (oauthconnection.Credentials, error) {
			calls++
			if k != bound || r.Reveal() != "fixture-refresh" {
				t.Error("refresh used wrong key or record")
			}
			return oauthconnection.Credentials{}, errors.New("fixture-private-response")
		},
		refreshBefore: time.Minute,
	}
	for _, tc := range []struct {
		name, addr, apiModels string
		edit                  func(*operatorXAIOAuth)
	}{
		{"no exchange", xaiPilotHost, "", func(o *operatorXAIOAuth) { o.exchange = nil }},
		{"no store", xaiPilotHost, "", func(o *operatorXAIOAuth) { o.store = nil }},
		{"no account", xaiPilotHost, "", func(o *operatorXAIOAuth) { o.account = "" }},
		{"scope path", xaiPilotHost, "", func(o *operatorXAIOAuth) { o.connectionID = "a/b" }},
		{"invalid margin", xaiPilotHost, "", func(o *operatorXAIOAuth) { o.refreshBefore = -time.Second }},
		{"media not Chat", xaiPilotHost, "", func(o *operatorXAIOAuth) { o.models = []string{"grok-imagine-video"} }},
		{"duplicate model", xaiPilotHost, "", func(o *operatorXAIOAuth) { o.models = []string{"grok-4", "grok-4"} }},
		{"overlong model list", xaiPilotHost, "", func(o *operatorXAIOAuth) { o.models = make([]string, 129) }},
		{"two modes", xaiPilotHost, "grok-3", nil},
		{"public listener", "0.0.0.0:20128", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := operator
			if tc.edit != nil {
				tc.edit(&o)
			}
			s, cleanup, err := prepareProviderChat(tc.addr, "", "", "", "", tc.apiModels, "", "", journal, nil, openCodeGoFlags{}, &o, false)
			if err == nil || s != nil || cleanup != nil {
				t.Fatal("invalid composition did not fail closed")
			}
		})
	}
	t.Run("no generic proxy", func(t *testing.T) {
		t.Setenv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL", "https://fixture.invalid")
		s, cleanup, err := prepareProviderChat(xaiPilotHost, "", "", "", "", "", "", "", journal, nil, openCodeGoFlags{}, &operator, false)
		if err == nil || s != nil || cleanup != nil {
			t.Fatal("native OAuth with generic strict proxy accepted")
		}
	})

	// A static credential alone cannot select either mode; when static mode
	// is explicitly configured it still lists its own models without OAuth.
	if s, cleanup, err := prepareProviderChat(xaiPilotHost, "", "", "", "", "", "", "", journal, nil, openCodeGoFlags{}, nil, false); err == nil || s != nil || cleanup != nil {
		t.Fatal("an ambient key enabled native OAuth")
	}
	static, cleanup, err := prepareProviderChat(xaiPilotHost, "", "", "", "", "grok-3", "", "", journal, nil, openCodeGoFlags{}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	request := func(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://"+xaiPilotHost+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Account", "spoof-acct")
		r.Header.Set("X-Connection", "spoof-slot")
		r.Header.Set("Authorization", "Bearer fixture-ingress-only")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := request(static.Handler(), "GET", "/v1/models", "")
	cleanup()
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"xai/grok-3"`) || strings.Contains(w.Body.String(), "grok-4") {
		t.Fatal("API-key catalog changed")
	}
	srv, cleanup, err := prepareProviderChat(xaiPilotHost, "", "", "", "", "", "", "", journal, nil, openCodeGoFlags{}, &operator, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	operator.models[0] = "grok-3"
	operator.account = "post-startup-change"
	w = request(srv.Handler(), "GET", "/v1/models", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"xai/grok-4"`) || strings.Contains(w.Body.String(), "grok-3") || strings.Contains(w.Body.String(), bound.Account) || strings.Contains(w.Body.String(), bound.Connection) {
		t.Fatal("catalog not isolated")
	}
	body := `{"model":"xai/grok-4","messages":[{"role":"user","content":"fixture"}]}`
	call := func() {
		t.Helper()
		w := request(srv.Handler(), "POST", "/v1/chat/completions", body)
		if w.Code != 503 || !strings.Contains(w.Body.String(), "upstream configuration unavailable") || strings.Contains(w.Body.String(), "fixture-") || strings.Contains(w.Body.String(), "operator-") {
			t.Fatal("failed credential did not stop dispatch cleanly")
		}
	}
	call()
	if calls != 0 {
		t.Fatal("initial configuration or absent record called the exchange")
	}
	// Seed only this disposable, previously empty store. A failed exchange must
	// leave a durable fence and cannot fall back to the ambient API key.
	access, err := oauthconnection.NewSecret("fixture-expired")
	if err != nil {
		t.Fatal(err)
	}
	refresh, err := oauthconnection.NewSecret("fixture-refresh")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Initialize(ctx, oauthconnection.Credentials{Key: bound, Access: access, Refresh: refresh, ExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	call()
	call()
	r, err := store.Load(ctx, bound)
	if err != nil || !r.Pending || r.Revision != 2 || calls != 1 {
		t.Fatal("exact connection not fenced once")
	}
}
