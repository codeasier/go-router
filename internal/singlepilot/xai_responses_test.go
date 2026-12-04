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
	"github.com/codeasier/go-router/internal/netpolicy"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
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
	const opaque = `{"id":"chatcmpl-sample","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"do-not-forward-remote-detail","content":null}}]}`
	const usage = `{"id":"chatcmpl-sample","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
	// These are captures from the pinned, non-networking reference generator.
	var source struct {
		Requests []struct{ Input, Body json.RawMessage }
		JSON     []struct{ Input, Output json.RawMessage }
		Streams  []struct {
			Name       string
			EventsFrom *int `json:"events_from"`
			Chunks     []json.RawMessage
			Events     []struct {
				Event string
				Data  json.RawMessage
			}
		}
	}
	fixture, err := os.ReadFile("../openaichat/testdata/xai-responses/reference.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fixture, &source); err != nil {
		t.Fatal(err)
	}
	if len(source.Requests) != 12 || len(source.JSON) != 5 || len(source.Streams) != 10 {
		t.Fatal("unexpected fixture version")
	}
	serialFixture, err := os.ReadFile("../openaichat/testdata/xai-responses/parallel-tool-calls.json")
	if err != nil {
		t.Fatal(err)
	}
	var serial []struct {
		Input, Body json.RawMessage
		WireAccept  string
	}
	if json.Unmarshal(serialFixture, &serial) != nil || len(serial) != 5 {
		t.Fatal("unexpected serial fixture version")
	}
	sameWire := func(a, b []byte) bool {
		var x, y any
		return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
	}
	fhold, fcanceled := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	records := make(chan attemptlog.Intent, 10)
	hold, canceled := make(chan struct{}), make(chan struct{})
	opaqueSent, opaqueCanceled := make(chan struct{}), make(chan struct{})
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
		if n >= 9 && n <= 21 {
			i := 7
			if n == 9 || n == 12 {
				i = 6
			} else if n == 11 {
				i = 8
			}
			if !sameWire(b, source.Requests[i].Body) {
				t.Error("actual TLS request differs from pinned converter")
			}
		}
		if n >= 22 && n <= 27 {
			i := int(n) - 22
			if n == 27 {
				i = 3 // Same single-function request; peer attempts two calls.
			}
			if !sameWire(b, serial[i].Body) || r.Header.Get("Accept") != serial[i].WireAccept {
				t.Error("actual TLS request differs from serial opt-out fixture")
			}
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
		case 9, 11, 12:
			w.Header().Set("Content-Type", "application/json")
			b := source.JSON[3].Input
			if n == 11 {
				b = source.JSON[0].Input
			}
			if n == 12 {
				b = bytes.ReplaceAll(b, []byte("weather"), []byte("undeclared"))
			}
			w.Write(b)
		case 22, 23, 24, 25, 27:
			w.Header().Set("Content-Type", "application/json")
			switch n {
			case 22, 23:
				w.Write(source.JSON[0].Input)
			case 24, 25:
				w.Write(source.JSON[3].Input)
			case 27:
				io.WriteString(w, `{"id":"chatcmpl-two","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_a","type":"function","function":{"name":"weather","arguments":"{}"}},{"id":"call_b","type":"function","function":{"name":"weather","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
			}
		case 10, 13, 14, 15, 16, 17, 18, 19, 20, 21, 26:
			w.Header().Set("Content-Type", "text/event-stream")
			chunks := source.Streams[3].Chunks
			if n == 13 || n == 14 {
				chunks = chunks[:3]
			} else if n >= 15 && n <= 20 {
				chunks = source.Streams[4+n-15].Chunks
			}
			for _, c := range chunks {
				var compact bytes.Buffer
				if e := json.Compact(&compact, c); e != nil {
					t.Error(e)
					return
				}
				io.WriteString(w, "data: "+compact.String()+"\n\n")
			}
			if n == 14 {
				w.(http.Flusher).Flush()
				close(fhold)
				select {
				case <-r.Context().Done():
					close(fcanceled)
				case <-time.After(4 * time.Second):
					t.Error("function stream not canceled")
				}
			} else if n != 21 {
				io.WriteString(w, "data: [DONE]\n\n")
			}
		case 28, 29, 30, 31:
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: "+opaque+"\n\n")
			if n == 31 {
				w.(http.Flusher).Flush()
				close(opaqueSent)
				select {
				case <-r.Context().Done():
					close(opaqueCanceled)
				case <-time.After(4 * time.Second):
					t.Error("opaque-only upstream was not canceled")
				}
				return
			}
			if n == 28 || n == 30 {
				io.WriteString(w, "data: "+chunk+"\n\n")
			}
			if n == 28 || n == 29 {
				io.WriteString(w, "data: "+stop+"\n\n")
			}
			if n == 28 {
				io.WriteString(w, "data: "+usage+"\n\n")
			}
			io.WriteString(w, "data: [DONE]\n\n")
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
	tr := chatTransport(netpolicy.Policy{AllowPrivate: true})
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
	check(`{"model":"other/absent","input":"X"}`, 404, "unknown", "")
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
	// JSON's call ID and arguments are usable verbatim in a later, matched input
	// turn. The local peer receives the corresponding Chat assistant/tool pair.
	rr, e := submit(t.Context(), string(source.Requests[6].Input))
	if e != nil {
		t.Fatal(e)
	}
	b, e := io.ReadAll(rr.Body)
	rr.Body.Close()
	if e != nil || rr.StatusCode != 200 || !sameWire(b, source.JSON[3].Output) {
		t.Fatal("wrong function JSON output")
	}
	check(string(source.Requests[7].Input), 200, "response.completed", "[DONE]")
	check(string(source.Requests[8].Input), 200, "response", "function_call")
	check(string(source.Requests[6].Input), 502, "invalid", "undeclared")
	check(string(source.Requests[7].Input), 200, "response.function_call_arguments.delta", "response.completed")
	fctx, fcancel := context.WithCancel(t.Context())
	defer fcancel()
	fr, e := submit(fctx, string(source.Requests[7].Input))
	if e != nil {
		t.Fatal(e)
	}
	select {
	case <-fhold:
	case <-time.After(2 * time.Second):
		t.Fatal("no function stream")
	}
	fcancel()
	fr.Body.Close()
	select {
	case <-fcanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("did not cancel function stream")
	}
	for i, stream := range source.Streams[4:] {
		t.Run(stream.Name, func(t *testing.T) {
			if stream.EventsFrom == nil || *stream.EventsFrom < 0 || *stream.EventsFrom >= i+4 {
				t.Fatal("invalid event reference")
			}
			wantEvents := source.Streams[*stream.EventsFrom].Events
			if len(wantEvents) == 0 {
				t.Fatal("missing event oracle")
			}
			resp, e := submit(t.Context(), string(source.Requests[7].Input))
			if e != nil {
				t.Fatal(e)
			}
			defer resp.Body.Close()
			body, e := io.ReadAll(resp.Body)
			if e != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Set-Cookie") != "" {
				t.Fatalf("invalid SSE transport: status=%d err=%v", resp.StatusCode, e)
			}
			var frames []string
			if tail, ok := strings.CutSuffix(string(body), "\n\n"); ok {
				frames = strings.Split(tail, "\n\n")
			}
			if len(frames) != len(wantEvents) {
				t.Fatalf("got %d frames, expected %d", len(frames), len(wantEvents))
			}
			for i, ev := range wantEvents {
				data, ok := strings.CutPrefix(frames[i], "event: "+ev.Event+"\ndata: ")
				if !ok {
					t.Fatalf("event %d: expected %s", i, ev.Event)
				}
				got, want := []byte(data), []byte(ev.Data)
				// The production clock is not a fixture clock; compare the
				// otherwise exact event projection, including sequence/order.
				var fields map[string]json.RawMessage
				if json.Unmarshal(got, &fields) == nil && fields["response"] != nil {
					var snapshot map[string]json.RawMessage
					if json.Unmarshal(fields["response"], &snapshot) == nil {
						var observed int64
						if json.Unmarshal(snapshot["created_at"], &observed) != nil || observed <= 0 {
							t.Fatal("missing created_at")
						}
						snapshot["created_at"] = json.RawMessage("1700000000")
						fields["response"], _ = json.Marshal(snapshot)
						got, _ = json.Marshal(fields)
					}
				}
				if !sameWire(got, want) {
					t.Fatalf("different projection at %s #%d", ev.Event, i)
				}
			}
		})
	}
	check(string(source.Requests[7].Input), 200, "response.function_call_arguments.done", "response.completed")
	// Controls without the option, explicit false with and without a declared
	// function, streaming, and rejection of two returned calls. All use the
	// same stock route's handler and only the local, pinned TLS fixture.
	for i, tc := range serial {
		want := "response"
		if i == 2 || i == 3 {
			want = "function_call"
		} else if i == 4 {
			want = "response.completed"
		}
		check(string(tc.Input), 200, want, "[DONE]")
	}
	check(string(serial[3].Input), 502, "invalid", "call_b")
	// A public answer still uses the existing named events and the observed
	// usage trailer; the suppressed fixture text never appears in any body.
	check(valid+`"stream":true}`, 200, "response.completed", "reasoning_summary")
	check(valid+`"stream":true}`, 502, "invalid upstream", "response.completed")
	check(valid+`"stream":true}`, 200, "response.output_text.delta", "response.completed")

	ctxOpaque, cancelOpaque := context.WithCancel(t.Context())
	defer cancelOpaque()
	ended := make(chan error, 1)
	go func() {
		r, err := submit(ctxOpaque, valid+`"stream":true}`)
		if r != nil {
			r.Body.Close()
		}
		ended <- err
	}()
	select {
	case <-opaqueSent:
	case <-time.After(2 * time.Second):
		t.Fatal("local fixture did not send the opaque chunk")
	}
	cancelOpaque()
	select {
	case <-opaqueCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not close the upstream request")
	}
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("opened a public stream for opaque text")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled client did not return")
	}
	if n := calls.Load(); n != 31 || len(records) != 0 {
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
