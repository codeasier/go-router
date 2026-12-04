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
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

// Launch the compiled, unmodified operator entrypoint. No test-only upstream
// hook: its TLS trust store contains a public test certificate and the token
// is a synthetic value. All sockets use numeric loopback addresses.
func TestEmbeddingsExecutable(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "go-router")
	build := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}

	t.Run("generic-chat-coexists", func(t *testing.T) { testGenericChatAndEmbeddings(t, bin) })
	t.Run("volce-chat-coexists", func(t *testing.T) { testVolceChatAndEmbeddings(t, bin) })

	journal := filepath.Join(tmp, "journal")
	if err := os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, "-init-provider-journal", journal).CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	const key = "local-fixture-key-not-real"
	const public = "custom-embedding-demo/alias"
	var calls atomic.Int32
	started, canceled := make(chan struct{}), make(chan struct{})
	type upstreamCase struct {
		response, projected []byte
		cancel              bool
	}
	cases := make(chan upstreamCase, 1)
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var c upstreamCase
		select {
		case c = <-cases:
		default:
			t.Error("unexpected upstream request")
			w.WriteHeader(500)
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.URL.RequestURI() != "/tenant/v1/embeddings" || r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("Cookie") != "" || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("upstream request binding")
		}
		if !embeddingEqualJSON(b, c.projected) {
			t.Errorf("projected request mismatch: %s != %s", b, c.projected)
		}
		// Read an independent durable receipt before returning a response. The
		// journal stores only the digest; never a provider token or client body.
		data, err := os.ReadFile(filepath.Join(journal, "dispatch-intents.v1"))
		lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
		var rec attemptlog.Record
		if err != nil || len(lines) < 2 {
			t.Error("missing intent")
		} else {
			sum, line, ok := bytes.Cut(lines[len(lines)-1], []byte("\t"))
			hash := sha256.Sum256(line)
			if !ok || hex.EncodeToString(hash[:]) != string(sum) || json.Unmarshal(line, &rec) != nil || rec.Intent.Operation != "embeddings" || rec.Intent.Model != public || rec.Intent.ConnectionID != "emb-1" || rec.Intent.BodyDigest != sha256.Sum256(b) {
				t.Error("invalid intent or digest")
			}
		}
		if bytes.Contains(data, []byte(key)) {
			t.Error("credential in journal")
		}
		w.Header().Set("Content-Type", "application/json")
		if c.cancel {
			fmt.Fprint(w, `{"partial":`)
			w.(http.Flusher).Flush()
			close(started)
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-time.After(5 * time.Second):
				t.Error("upstream not canceled")
			}
			return
		}
		w.Write(c.response)
	}))
	defer up.Close()
	ca := filepath.Join(tmp, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: up.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	env := []string{"GO_ROUTER_EMBEDDINGS_KEY=" + key, "SSL_CERT_FILE=" + ca, "SSL_CERT_DIR=" + filepath.Join(tmp, "empty-ca-dir"), "HTTPS_PROXY=http://127.0.0.1:1"}
	if err := os.Mkdir(filepath.Join(tmp, "empty-ca-dir"), 0700); err != nil {
		t.Fatal(err)
	}
	args := []string{"-embeddings-provider", "custom-embedding-demo", "-embeddings-model", "alias", "-embeddings-upstream-model", "upstream-embed", "-embeddings-connection", "emb-1", "-embeddings-base-url", up.URL + "/tenant/v1/", "-embeddings-journal", journal, "-allow-private-upstreams"}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 4 * time.Second}
	defer client.CloseIdleConnections()
	freeAddr := func() string {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()
		return addr
	}
	start := func(args []string) (string, func()) {
		t.Helper()
		addr := freeAddr()
		ctx, stop := context.WithCancel(context.Background())
		cmd := exec.CommandContext(ctx, bin, append([]string{"-addr", addr}, args...)...)
		cmd.Env = env
		var logs bytes.Buffer
		cmd.Stderr = &logs
		cmd.Stdout = &logs
		if err := cmd.Start(); err != nil {
			stop()
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		stopped := false
		shut := func() {
			if !stopped {
				stopped = true
				stop()
				<-done
				if strings.Contains(logs.String(), key) {
					t.Error("credential present in process logs")
				}
			}
		}
		t.Cleanup(shut)
		end := time.Now().Add(6 * time.Second)
		for time.Now().Before(end) {
			select {
			case <-done:
				t.Fatalf("exited before listening: %s", logs.String())
			default:
			}
			resp, err := client.Get("http://" + addr + "/healthz")
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					return "http://" + addr, shut
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("server did not start")
		return "", nil
	}
	send := func(t *testing.T, base, method, path string, b []byte) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, base+path, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer client-only")
		req.Header.Set("Cookie", "local=private")
		req.Header.Set("Idempotency-Key", "client-only")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, out
	}
	for name, bad := range map[string][]string{
		"invalid-loopback-port": append([]string{"-addr", "127.0.0.1:0"}, args...),
		"unsupported-chat-mode": append(append([]string{"-addr", freeAddr()}, args...), "-xai-chat-models", "chat-only"),
		"empty-init":            {"-init-provider-journal", ""},
		"explicit-empty":        {"-embeddings-model", ""},
		"incomplete":            {"-addr", freeAddr(), "-embeddings-provider", "custom-embedding-demo"},
	} {
		t.Run("refuse/"+name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, bad...)
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err == nil || ctx.Err() != nil || bytes.Contains(out, []byte(key)) {
				t.Fatal("invalid invocation did not fail cleanly")
			}
		})
	}
	base, stopDisabled := start(nil)
	if s, b := send(t, base, "GET", "/v1/models", nil); s != 200 || !embeddingEqualJSON(b, []byte(`{"object":"list","data":[]}`)) {
		t.Fatal("mode enabled without flags")
	}
	if s, _ := send(t, base, "POST", "/v1/embeddings", []byte("{}")); s != 404 {
		t.Fatal("default embeddings route unexpectedly mounted")
	}
	stopDisabled()
	base, stopEnabled := start(args)
	defer stopEnabled()
	if s, b := send(t, base, "GET", "/v1/models", nil); s != 200 || !embeddingEqualJSON(b, []byte(`{"object":"list","data":[{"object":"model","id":"custom-embedding-demo/alias","owned_by":"custom-embedding-demo"}]}`)) {
		t.Fatalf("invalid public catalog: %d %s", s, b)
	}
	if s, b := send(t, base, "GET", "/readyz", nil); s != 200 || !embeddingEqualJSON(b, []byte(`{"ready":true}`)) {
		t.Fatal("not locally ready")
	}
	std := []byte(`{"model":"custom-embedding-demo/alias","input":"hello"}`)
	projected := []byte(`{"model":"upstream-embed","input":"hello","encoding_format":"float"}`)
	if s, _ := send(t, base, "POST", "/v1/embeddings", []byte(`{"model":"another/alias","input":"hello"}`)); s != 404 {
		t.Fatal("unknown model dispatched")
	}
	if s, _ := send(t, base, "POST", "/v1/chat/completions", std); s != 404 {
		t.Fatal("cross-lane request accepted")
	}
	if calls.Load() != 0 {
		t.Fatal("rejected path reached upstream")
	}

	corpus, err := os.ReadFile("../../internal/embeddingwire/testdata/parity.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	requests, responses := 0, 0
	for _, line := range bytes.Split(bytes.TrimSpace(corpus), []byte("\n")) {
		var v struct {
			Kind, Name      string
			Input, Upstream json.RawMessage
			Status          int
		}
		if err := json.Unmarshal(line, &v); err != nil {
			t.Fatal(err)
		}
		switch v.Kind {
		case "request":
			requests++
		case "response":
			responses++
		default:
			t.Fatal("unknown oracle vector")
		}
		t.Run(v.Kind+"/"+v.Name, func(t *testing.T) {
			body, expectResponse, expectBody, status := std, v.Input, projected, 200
			if v.Kind == "request" {
				// The pinned upstream oracle starts after model resolution. Bind
				// its input to the live alias, never trust a caller's model route.
				var m map[string]json.RawMessage
				if err := json.Unmarshal(v.Input, &m); err != nil {
					t.Fatal(err)
				}
				m["model"] = json.RawMessage(`"custom-embedding-demo/alias"`)
				var err error
				body, err = json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				expectResponse, expectBody, status = []byte("{}"), v.Upstream, v.Status
			}
			sends := int32(0)
			before := calls.Load()
			if status == 200 {
				cases <- upstreamCase{expectResponse, expectBody, false}
				sends = 1
			}
			s, out := send(t, base, "POST", "/v1/embeddings", body)
			if s != status || calls.Load() != before+sends {
				t.Fatalf("status %d want %d, sends %d want %d", s, status, calls.Load()-before, sends)
			}
			if s == 200 {
				want := expectResponse
				if v.Kind == "response" {
					want = v.Upstream
				}
				if !embeddingEqualJSON(out, want) {
					t.Fatal("response projection mismatch")
				}
			}
		})
	}
	if requests != 44 || responses != 30 {
		t.Fatal("missing fixed oracle vectors")
	}

	t.Run("cancel-in-flight", func(t *testing.T) {
		before := calls.Load()
		cases <- upstreamCase{nil, projected, true}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/embeddings", bytes.NewReader(std))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		done := make(chan error, 1)
		go func() {
			r, err := client.Do(req)
			if r != nil {
				r.Body.Close()
			}
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("upstream not reached")
		}
		cancel()
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("client cancellation did not reach upstream")
		}
		if err := <-done; err == nil || calls.Load() != before+1 {
			t.Fatal("canceled request returned success or replayed")
		}
	})
	stopEnabled()
	before := calls.Load()
	// Restart with the same journal and system TLS checks but no trust for
	// the fixture CA. A startup model GET proves it opened the prior log;
	// the next POST must not send an HTTP request on an untrusted channel.
	env = []string{"GO_ROUTER_EMBEDDINGS_KEY=" + key, "SSL_CERT_FILE=" + filepath.Join(tmp, "no-such-ca"), "SSL_CERT_DIR=" + filepath.Join(tmp, "empty-ca-dir")}
	restarted, stopRestarted := start(args)
	defer stopRestarted()
	if code, _ := send(t, restarted, "GET", "/v1/models", nil); code != 200 || calls.Load() != before {
		t.Fatal("restart replayed an existing journal intent")
	}
	if code, out := send(t, restarted, "POST", "/v1/embeddings", std); code != 502 || calls.Load() != before || bytes.Contains(out, []byte(key)) {
		t.Fatal("untrusted TLS origin reached or credential exposed")
	}
}

func embeddingEqualJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
