package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
			s, cleanup, err := prepareProviderChat(tc.addr, "", "", "", "", tc.apiModels, "", "", journal, nil, openCodeGoFlags{}, &o, false, providerChatSettings{}, nodeObservability{})
			if err == nil || s != nil || cleanup != nil {
				t.Fatal("invalid composition did not fail closed")
			}
		})
	}
	t.Run("no generic proxy", func(t *testing.T) {
		t.Setenv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL", "https://fixture.invalid")
		s, cleanup, err := prepareProviderChat(xaiPilotHost, "", "", "", "", "", "", "", journal, nil, openCodeGoFlags{}, &operator, false, providerChatSettings{}, nodeObservability{})
		if err == nil || s != nil || cleanup != nil {
			t.Fatal("native OAuth with generic strict proxy accepted")
		}
	})

	// A static credential alone cannot select either mode; when static mode
	// is explicitly configured it still lists its own models without OAuth.
	if s, cleanup, err := prepareProviderChat(xaiPilotHost, "", "", "", "", "", "", "", journal, nil, openCodeGoFlags{}, nil, false, providerChatSettings{}, nodeObservability{}); err == nil || s != nil || cleanup != nil {
		t.Fatal("an ambient key enabled native OAuth")
	}
	static, cleanup, err := prepareProviderChat(xaiPilotHost, "", "", "", "", "grok-3", "", "", journal, nil, openCodeGoFlags{}, nil, false, providerChatSettings{}, nodeObservability{})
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
	srv, cleanup, err := prepareProviderChat(xaiPilotHost, "", "", "", "", "", "", "", journal, nil, openCodeGoFlags{}, &operator, false, providerChatSettings{}, nodeObservability{})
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

func startupPriorityStore(t *testing.T) (*oauthconnection.FileStore, string) {
	t.Helper()
	t.Setenv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL", "")
	if err := os.Unsetenv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL"); err != nil {
		t.Fatal(err)
	}
	privateDir := func() string {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	store, err := oauthconnection.InitializeFileStore(t.Context(), privateDir(), bytes.Repeat([]byte{0x35}, 32))
	if errors.Is(err, oauthconnection.ErrFileStoreUnsupported) {
		t.Skip("requires a supported local filesystem for the encrypted store")
	}
	if err != nil {
		t.Fatal(err)
	}
	dir := privateDir()
	j, err := attemptlog.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	return store, dir
}

func startupPriorityKeys() (oauthconnection.Key, oauthconnection.Key) {
	return oauthconnection.Key{Provider: "xai", Account: "primary-account", Connection: "primary-slot"},
		oauthconnection.Key{Provider: "xai", Account: "standby-account", Connection: "standby-slot"}
}

func startupPriorityCredentials(t *testing.T, key oauthconnection.Key, access, refresh string, expiry time.Time) oauthconnection.Credentials {
	t.Helper()
	a, err := oauthconnection.NewSecret(access)
	if err != nil {
		t.Fatal(err)
	}
	r, err := oauthconnection.NewSecret(refresh)
	if err != nil {
		t.Fatal(err)
	}
	return oauthconnection.Credentials{Key: key, Access: a, Refresh: r, ExpiresAt: expiry}
}

func startupPriorityIntents(t *testing.T, dir string, selected oauthconnection.Key, want int) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "dispatch-intents.v1"))
	if err != nil {
		t.Fatal(err)
	}
	head, _, ok := bytes.Cut(b, []byte("\n"))
	if !ok || string(head) != "go-router/dispatch-intents/v1" {
		t.Fatal("journal header changed")
	}
	rows := journalIntentLines(t, b)[1:]
	if len(rows) != want {
		t.Fatalf("wrong number of durable intents, expected %d", want)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		_, b, ok := bytes.Cut(row, []byte("\t"))
		var r attemptlog.Record
		if !ok || json.Unmarshal(b, &r) != nil {
			t.Fatal("unreadable intent")
		}
		in := r.Intent
		if in.Provider != selected.Provider || in.ConnectionID != selected.Connection || in.Model != "xai/grok-4" ||
			in.Operation != "chat" || in.AttemptID == "" || in.RequestID != in.AttemptID || seen[in.AttemptID] {
			t.Fatal("journal did not pin the selected connection exactly once per request")
		}
		seen[in.AttemptID] = true
	}
}

const startupPriorityChat = `{"model":"xai/grok-4","messages":[{"role":"user","content":"fixture"}]}`

func TestOperatorXAIOAuthPriorityValidation(t *testing.T) {
	store, dir := startupPriorityStore(t)
	primary, standby := startupPriorityKeys()
	valid := oauthconnection.LocalCandidate{Key: primary, Active: true, Priority: 1}
	calls := 0
	op := operatorXAIOAuth{store: store, models: []string{"grok-4"}, exchange: func(context.Context, oauthconnection.Key, oauthconnection.Secret) (oauthconnection.Credentials, error) {
		calls++
		return oauthconnection.Credentials{}, errors.New("unexpected synthetic exchange")
	}}
	for _, tc := range []struct {
		name, account, connection string
		candidates                []oauthconnection.LocalCandidate
	}{
		{"absent", "", "", nil},
		{"empty", "", "", []oauthconnection.LocalCandidate{}},
		{"account-and-snapshot", primary.Account, "", []oauthconnection.LocalCandidate{valid}},
		{"connection-and-snapshot", "", primary.Connection, []oauthconnection.LocalCandidate{valid}},
		{"explicit-key-and-snapshot", primary.Account, primary.Connection, []oauthconnection.LocalCandidate{valid}},
		{"only-inactive", "", "", []oauthconnection.LocalCandidate{{Key: primary, Priority: 1}}},
		{"wrong-provider", "", "", []oauthconnection.LocalCandidate{valid, {Key: oauthconnection.Key{Provider: "XAI", Account: "fixture", Connection: "other-slot"}, Priority: 2, Active: true}}},
		{"invalid-inactive-journal-id", "", "", []oauthconnection.LocalCandidate{valid, {Key: oauthconnection.Key{Provider: "xai", Account: "fixture", Connection: "not@journal"}, Priority: 2}}},
		{"ambiguous-priority", "", "", []oauthconnection.LocalCandidate{valid, {Key: standby, Priority: 1, Active: true}}},
		{"duplicate-connection", "", "", []oauthconnection.LocalCandidate{valid, {Key: primary, Priority: 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := op
			o.account, o.connectionID, o.candidates = tc.account, tc.connection, tc.candidates
			s, closeJournal, err := prepareProviderChat(xaiPilotHost, "", "", "", "", "", "", "", dir, nil, openCodeGoFlags{}, &o, false, providerChatSettings{}, nodeObservability{})
			if err == nil || s != nil || closeJournal != nil {
				if closeJournal != nil {
					closeJournal()
				}
				t.Fatal("incorrect operator binding exposed a listener")
			}
			if calls != 0 {
				t.Fatal("invalid startup called the exchange")
			}
			startupPriorityIntents(t, dir, primary, 0)
		})
	}
}

func TestOperatorXAIOAuthPriorityNoFallback(t *testing.T) {
	for _, mode := range []string{"missing", "disabled", "ambiguous-exchange"} {
		t.Run(mode, func(t *testing.T) {
			store, dir := startupPriorityStore(t)
			primary, standby := startupPriorityKeys()
			// Both initial secrets are expired. Even a wrong acquisition in
			// this stock transport test cannot send an upstream request.
			const primaryRefresh = "synthetic-primary-refresh"
			old := time.Now().Add(-time.Hour)
			if err := store.Initialize(t.Context(), startupPriorityCredentials(t, standby, "synthetic-standby-access", "synthetic-standby-refresh", old)); err != nil {
				t.Fatal(err)
			}
			if mode != "missing" {
				if err := store.Initialize(t.Context(), startupPriorityCredentials(t, primary, "synthetic-primary-access", primaryRefresh, old)); err != nil {
					t.Fatal(err)
				}
				if mode == "disabled" {
					if err := store.Disable(t.Context(), primary, 1); err != nil {
						t.Fatal(err)
					}
				}
			}
			calls := 0
			op := operatorXAIOAuth{store: store, models: []string{"grok-4"},
				candidates: []oauthconnection.LocalCandidate{{Key: standby, Priority: 2, Active: true}, {Key: primary, Priority: 1, Active: true}},
				exchange: func(_ context.Context, k oauthconnection.Key, r oauthconnection.Secret) (oauthconnection.Credentials, error) {
					calls++
					if k != primary || r.Reveal() != primaryRefresh {
						t.Error("exchange used a non-selected binding")
					}
					return oauthconnection.Credentials{}, errors.New("synthetic-private-failure")
				},
			}
			s, closeJournal, err := prepareProviderChat(xaiPilotHost, "", "", "", "", "", "", "", dir, nil, openCodeGoFlags{}, &op, false, providerChatSettings{}, nodeObservability{})
			if err != nil {
				t.Fatal(err)
			}
			defer closeJournal()
			startupPriorityIntents(t, dir, primary, 0)
			if calls != 0 {
				t.Fatal("startup refreshed credentials")
			}
			// After startup, replacing the selected source row with another
			// binding cannot affect which account is looked up or journaled.
			op.candidates[1] = oauthconnection.LocalCandidate{Key: standby, Priority: 1, Active: true}
			for i := 1; i <= 2; i++ {
				req := httptest.NewRequest("POST", "http://"+xaiPilotHost+"/v1/chat/completions", strings.NewReader(startupPriorityChat))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Account", standby.Account)
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, req)
				if w.Code != 503 || !strings.Contains(w.Body.String(), "upstream configuration unavailable") || strings.Contains(w.Body.String(), "synthetic-") {
					t.Fatal("unavailable selected connection did not fail safely")
				}
				startupPriorityIntents(t, dir, primary, i)
			}
			want := 0
			if mode == "ambiguous-exchange" {
				want = 1
				r, err := store.Load(t.Context(), primary)
				if err != nil || !r.Pending || r.Revision != 2 {
					t.Fatal("ambiguous exchange lost the persistent fence")
				}
			}
			if calls != want {
				t.Fatalf("want %d exchanges, got %d", want, calls)
			}
			other, err := store.Load(t.Context(), standby)
			if err != nil || other.Pending || other.Revision != 1 {
				t.Fatal("non-selected binding was claimed")
			}
		})
	}
}

func TestOperatorXAIOAuthStockStillOff(t *testing.T) {
	_, dir := startupPriorityStore(t)
	bin := filepath.Join(t.TempDir(), "go-router")
	if out, err := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("building stock executable: %s (%v)", out, err)
	}
	for _, args := range [][]string{{"-xai-oauth"}, {"-addr", xaiPilotHost, "-generic-chat-journal", dir}, {"-addr", xaiPilotHost, "-generic-chat-journal", dir, "-xai-chat-models", "grok-4"}} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = []string{"GO_ROUTER_XAI_OAUTH_ACCOUNT=fixture", "GO_ROUTER_XAI_OAUTH_CONNECTION=fixture", "GO_ROUTER_XAI_OAUTH_ACCESS_TOKEN=fixture-private"}
		out, err := cmd.CombinedOutput()
		timedOut := ctx.Err() != nil
		cancel()
		var status *exec.ExitError
		if timedOut || !errors.As(err, &status) || strings.Contains(string(out), "fixture-private") {
			t.Fatal("stock binary did not reject OAuth-only inputs")
		}
		if len(args) == 1 {
			if !strings.Contains(string(out), "flag provided but not defined: -xai-oauth") {
				t.Fatal("stock OAuth flag unexpectedly exists")
			}
		} else if !strings.Contains(string(out), "invalid provider Chat configuration") {
			t.Fatal("stock executable accepted OAuth-only settings for a provider lane")
		}
	}
	selected, _ := startupPriorityKeys()
	startupPriorityIntents(t, dir, selected, 0)
}
