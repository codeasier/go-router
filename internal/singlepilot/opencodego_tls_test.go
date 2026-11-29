package singlepilot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

// Receive a real local HTTP client request, then observe a TLS peer. Only
// this test maps the two approved authorities to a loopback listener.
func TestOpenCodeGoNativeLoopbackTLS(t *testing.T) {
	const privateKey, customKey, inbound, sid, seed, genericHeader = "oc-fixture-key", "custom-fixture-key", "caller-only", "native-session-fixture", "body-seed-fixture", "custom-operator-only"
	const jsonReply = `{"id":"chatcmpl-fixture","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
	const frames = "data: " + `{"id":"chatcmpl-fixture","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"ok"}}]}` + "\n\ndata: [DONE]\n\n"
	var calls, records atomic.Int32
	cancelled := make(chan struct{}, 1)
	cancelStarted := make(chan struct{}, 1)
	digest := sha256.Sum256([]byte("opencode-go\x00generic\x00" + seed))
	derived := "ses_" + fmt.Sprintf("%x", digest[:16])
	fallback := make(chan string, 2)
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.TLS == nil || n != records.Load() || r.Method != "POST" || r.URL.RawQuery != "" {
			t.Error("unexpected method, transport or missing committed intent")
		}
		for _, name := range []string{"Cookie", "X-Session-Id", "X-Ingress-Only", "Proxy-Authorization"} {
			if r.Header.Get(name) != "" {
				t.Errorf("unexpected inbound header %s", name)
			}
		}
		if r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("unexpected content headers")
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var body map[string]any
		if json.Unmarshal(b, &body) != nil || body["model"] != "glm-5" {
			t.Error("unexpected upstream model or invalid JSON")
		}
		s := r.Header.Get("X-Opencode-Session")
		if n == 3 { // same inbound header on a different connection is never forwarded.
			if r.Host != "custom.invalid" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+customKey || s != "" || r.Header.Get("X-Operator-Only") != genericHeader {
				t.Error("generic connection mixed with native headers or key")
			}
		} else {
			if r.Host != "opencode.ai" || r.URL.Path != "/inference/go/openai/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+privateKey || r.Header.Get("X-Operator-Only") != "" {
				t.Error("native target, credential or header isolation changed")
			}
			switch n {
			case 1:
				if s != sid {
					t.Error("lost native header precedence")
				}
			case 2:
				if s != derived || r.Header.Get("Accept") != "text/event-stream" {
					t.Error("wrong derived session or wrapper Accept")
				}
			case 4, 5:
				fallback <- s
			}
		}
		switch n {
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, frames)
		case 6:
			w.Header().Set("Location", "https://not-followed.invalid")
			w.WriteHeader(307)
		case 7:
			w.WriteHeader(429)
		case 8:
			cancelStarted <- struct{}{}
			select {
			case <-r.Context().Done():
				cancelled <- struct{}{}
			case <-time.After(4 * time.Second):
				t.Error("upstream context not cancelled")
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, jsonReply)
		}
	}))
	defer peer.Close()
	tr := peer.Client().Transport.(*http.Transport).Clone()
	defer tr.CloseIdleConnections()
	tr.TLSClientConfig.ServerName = "example.com" // TLS verification stays enabled against httptest's fixture certificate.
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "opencode.ai:443" && addr != "custom.invalid:443" {
			t.Errorf("unexpected destination %q", addr)
			return nil, net.ErrClosed
		}
		return (&net.Dialer{}).DialContext(ctx, network, peer.Listener.Addr().String())
	}
	header := `{"X-Operator-Only":"custom-operator-only"}`
	generic, e := GenericConfigured("custom", []string{"glm-5"}, "https://custom.invalid/v1", customKey, &header)
	if e != nil {
		t.Fatal(e)
	}
	oc, e := OpenCodeGo("slot-a", []string{"glm-5"}, privateKey)
	if e != nil {
		t.Fatal(e)
	}
	h, e := connectionRoutes(journalFunc(func(intent attemptlog.Intent) error {
		if intent.Provider == "opencode-go" && intent.ConnectionID != "slot-a" || intent.Provider == "custom" && intent.ConnectionID != "custom" {
			t.Error("unexpected journal connection ID")
		}
		v, _ := json.Marshal(intent)
		for _, x := range []string{sid, seed, derived, inbound, privateKey, customKey, genericHeader} {
			if strings.Contains(string(v), x) {
				t.Error("journal contains private state")
			}
		}
		records.Add(1)
		return nil
	}), tr, 3*time.Second, generic, oc)
	if e != nil {
		t.Fatal(e)
	}
	front := httptest.NewServer(h)
	defer front.Close()
	send := func(ctx context.Context, model string, stream bool, session, selected string) (*http.Response, error) {
		b, _ := json.Marshal(map[string]any{"model": model, "stream": stream, "messages": []any{map[string]any{"role": "user", "content": "ping"}}})
		req, err := http.NewRequestWithContext(ctx, "POST", front.URL+"/v1/chat/completions", strings.NewReader(string(b)))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+inbound)
		req.Header.Set("Cookie", "a="+inbound)
		req.Header.Set("X-Ingress-Only", inbound)
		req.Header.Set("X-Operator-Only", "not-operator")
		if session != "" {
			req.Header.Set("X-Opencode-Session", session)
		}
		if selected != "" {
			req.Header.Set("X-Session-Id", selected)
		}
		return front.Client().Do(req)
	}
	for _, tc := range []struct {
		model         string
		stream        bool
		session, seed string
		status        int
		token         string
	}{
		{"opencode-go/glm-5", false, sid, seed, 200, "ok"},
		{"opencode-go/glm-5", true, "", seed, 200, "[DONE]"},
		{"custom/glm-5", false, sid, seed, 200, "ok"},
		{"opencode-go/glm-5", false, "", "", 200, "ok"},
		{"opencode-go/glm-5", false, "", "", 200, "ok"},
		{"opencode-go/glm-5", false, sid, "", 502, "invalid upstream"},
		{"opencode-go/glm-5", false, sid, "", 429, "upstream rate limited"},
		{"opencode-go/omen-alpha", false, sid, "", 404, "unknown model"},
	} {
		r, err := send(context.Background(), tc.model, tc.stream, tc.session, tc.seed)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil || r.StatusCode != tc.status || !strings.Contains(string(b), tc.token) || r.Header.Get("Location") != "" {
			t.Fatalf("unexpected %s response: %d (%v)", tc.model, r.StatusCode, err)
		}
	}
	s1, s2 := <-fallback, <-fallback
	if !strings.HasPrefix(s1, "ses_") || len(s1) != 36 || s1 != s2 || s1 == derived {
		t.Fatal("wrong connection fallback across HTTP requests")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exited := make(chan error, 1)
	go func() {
		r, e := send(ctx, "opencode-go/glm-5", false, sid, "")
		if r != nil {
			r.Body.Close()
		}
		exited <- e
	}()
	select {
	case <-cancelStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel case never reached peer")
	}
	cancel()
	if err := <-exited; err == nil {
		t.Fatal("expected client cancellation")
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not propagate")
	}
	if records.Load() != 8 || calls.Load() != 8 {
		t.Fatalf("extra or missing attempts: %d/%d", records.Load(), calls.Load())
	}
}

func TestOpenCodeGoStartupRejectsUnsafeRoutes(t *testing.T) {
	for _, v := range []struct{ id, model string }{
		{"", "glm-5"}, {"slot a", "glm-5"}, {"slot/a", "glm-5"}, {"opencode-go", "glm-5"}, {"glm-5", "glm-5"}, {"slot-a", "omen-alpha"}, {"slot-a", "claude-sonnet-4-6"}, {"slot-a", "gpt-5.4"}, {"slot-a", "unknown"},
	} {
		if _, err := OpenCodeGo(v.id, []string{v.model}, "fixture-key"); err == nil {
			t.Error("accepted invalid connection ID or model")
		}
	}
	j := journalFunc(func(attemptlog.Intent) error { t.Fatal("startup wrote to journal"); return nil })
	c, err := OpenCodeGo("slot-fixture-key", []string{"glm-5"}, "fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewConnections(j, c); err == nil {
		t.Fatal("connection ID exposes key")
	}
	c, err = OpenCodeGo("slot-a", []string{"glm-5"}, "fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	g, err := Generic("slot-a", []string{"glm-5"}, "https://custom.invalid/v1", "custom-key")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewConnections(j, c, g); err == nil {
		t.Fatal("duplicate stable connection ID accepted")
	}
	c.key = ""
	if _, err = NewConnections(j, c); err == nil {
		t.Fatal("missing key accepted")
	}
}
