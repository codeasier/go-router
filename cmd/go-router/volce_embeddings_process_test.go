//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/openaichat"
)

const (
	volceMixedChatKey = "volce-fixture-only"
	volceMixedEmbKey  = "vector-fixture-only"
	volceMixedChatID  = "volceapi/kimi-k3"
	volceMixedEmbID   = "custom-embedding-local/z-vector"
	volceMixedChatReq = `{"model":"volceapi/kimi-k3","messages":[{"role":"user","content":"fixture"}],"temperature":0.5}`
	volceMixedEmbReq  = `{"model":"custom-embedding-local/z-vector","input":"fixture"}`
)

// Build a second, quarantined fixture binary. It differs only at the same
// fixed-host dial seam used by singlepilot's Volce TLS test. The first binary
// is built normally; the shipped source supports no override.
func buildVolceCoexistFixture(t *testing.T, tmp string) string {
	t.Helper()
	src, err := filepath.Abs("../../internal/singlepilot/chat.go")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	old := []byte("return routedConnectionRoutes(log, chatTransport(netpolicy.Policy{AllowPrivate: options.AllowPrivateUpstream}), 30*time.Second, options.ModelAliases, slots, nil, options, connections...)")
	if bytes.Count(b, old) != 1 {
		t.Fatal("native test seam moved")
	}
	replacement := bytes.Replace(b, old, []byte("return routedConnectionRoutes(log, volceFixtureTransport(), 30*time.Second, options.ModelAliases, slots, nil, options, connections...)"), 1)
	hook := `package singlepilot
import ("context"; "crypto/tls"; "net"; "net/http"; "net/url"; "os"; "github.com/codeasier/go-router/internal/netpolicy"; "github.com/codeasier/go-router/internal/openaichat")
func volceFixtureTransport() *http.Transport {
    t := chatTransport(netpolicy.Policy{AllowPrivate: true})
    t.TLSClientConfig = &tls.Config{ServerName:"example.com"} // httptest cert; trust supplied only to this process
    fixed, _ := url.Parse(openaichat.VolceChatBaseURL)
    peer := os.Getenv("GO_ROUTER_TEST_VOLCE_TLS_PEER")
    host, _, err := net.SplitHostPort(peer)
    t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
        if network != "tcp" || addr != fixed.Host+":443" || err != nil || host != "127.0.0.1" { return nil, net.ErrClosed }
        return (&net.Dialer{}).DialContext(ctx,"tcp4",peer)
    }
    return t
}
`
	write := func(name string, data []byte) string {
		t.Helper()
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	names := map[string]map[string]string{"Replace": {
		src: write("chat.go", replacement),
		filepath.Join(filepath.Dir(src), "volce_fixture.go"): write("volce_fixture.go", []byte(hook)),
	}}
	data, err := json.Marshal(names)
	if err != nil {
		t.Fatal(err)
	}
	overlay := write("overlay.json", data)
	bin := filepath.Join(tmp, "go-router-volce-test-only")
	build := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-overlay", overlay, "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("fixture build: %v %s", err, out)
	}
	return bin
}

func testVolceChatAndEmbeddings(t *testing.T, stock string) {
	tmp := t.TempDir()
	journal := func(name string) string {
		t.Helper()
		dir := filepath.Join(tmp, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(stock, "-init-provider-journal", dir).CombinedOutput(); err != nil {
			t.Fatalf("initialize journal: %v %s", err, out)
		}
		return dir
	}
	cj, ej := journal("volce"), journal("embeddings")
	volceURL, err := url.Parse(openaichat.VolceChatBaseURL)
	if err != nil {
		t.Fatal(err)
	}
	a, e := &atomic.Int32{}, &atomic.Int32{}
	entered, canceled := make(chan struct{}), make(chan struct{})
	observe := func(op, journal, model, connection string, body []byte, seen int32) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(journal, "dispatch-intents.v1"))
		rows := journalIntentLines(t, data)
		if err != nil || len(rows) != 1+int(seen) {
			t.Error("upstream was called without exactly one durable intent")
			return
		}
		sum, raw, ok := bytes.Cut(rows[len(rows)-1], []byte("\t"))
		digest := sha256.Sum256(raw)
		var record attemptlog.Record
		if !ok || string(sum) != hex.EncodeToString(digest[:]) || json.Unmarshal(raw, &record) != nil ||
			record.Intent.Model != model || record.Intent.ConnectionID != connection || record.Intent.Operation != op ||
			record.Intent.BodyDigest != sha256.Sum256(body) || strings.Contains(string(data), volceMixedChatKey) ||
			strings.Contains(string(data), volceMixedEmbKey) {
			t.Error("incorrect or non-private lane intent")
		}
	}
	const chunk = `data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"fixture-chat"}}]}` + "\n\n"
	chatPeer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen := a.Add(1)
		data, readErr := io.ReadAll(r.Body)
		if readErr != nil || r.TLS == nil || r.TLS.ServerName != "example.com" || r.Host != volceURL.Host ||
			r.Method != "POST" || r.URL.RequestURI() != "/v1/chat/completions" ||
			r.Header.Get("Authorization") != "Bearer "+volceMixedChatKey || volceMixedForeignHeaders(r) ||
			!bytes.Contains(data, []byte(`"model":"kimi-k3"`)) || !bytes.Contains(data, []byte(`"temperature":1`)) {
			t.Error("wrong Volce TLS authority, wire model, credentials or forwarded headers")
		}
		observe("chat", cj, volceMixedChatID, "volceapi", data, seen)
		if strings.Contains(string(data), "hold-chat") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, chunk)
			w.(http.Flusher).Flush()
			close(entered)
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-time.After(5 * time.Second):
				t.Error("Volce stream not canceled")
			}
			return
		}
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, chunk+"data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"fixture-chat"}}]}`)
	}))
	defer chatPeer.Close()
	embPeer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen := e.Add(1)
		data, readErr := io.ReadAll(r.Body)
		if readErr != nil || r.TLS == nil || r.Method != "POST" || r.URL.RequestURI() != "/vec/v1/embeddings" ||
			r.Header.Get("Authorization") != "Bearer "+volceMixedEmbKey || volceMixedForeignHeaders(r) ||
			!bytes.Contains(data, []byte(`"model":"real-vector"`)) {
			t.Error("wrong Embeddings TLS route, credentials, model or forwarded headers")
		}
		observe("embeddings", ej, volceMixedEmbID, "vector-slot", data, seen)
		if strings.Contains(string(data), "fail-emb") {
			w.WriteHeader(503)
			_, _ = io.WriteString(w, "fixture-private-upstream")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5]}],"usage":{"total_tokens":1}}`)
	}))
	defer embPeer.Close()
	if chatPeer.Listener.Addr().String() == embPeer.Listener.Addr().String() {
		t.Fatal("expected two distinct loopback TLS origins")
	}
	ca := filepath.Join(tmp, "roots.pem")
	f, err := os.OpenFile(ca, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	for _, peer := range []*httptest.Server{chatPeer, embPeer} {
		if err := pem.Encode(f, &pem.Block{Type: "CERTIFICATE", Bytes: peer.Certificate().Raw}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	env := []string{"GO_ROUTER_VOLCE_CHAT_KEY=" + volceMixedChatKey, "GO_ROUTER_EMBEDDINGS_KEY=" + volceMixedEmbKey,
		"SSL_CERT_FILE=" + ca, "SSL_CERT_DIR=" + tmp}
	chat := []string{"-volce-chat-models", "kimi-k3,deepseek-v3.2", "-generic-chat-journal", cj}
	embed := []string{"-embeddings-provider", "custom-embedding-local", "-embeddings-model", "z-vector",
		"-embeddings-upstream-model", "real-vector", "-embeddings-connection", "vector-slot", "-embeddings-base-url", embPeer.URL + "/vec/v1", "-embeddings-journal", ej, "-allow-private-upstreams"}
	args := append(slices.Clone(chat), embed...)
	replace := func(flags []string, flag, value string) []string {
		r := slices.Clone(flags)
		r[slices.Index(r, flag)+1] = value
		return r
	}
	alias := filepath.Join(tmp, "embedding-alias")
	if err := os.Symlink(ej, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, reason, addr string
		args, env          []string
	}{
		{"generic-third-mode", "cannot combine generic and native", "127.0.0.1:20128", append(slices.Clone(args), "-generic-chat-provider", "custom"), env},
		{"other-native", "can only be combined", "127.0.0.1:20128", append(slices.Clone(args), "-xai-chat-models", "grok-4"), env},
		{"blank-volce", "requires nonempty options", "127.0.0.1:20128", replace(args, "-volce-chat-models", ""), env},
		{"missing-volce-key", "invalid OpenAI-compatible bearer credential", "127.0.0.1:20128", args, env[1:]},
		{"shared-journal", "separate journals", "127.0.0.1:20128", replace(args, "-generic-chat-journal", ej), env},
		{"symlink-alias", "dispatch intent journal", "127.0.0.1:20128", replace(args, "-generic-chat-journal", alias), env},
		{"public", "numeric loopback", "0.0.0.0:20128", args, env},
		{"strict-proxy", "does not support the generic Chat strict proxy", "127.0.0.1:20128", args, append(slices.Clone(env), "GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL=")},
		{"generic-header", "require the generic Chat pilot", "127.0.0.1:20128", args, append(slices.Clone(env), `GO_ROUTER_GENERIC_CHAT_HEADERS_JSON={"X-Tenant":"fixture"}`)},
		{"metadata-secret-overlap", "credential overlaps", "127.0.0.1:20128", replace(args, "-embeddings-model", volceMixedChatKey), env},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, stock, append([]string{"-addr", tc.addr}, tc.args...)...)
			cmd.Env = tc.env
			b, err := cmd.CombinedOutput()
			if err == nil || ctx.Err() != nil || !bytes.Contains(b, []byte(tc.reason)) || !volceMixedSanitized(b) {
				t.Fatalf("configuration did not refuse startup: %s", tc.name)
			}
			for _, dir := range []string{cj, ej} {
				j, err := attemptlog.Open(dir)
				if err != nil {
					t.Fatal("invalid startup held a journal lock")
				}
				_ = j.Close()
			}
		})
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 4 * time.Second}
	defer client.CloseIdleConnections()
	request := func(ctx context.Context, base, method, path, body string, acceptSSE bool) (int, []byte, error) {
		r, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer fixture-ingress")
		r.Header.Set("Cookie", "fixture=ingress")
		r.Header.Set("Idempotency-Key", "ingress")
		r.Header.Set("X-Tenant", "ingress")
		if acceptSSE {
			r.Header.Set("Accept", "text/event-stream")
		}
		resp, err := client.Do(r)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return resp.StatusCode, b, err
	}
	expect := func(base, method, path, body string, stream bool, status int, want string) {
		t.Helper()
		code, data, err := request(t.Context(), base, method, path, body, stream)
		if err != nil || code != status || !bytes.Contains(data, []byte(want)) || !volceMixedSanitized(data) {
			t.Fatalf("wrong status/body for %s %s: got %d, want %d", method, path, code, status)
		}
	}
	const catalog = `{"object":"list","data":[{"id":"custom-embedding-local/z-vector","object":"model","owned_by":"custom-embedding-local"},{"id":"volceapi/deepseek-v3.2","object":"model","owned_by":"volceapi"},{"id":"volceapi/kimi-k3","object":"model","owned_by":"volceapi"}]}`
	checkCatalog := func(base, expected string) {
		t.Helper()
		code, b, err := request(t.Context(), base, "GET", "/v1/models", "", false)
		if err != nil || code != 200 || !embeddingEqualJSON(b, []byte(expected)) {
			t.Fatal("wrong canonical operation catalog")
		}
	}
	checkCounts := func(chat, emb int32) {
		t.Helper()
		if a.Load() != chat || e.Load() != emb {
			t.Fatalf("wrong TLS call totals: %d %d", a.Load(), e.Load())
		}
		for _, row := range []struct {
			dir  string
			want int32
		}{{cj, chat}, {ej, emb}} {
			b, err := os.ReadFile(filepath.Join(row.dir, "dispatch-intents.v1"))
			if err != nil || len(journalIntentLines(t, b)) != int(row.want)+1 || !volceMixedSanitized(b) {
				t.Fatal("incorrect durable intent total")
			}
		}
	}

	t.Run("stock-startup", func(t *testing.T) {
		base, stop := startVolceCoexist(t, stock, args, env)
		checkCatalog(base, catalog)
		expect(base, "GET", "/v1/chat/completions", "", false, 405, "")
		expect(base, "GET", "/v1/embeddings", "", false, 405, "")
		stop()
		base, stop = startVolceCoexist(t, stock, chat, env)
		checkCatalog(base, `{"object":"list","data":[{"id":"volceapi/deepseek-v3.2","object":"model","owned_by":"volceapi"},{"id":"volceapi/kimi-k3","object":"model","owned_by":"volceapi"}]}`)
		expect(base, "GET", "/v1/embeddings", "", false, 404, "")
		stop()
		checkCounts(0, 0)
	})
	t.Run("composed-two-TLS-origins", func(t *testing.T) {
		bin := buildVolceCoexistFixture(t, tmp)
		base, stop := startVolceCoexist(t, bin, args, append(slices.Clone(env), "GO_ROUTER_TEST_VOLCE_TLS_PEER="+chatPeer.Listener.Addr().String()))
		checkCatalog(base, catalog)
		for _, row := range []struct{ path, body string }{
			{"/v1/chat/completions", strings.Replace(volceMixedChatReq, volceMixedChatID, volceMixedEmbID, 1)},
			{"/v1/chat/completions", strings.Replace(volceMixedChatReq, volceMixedChatID, "volce/kimi-k3", 1)},
			{"/v1/embeddings", strings.Replace(volceMixedEmbReq, volceMixedEmbID, volceMixedChatID, 1)},
			{"/v1/embeddings", strings.Replace(volceMixedEmbReq, "z-vector", "real-vector", 1)},
		} {
			expect(base, "POST", row.path, row.body, false, 404, "")
		}
		expect(base, "POST", "/v1/responses", volceMixedChatReq, false, 400, "")
		checkCounts(0, 0)
		expect(base, "POST", "/v1/chat/completions", volceMixedChatReq, false, 200, "fixture-chat")
		expect(base, "POST", "/v1/embeddings", volceMixedEmbReq, false, 200, `"embedding":[0.5]`)
		expect(base, "POST", "/v1/chat/completions", strings.TrimSuffix(volceMixedChatReq, "}")+`,"stream":true}`, true, 200, "[DONE]")
		expect(base, "POST", "/v1/embeddings", strings.Replace(volceMixedEmbReq, "fixture", "fail-emb", 1), false, 503, "embedding upstream rejected request")
		expect(base, "POST", "/v1/chat/completions", volceMixedChatReq, false, 200, "fixture-chat")
		body := strings.Replace(volceMixedChatReq, "fixture", "hold-chat", 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			_, _, _ = request(ctx, base, "POST", "/v1/chat/completions", strings.TrimSuffix(body, "}")+`,"stream":true}`, true)
			close(done)
		}()
		select {
		case <-entered:
		case <-time.After(4 * time.Second):
			t.Fatal("Volce cancel fixture not entered")
		}
		cancel()
		select {
		case <-canceled:
		case <-time.After(4 * time.Second):
			t.Fatal("Volce cancel not propagated")
		}
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Fatal("canceled frontend request stuck")
		}
		expect(base, "POST", "/v1/embeddings", volceMixedEmbReq, false, 200, `"embedding":[0.5]`)
		checkCounts(4, 3)
		stop()
		base, stop = startVolceCoexist(t, stock, args, env)
		checkCatalog(base, catalog)
		stop()
		checkCounts(4, 3)
	})
}

func volceMixedForeignHeaders(r *http.Request) bool {
	return r.Header.Get("Cookie") != "" || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-Tenant") != ""
}

func volceMixedSanitized(b []byte) bool {
	for _, value := range []string{volceMixedChatKey, volceMixedEmbKey, "fixture-private-upstream"} {
		if bytes.Contains(b, []byte(value)) {
			return false
		}
	}
	return true
}

func startVolceCoexist(t *testing.T, bin string, args, env []string) (string, func()) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, bin, append([]string{"-addr", addr}, args...)...)
	cmd.Env = env
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		defer cancel()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-done:
			if err != nil || !volceMixedSanitized(logs.Bytes()) {
				t.Error("unclean subprocess shutdown or credential disclosure")
			}
		case <-time.After(6 * time.Second):
			cancel()
			<-done
			t.Error("subprocess shutdown timed out")
		}
	}
	t.Cleanup(stop)
	base := "http://" + addr
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: time.Second}
	defer client.CloseIdleConnections()
	for until := time.Now().Add(4 * time.Second); time.Now().Before(until); {
		select {
		case <-done:
			stopped = true
			cancel()
			t.Fatal("exited before locally ready")
		default:
		}
		r, err := client.Get(base + "/readyz")
		if err == nil {
			b, e := io.ReadAll(r.Body)
			r.Body.Close()
			if e == nil && r.StatusCode == 200 && embeddingEqualJSON(b, []byte(`{"ready":true}`)) {
				return base, stop
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("listener never became ready")
	return "", nil
}
