package singlepilot

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"github.com/codeasier/go-router/internal/attemptlog"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestXAIResponsesFixedChatTLS(t *testing.T) {
	const cred = "only-synthetic-xai-key"
	const valid = `{"model":"xai/grok-4.7","input":"only-synthetic-text",`
	const completion = `{"id":"chatcmpl-sample","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`
	const chunk = `{"id":"chatcmpl-sample","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}`
	const stop = `{"id":"chatcmpl-sample","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	const sensitive = "do-not-forward-remote-detail"
	var calls atomic.Int32
	records := make(chan attemptlog.Intent, 10)
	hold, canceled := make(chan struct{}), make(chan struct{})
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		select {
		case intent := <-records:
			if intent.Model != "xai/grok-4.7" || intent.ConnectionID != "xai" || intent.Provider != "xai" || intent.Operation != "responses" || intent.BodyDigest != sha256.Sum256(b) {
				t.Error("incorrect intent")
			}
		default:
			t.Error("request before durable intent")
		}
		if r.Host != "api.x.ai" || r.URL.RequestURI() != "/v1/chat/completions" || r.TLS == nil || r.TLS.ServerName != "api.x.ai" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+cred || r.Header.Get("Cookie") != "" || r.Header.Get("X-Route") != "" || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("unexpected wire binding")
		}
		var in map[string]any
		if json.Unmarshal(b, &in) != nil || in["model"] != "grok-4.7" || in["input"] != nil || in["messages"] == nil {
			t.Error("untranslated wire body")
		}
		w.Header().Set("Set-Cookie", sensitive)
		switch n {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, completion)
		case 2, 3, 4, 5:
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: "+chunk+"\r\n\r\n")
			if n == 2 || n == 3 {
				io.WriteString(w, "data: "+stop+"\n\n")
			}
			if n == 2 || n == 4 {
				io.WriteString(w, "data: [DONE]\r\n\r\n")
			}
			if n == 5 {
				w.(http.Flusher).Flush()
				close(hold)
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-time.After(4 * time.Second):
					t.Error("not canceled")
				}
			}
		case 6:
			w.Header().Set("Location", "https://unrouted.invalid/"+sensitive)
			w.WriteHeader(307)
			io.WriteString(w, sensitive)
		case 7:
			w.WriteHeader(429)
			io.WriteString(w, sensitive)
		case 8:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, strings.Repeat("x", (1<<20)+2))
		default:
			t.Error("extra upstream POST")
			w.WriteHeader(500)
		}
	}))
	// Isolated, ephemeral certificate; prove SNI/verification for the unchanged
	// api.x.ai authority. Only the test's RoundTripper trusts this certificate.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"api.x.ai"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	peer.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}}
	peer.StartTLS()
	defer peer.Close()
	tr := chatTransport()
	defer tr.CloseIdleConnections()
	tr.TLSClientConfig = &tls.Config{RootCAs: roots}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "api.x.ai:443" {
			t.Errorf("wrong authority: %v", addr)
			return nil, net.ErrClosed
		}
		return (&net.Dialer{}).DialContext(ctx, network, peer.Listener.Addr().String())
	}
	c, e := Generic("other", []string{"also-listed"}, "https://other.invalid/v1", "other-test-key")
	if e != nil {
		t.Fatal(e)
	}
	h, e := connectionRoutes(journalFunc(func(i attemptlog.Intent) error { records <- i; return nil }), tr, 8*time.Second, XAIWithResponses([]string{"grok-4.7"}, cred), c)
	if e != nil {
		t.Fatal(e)
	}
	entry := httptest.NewServer(h)
	defer entry.Close()
	client := entry.Client()
	submit := func(ctx context.Context, raw string) (*http.Response, error) {
		req, e := http.NewRequestWithContext(ctx, "POST", entry.URL+"/v1/responses", strings.NewReader(raw))
		if e != nil {
			return nil, e
		}
		for k, v := range map[string]string{"Content-Type": "application/json", "Cookie": "client", "Authorization": "Bearer client", "Idempotency-Key": "incoming", "X-Route": "incoming"} {
			req.Header.Set(k, v)
		}
		return client.Do(req)
	}
	check := func(raw string, code int, need, forbid string) {
		t.Helper()
		r, e := submit(t.Context(), raw)
		if e != nil {
			t.Fatal(e)
		}
		defer r.Body.Close()
		b, e := io.ReadAll(r.Body)
		if e != nil || r.StatusCode != code || !bytes.Contains(b, []byte(need)) || (forbid != "" && bytes.Contains(b, []byte(forbid))) || bytes.Contains(b, []byte(sensitive)) || r.Header.Get("Set-Cookie") != "" || r.Header.Get("Location") != "" {
			t.Fatalf("case %d: status %d, %q", calls.Load(), r.StatusCode, b[:min(len(b), 200)])
		}
	}
	check(`{"model":"other/also-listed","input":"X"}`, 404, "unknown", "")
	check(`{"model":"xai/Missing","input":"X"}`, 404, "unknown", "")
	check(`{"model":"xai/grok-4.7","input":"X","previous_response_id":"secret"}`, 400, "invalid", "secret")
	check(valid+`"stream":false}`, 200, `"object":"response"`, "choices")
	check(valid+`"stream":true}`, 200, "response.completed", "[DONE]")
	check(valid+`"stream":true}`, 200, "response.output_text.delta", "response.completed")
	check(valid+`"stream":true}`, 200, "response.output_text.delta", "response.completed")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, e := submit(ctx, valid+`"stream":true}`)
	if e != nil {
		t.Fatal(e)
	}
	select {
	case <-hold:
	case <-time.After(2 * time.Second):
		t.Fatal("not streaming")
	}
	cancel()
	r.Body.Close()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("provider context not canceled")
	}
	check(valid+`"stream":false}`, 502, "invalid upstream", "")
	check(valid+`"stream":false}`, 429, "rate limited", "")
	check(valid+`"stream":false}`, 502, "invalid upstream", "")
	if n := calls.Load(); n != 8 || len(records) != 0 {
		t.Fatalf("calls %d, leftover intents %d", n, len(records))
	}
}

func TestXAIResponsesRejectJournalBeforeDispatch(t *testing.T) {
	var recorded int
	h, err := connectionRoutes(journalFunc(func(i attemptlog.Intent) error { recorded++; return io.ErrClosedPipe }), roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("sent without durable intent")
		return nil, io.ErrClosedPipe
	}), time.Second, XAIWithResponses([]string{"grok-4.7"}, "fixture-only-key"))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"input":"test","model":"xai/grok-4.7","stream":false}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 503 || recorded != 1 || strings.Contains(w.Body.String(), "fixture-only-key") {
		t.Fatal("unavailable journal must refuse exactly once")
	}
}
