//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

func TestChatModelAliasesStockExecutable(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "go-router")
	if out, err := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build stock executable: %s (%v)", out, err)
	}
	journal := func(name string) string {
		t.Helper()
		path := filepath.Join(tmp, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		j, err := attemptlog.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cj, ej := journal("chat"), journal("embed")
	const model, alias, vector = "alias-local/chat-a", "work", "custom-embedding-local/vector"
	var calls, embeddings, alternate atomic.Int32
	hashes := make(chan [32]byte, 8)
	entered, canceled := make(chan struct{}), make(chan struct{})
	trap := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		alternate.Add(1)
		t.Error("redirect or fallback dialed alternate fixture")
		w.WriteHeader(500)
	}))
	defer trap.Close()
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		b, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.URL.RequestURI() != "/chat/v1/chat/completions" ||
			r.Header.Get("Authorization") != "Bearer "+volceMixedChatKey || volceMixedForeignHeaders(r) ||
			!bytes.Contains(b, []byte(`"model":"chat-a"`)) || bytes.Contains(b, []byte(`"model":"work"`)) {
			t.Error("alias changed selected transport, upstream model, or credentials")
		}
		digest := sha256.Sum256(b)
		hashes <- digest
		data, err := os.ReadFile(filepath.Join(cj, "dispatch-intents.v1"))
		lines := journalIntentLines(t, data)
		if err != nil || len(lines) != int(n)+1 {
			t.Error("alias dispatch missing durable intent")
		} else {
			sum, body, ok := bytes.Cut(lines[len(lines)-1], []byte("\t"))
			want := sha256.Sum256(body)
			var i attemptlog.Record
			if !ok || string(sum) != hex.EncodeToString(want[:]) || json.Unmarshal(body, &i) != nil ||
				i.Intent.Model != model || i.Intent.Provider != "alias-local" || i.Intent.ConnectionID != "alias-local" ||
				i.Intent.Operation != "chat" || i.Intent.BodyDigest != digest || !volceMixedSanitized(data) {
				t.Error("alias did not retain the exact canonical journal binding")
			}
		}
		switch {
		case bytes.Contains(b, []byte("redirect-fixture")):
			w.Header().Set("Location", trap.URL)
			w.WriteHeader(307)
		case bytes.Contains(b, []byte("hold-fixture")):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"started"}}]}`+"\n\n")
			w.(http.Flusher).Flush()
			close(entered)
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-time.After(5 * time.Second):
				t.Error("canceled alias not propagated to bound transport")
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"fixture-chat"}}]}`)
		}
	}))
	defer peer.Close()
	embed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embeddings.Add(1)
		b, err := io.ReadAll(r.Body)
		if err != nil || r.URL.RequestURI() != "/vector/v1/embeddings" || r.Header.Get("Authorization") != "Bearer "+volceMixedEmbKey ||
			!bytes.Contains(b, []byte(`"model":"upstream-v"`)) {
			t.Error("alias altered independent Embeddings lane")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5]}]}`)
	}))
	defer embed.Close()
	var trust bytes.Buffer
	for _, s := range []*httptest.Server{peer, embed} {
		if err := pem.Encode(&trust, &pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}); err != nil {
			t.Fatal(err)
		}
	}
	ca := filepath.Join(tmp, "roots.pem")
	if err := os.WriteFile(ca, trust.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	env := []string{"GO_ROUTER_GENERIC_CHAT_KEY=" + volceMixedChatKey, "GO_ROUTER_EMBEDDINGS_KEY=" + volceMixedEmbKey,
		"SSL_CERT_FILE=" + ca, "SSL_CERT_DIR=" + tmp, "GO_ROUTER_CHAT_MODEL_ALIAS=" + alias + "=" + model}
	chat := []string{"-generic-chat-provider", "alias-local", "-generic-chat-models", "chat-a", "-generic-chat-base-url", peer.URL + "/chat/v1", "-generic-chat-journal", cj, "-allow-private-upstreams"}
	emb := []string{"-embeddings-provider", "custom-embedding-local", "-embeddings-model", "vector", "-embeddings-upstream-model", "upstream-v",
		"-embeddings-connection", "vector-slot", "-embeddings-base-url", embed.URL + "/vector/v1", "-embeddings-journal", ej, "-allow-private-upstreams"}
	mixed := append(slices.Clone(chat), emb...)
	with := func(args []string, aliases ...string) []string {
		out := slices.Clone(args)
		for _, d := range aliases {
			out = append(out, "-chat-model-alias", d)
		}
		return out
	}
	tooMany := make([]string, 65)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("a%d=%s", i, model)
	}
	for _, row := range []struct {
		name, reason string
		args         []string
	}{
		{"without-chat", "require explicitly configured Chat", with(emb, alias+"="+model)},
		{"self", "invalid explicit Chat model alias", with(chat, alias+"="+alias)},
		{"canonical-collision", "invalid explicit Chat model alias", with(chat, model+"="+model)},
		{"provider-collision", "invalid explicit Chat model alias", with(chat, "alias-local="+model)},
		{"unknown-target", "invalid explicit Chat model alias", with(chat, alias+"=alias-local/missing")},
		{"embedding-target", "invalid explicit Chat model alias", with(mixed, alias+"="+vector)},
		{"chain", "invalid explicit Chat model alias", with(chat, alias+"="+model, "more="+alias)},
		{"duplicate", "invalid explicit Chat model alias", with(chat, alias+"="+model, alias+"="+model)},
		{"empty", "invalid explicit Chat model alias", with(chat, "")},
		{"oversized", "invalid explicit Chat model alias", with(chat, strings.Repeat("x", 259)+"="+model)},
		{"over-count", "invalid explicit Chat model alias", with(chat, tooMany...)},
		{"readback-redacts-malformed", "invalid explicit Chat model alias", with(chat, volceMixedChatKey+"=malformed=private")},
		{"embed-key-in-alias", "credential overlaps", with(mixed, volceMixedEmbKey+"="+model)},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			c := exec.CommandContext(ctx, bin, append([]string{"-addr", "127.0.0.1:20128"}, row.args...)...)
			c.Env = env
			b, err := c.CombinedOutput()
			if err == nil || ctx.Err() != nil || !bytes.Contains(b, []byte(row.reason)) || !volceMixedSanitized(b) {
				t.Fatal("configuration did not fail closed without leaking input")
			}
		})
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 4 * time.Second}
	defer client.CloseIdleConnections()
	request := func(ctx context.Context, base, path, body string) (int, []byte, error) {
		method := "POST"
		if body == "" {
			method = "GET"
		}
		r, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer caller-is-not-a-route")
		r.Header.Set("Cookie", "fixture=caller")
		r.Header.Set("Idempotency-Key", "never-replay")
		resp, err := client.Do(r)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return resp.StatusCode, b, err
	}
	const chatPath = "/v1/chat/completions"
	body := func(route, text string) string {
		return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, route, text)
	}
	expect := func(base, path, body string, status int, want string) {
		t.Helper()
		got, b, err := request(t.Context(), base, path, body)
		if err != nil || got != status || !bytes.Contains(b, []byte(want)) || !volceMixedSanitized(b) {
			t.Fatalf("route %s: status %d expected %d", path, got, status)
		}
	}
	check := func(c, e int32) {
		t.Helper()
		if calls.Load() != c || embeddings.Load() != e || alternate.Load() != 0 {
			t.Fatalf("unexpected upstream calls: %d/%d/%d", calls.Load(), embeddings.Load(), alternate.Load())
		}
		for _, row := range []struct {
			d string
			n int32
		}{{cj, c}, {ej, e}} {
			b, err := os.ReadFile(filepath.Join(row.d, "dispatch-intents.v1"))
			if err != nil || len(journalIntentLines(t, b)) != 1+int(row.n) || !volceMixedSanitized(b) {
				t.Fatal("unexpected number of lane intents")
			}
		}
	}
	check(0, 0)
	// Stock #70 startup also accepts an alias for its native Chat lane. No
	// native Chat POST is sent from this unmodified subprocess.
	nativeMixed := append([]string{"-volce-chat-models", "kimi-k3", "-generic-chat-journal", cj}, emb...)
	nativeEnv := append(slices.Clone(env), "GO_ROUTER_VOLCE_CHAT_KEY="+volceMixedChatKey)
	base, stop := startVolceCoexist(t, bin, with(nativeMixed, "native=volceapi/kimi-k3"), nativeEnv)
	const nativeCatalog = `{"object":"list","data":[{"id":"custom-embedding-local/vector","object":"model","owned_by":"custom-embedding-local"},{"id":"volceapi/kimi-k3","object":"model","owned_by":"volceapi"}]}`
	nativeCode, nativeModels, nativeErr := request(t.Context(), base, "/v1/models", "")
	if nativeErr != nil || nativeCode != 200 || !embeddingEqualJSON(nativeModels, []byte(nativeCatalog)) {
		t.Fatal("native alias interfered with the mixed canonical catalog")
	}
	stop()
	check(0, 0)
	base, stop = startVolceCoexist(t, bin, chat, env)
	expect(base, chatPath, body(alias, "ordinary"), 404, "unknown model")
	check(0, 0)
	stop()
	base, stop = startVolceCoexist(t, bin, with(chat, alias+"="+model), env)
	expect(base, chatPath, body(alias, "ordinary"), 200, "fixture-chat")
	check(1, 0)
	stop()
	base, stop = startVolceCoexist(t, bin, with(mixed, alias+"="+model), env)
	defer stop()
	const wantCatalog = `{"object":"list","data":[{"id":"alias-local/chat-a","object":"model","owned_by":"alias-local"},{"id":"custom-embedding-local/vector","object":"model","owned_by":"custom-embedding-local"}]}`
	code, data, err := request(t.Context(), base, "/v1/models", "")
	if err != nil || code != 200 || !embeddingEqualJSON(data, []byte(wantCatalog)) {
		t.Fatal("alias appeared in canonical model list")
	}
	expect(base, chatPath, body("Work", "ordinary"), 404, "unknown model")
	expect(base, chatPath, body(vector, "ordinary"), 404, "unknown model")
	expect(base, "/v1/responses", `{"model":"work","input":"hello"}`, 404, "")
	expect(base, "/v1/embeddings", `{"model":"work","input":"hello"}`, 404, "unknown embedding model")
	check(1, 0)
	expect(base, chatPath, body(model, "ordinary"), 200, "fixture-chat")
	if a, b := <-hashes, <-hashes; a != b {
		t.Fatal("alias changed normalized native body")
	}
	expect(base, chatPath, body(alias, "redirect-fixture"), 502, "invalid upstream")
	hold := strings.TrimSuffix(body(alias, "hold-fixture"), "}") + `,"stream":true}`
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { _, _, _ = request(ctx, base, chatPath, hold); close(done) }()
	select {
	case <-entered:
	case <-time.After(4 * time.Second):
		t.Fatal("alias cancel fixture not entered")
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(4 * time.Second):
		t.Fatal("alias cancel not propagated")
	}
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("canceled alias request stuck")
	}
	expect(base, "/v1/embeddings", `{"model":"custom-embedding-local/vector","input":"same listener"}`, 200, `"embedding":[0.5]`)
	check(4, 1)
}
