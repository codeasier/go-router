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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/embeddingflight"
)

// The caller supplies a stock compiled go-router, not a fake router handler.
// All credentials and both system-trusted HTTPS origins are local fixtures.
func testGenericChatAndEmbeddings(t *testing.T, bin string) {
	tmp := t.TempDir()
	const provider = "openai-compatible-mixed"
	const chatKey, embKey = "chat-fixture-only", "embedding-fixture-only"
	const chatID, embID = provider + "/z-chat", provider + "/a-embed"
	const chatPath, embPath = "/v1/chat/completions", "/v1/embeddings"
	const chatReply = `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hello"}}]}`
	const embReply = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5]}],"usage":{"total_tokens":1}}`
	var chatCalls, embCalls atomic.Int32
	entered, canceled := make(chan struct{}), make(chan struct{})
	journal := func(name string) string {
		dir := filepath.Join(tmp, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(bin, "-init-provider-journal", dir).CombinedOutput(); err != nil {
			t.Fatalf("init: %s %v", out, err)
		}
		return dir
	}
	cj, ej := journal("chat"), journal("embeddings")
	fixture := func(op, dest, key, upstream, id, connection, dir, reply string, calls *atomic.Int32) *httptest.Server {
		s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			body, err := io.ReadAll(r.Body)
			var m map[string]any
			expectedHeader := ""
			if op == "chat" {
				expectedHeader = "chat-only"
			}
			if r.Method != "POST" || r.URL.RequestURI() != dest || r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("Cookie") != "" || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-Tenant") != expectedHeader || err != nil || json.Unmarshal(body, &m) != nil || m["model"] != upstream {
				t.Error("wrong method, destination, model, credential or header binding at", op)
			}
			// Inspect the journal independently while the upstream is handling
			// the attempt, before it produces any kind of response.
			data, err := os.ReadFile(filepath.Join(dir, "dispatch-intents.v1"))
			lines := journalIntentLines(t, data)
			if err != nil || len(lines) != int(n)+1 {
				t.Errorf("%s: missing/extra durable intent", op)
			} else {
				sum, record, ok := bytes.Cut(lines[len(lines)-1], []byte("\t"))
				digest := sha256.Sum256(record)
				var rec attemptlog.Record
				if !ok || string(sum) != hex.EncodeToString(digest[:]) || json.Unmarshal(record, &rec) != nil || rec.Intent.Operation != op || rec.Intent.Model != id || rec.Intent.ConnectionID != connection || rec.Intent.Provider != provider || rec.Intent.BodyDigest != sha256.Sum256(body) {
					t.Error("wrong intent in", op)
				}
			}
			if bytes.Contains(data, []byte(chatKey)) || bytes.Contains(data, []byte(embKey)) {
				t.Error("credential in journal")
			}
			w.Header().Set("Content-Type", "application/json")
			if op == "embeddings" && m["input"] == "hold" {
				_, _ = io.WriteString(w, `{"data":`)
				w.(http.Flusher).Flush()
				close(entered)
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-time.After(6 * time.Second):
					t.Error("upstream not canceled")
				}
				return
			}
			_, _ = io.WriteString(w, reply)
		}))
		t.Cleanup(s.Close)
		return s
	}
	cs := fixture("chat", "/chat/v1/chat/completions", chatKey, "z-chat", chatID, provider, cj, chatReply, &chatCalls)
	es := fixture("embeddings", "/emb/v1/embeddings", embKey, "private-embed", embID, "emb-node", ej, embReply, &embCalls)
	ca := filepath.Join(tmp, "roots.pem")
	var bundle bytes.Buffer
	for _, s := range []*httptest.Server{cs, es} {
		if err := pem.Encode(&bundle, &pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(ca, bundle.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	env := []string{"SSL_CERT_FILE=" + ca, "SSL_CERT_DIR=" + tmp, "GO_ROUTER_GENERIC_CHAT_KEY=" + chatKey, "GO_ROUTER_EMBEDDINGS_KEY=" + embKey,
		`GO_ROUTER_GENERIC_CHAT_HEADERS_JSON={"X-Tenant":"chat-only"}`, "HTTPS_PROXY=http://127.0.0.1:1"}
	args := []string{"-generic-chat-provider", provider, "-generic-chat-models", "z-chat", "-generic-chat-base-url", cs.URL + "/chat/v1", "-generic-chat-journal", cj, "-allow-private-upstreams",
		"-embeddings-provider", provider, "-embeddings-model", "a-embed", "-embeddings-upstream-model", "private-embed", "-embeddings-base-url", es.URL + "/emb/v1", "-embeddings-connection", "emb-node", "-embeddings-journal", ej, "-allow-private-upstreams"}
	negative := func(name, reason, addr string, arg, vars []string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, append([]string{"-addr", addr}, arg...)...)
		cmd.Env = vars
		out, err := cmd.CombinedOutput()
		if err == nil || ctx.Err() != nil || !bytes.Contains(out, []byte(reason)) || bytes.Contains(out, []byte(chatKey)) || bytes.Contains(out, []byte(embKey)) {
			t.Fatalf("%s did not fail cleanly at startup", name)
		}
	}
	replace := func(flag, value string) []string {
		a := slices.Clone(args)
		a[slices.Index(a, flag)+1] = value
		return a
	}
	const loop = "127.0.0.1:20128"
	negative("duplicate qualified model", "duplicate qualified", loop, replace("-generic-chat-models", "z-chat,a-embed"), env)
	negative("same journal", "separate journals", loop, replace("-embeddings-journal", cj), env)
	negative("external listener", "numeric loopback", "0.0.0.0:20128", args, env)
	negative("ambient strict proxy", "does not support the generic Chat strict proxy", loop, args, append(slices.Clone(env), "GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL="))
	negative("explicit empty Chat model list", "requires nonempty options", loop, replace("-generic-chat-models", ""), env)
	if chatCalls.Load() != 0 || embCalls.Load() != 0 {
		t.Fatal("invalid invocations dialed upstreams")
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	start := func() (string, func()) {
		t.Helper()
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()
		cmd := exec.Command(bin, append([]string{"-addr", addr}, args...)...)
		cmd.Env = env
		var logs bytes.Buffer
		cmd.Stdout = &logs
		cmd.Stderr = &logs
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var waitErr error
		go func() { waitErr = cmd.Wait(); close(done) }()
		stopped := false
		stop := func() {
			if stopped {
				return
			}
			stopped = true
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(12 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				t.Error("shutdown timeout")
			}
			if waitErr != nil || strings.Contains(logs.String(), chatKey) || strings.Contains(logs.String(), embKey) {
				t.Error("process exit or log redaction failure")
			}
		}
		t.Cleanup(stop)
		url := "http://" + addr
		end := time.Now().Add(4 * time.Second)
		for time.Now().Before(end) {
			select {
			case <-done:
				t.Fatal("exited before ready")
			default:
			}
			r, err := client.Get(url + "/readyz")
			if err == nil {
				b, e := io.ReadAll(r.Body)
				r.Body.Close()
				if e == nil && r.StatusCode == 200 && embeddingEqualJSON(b, []byte(`{"ready":true}`)) {
					return url, stop
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("not locally ready")
		return "", nil
	}
	base, stop := start()
	request := func(ctx context.Context, path, body, guard string) (int, []byte, error) {
		method := "POST"
		if body == "" {
			method = "GET"
		}
		r, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		r.Header.Set("Authorization", "Bearer client-only")
		r.Header.Set("Cookie", "in=client")
		r.Header.Set("Idempotency-Key", "client-only")
		r.Header.Set("X-Tenant", "inbound")
		switch guard {
		case "origin":
			r.Header.Set("Origin", "https://browser.invalid")
		case "host":
			r.Host = "not-this-listener.invalid"
		}
		resp, err := client.Do(r)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, e := io.ReadAll(resp.Body)
		return resp.StatusCode, b, e
	}
	expect := func(path, body, guard string, status int, want string) {
		t.Helper()
		s, b, err := request(context.Background(), path, body, guard)
		if err != nil || s != status || (want != "" && !embeddingEqualJSON(b, []byte(want))) {
			t.Fatalf("%s: %d %s %v", path, s, b, err)
		}
	}
	list := fmt.Sprintf(`{"object":"list","data":[{"id":%q,"object":"model","owned_by":%q},{"id":%q,"object":"model","owned_by":%q}]}`, embID, provider, chatID, provider)
	chatBody := fmt.Sprintf(`{"model":%q,"stream":false,"messages":[{"role":"user","content":"hi"}]}`, chatID)
	embBody := fmt.Sprintf(`{"model":%q,"input":"hi"}`, embID)
	expect("/v1/models", "", "", 200, list)
	for _, guard := range []string{"origin", "host"} {
		expect(chatPath, chatBody, guard, 403, "")
		expect(embPath, embBody, guard, 403, "")
	}
	expect(chatPath, strings.Replace(chatBody, chatID, embID, 1), "", 404, "")
	expect(embPath, strings.Replace(embBody, embID, chatID, 1), "", 404, "")
	if chatCalls.Load() != 0 || embCalls.Load() != 0 {
		t.Fatal("discovery/crossed/unguarded call sent upstream")
	}
	expect(embPath, embBody, "", 200, embReply)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, err := request(ctx, embPath, strings.Replace(embBody, `"hi"`, `"hold"`, 1), "")
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("Embeddings never reached the fixture")
	}
	// Chat must complete while the other operation is still in flight.
	expect(chatPath, chatBody, "", 200, chatReply)
	cancel()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not see caller cancellation")
	}
	if err := <-result; err == nil || chatCalls.Load() != 1 || embCalls.Load() != 2 {
		t.Fatal("unexpected dispatch, replay or cancel result")
	}
	stop()
	// Both existing logs reopen; discovery neither emits nor replays intent.
	before := make(map[string][]byte)
	for _, dir := range []string{cj, ej} {
		b, err := os.ReadFile(filepath.Join(dir, "dispatch-intents.v1"))
		if err != nil {
			t.Fatal(err)
		}
		before[dir] = b
	}
	base, stop = start()
	expect("/v1/models", "", "", 200, list)
	stop()
	for dir, prior := range before {
		b, err := os.ReadFile(filepath.Join(dir, "dispatch-intents.v1"))
		if err != nil || !bytes.Equal(b, prior) {
			t.Fatal("journal changed on restart")
		}
	}
	if chatCalls.Load() != 1 || embCalls.Load() != 2 {
		t.Fatal("startup replay")
	}
}

// Exercise failure cleanup in the same process so an operating-system process
// exit cannot hide a leaked journal lock after either lane was acquired.
func TestCoexistFailureReleasesBothJournals(t *testing.T) {
	t.Setenv("GO_ROUTER_GENERIC_CHAT_KEY", "local-chat-credential")
	t.Setenv("GO_ROUTER_EMBEDDINGS_KEY", "local-embedding-credential")
	const provider = "openai-compatible-demo"
	var dirs []string
	for _, name := range []string{"chat", "embedding"} {
		d := filepath.Join(t.TempDir(), name)
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
		j, err := attemptlog.Create(d)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, d)
	}
	o := embeddingOptions{route: embeddingflight.Route{Provider: provider, Model: "embed", ConnectionID: "emb-node", BaseURL: "https://embed.invalid/v1"}, journal: dirs[1]}
	for _, tc := range []struct{ model, addr, reason string }{{"embed", "127.0.0.1:2", "duplicate qualified"}, {"chat", "127.0.0.1:0", "numeric loopback"}} {
		c := embeddingChatFlags{provider: provider, models: tc.model, base: "https://chat.invalid/v1", journal: dirs[0]}
		s, cleanup, err := prepareEmbeddings(tc.addr, o, &c, nodeObservability{})
		if s != nil || cleanup != nil || err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Fatal("unexpected startup result", err)
		}
		for _, d := range dirs {
			j, err := attemptlog.Open(d)
			if err != nil {
				t.Fatalf("journal remained locked after %s", tc.reason)
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
}
