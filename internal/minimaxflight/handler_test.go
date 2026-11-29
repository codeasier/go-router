package minimaxflight

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/minimaxcodewire"
	"github.com/codeasier/go-router/internal/oauthconnection"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const request = `{"model":"MiniMax-M3","messages":[{"role":"user","content":"fixture"}],"max_tokens":64}`
const response = `{"type":"message","role":"assistant","content":[{"type":"text","text":"fixture worked"}],"model":"MiniMax-M3","id":"fixture-1","usage":{"input_tokens":3,"output_tokens":0}}`
const bearer = "SYNTHETIC-fixture-only"

var key = oauthconnection.Key{Provider: provider, Account: "fixture-A", Connection: "fixture-C"}

type store struct {
	t     *testing.T
	j     *attemptlog.Journal
	k     oauthconnection.Key
	calls atomic.Int32
	wrong bool
}

func (s *store) Load(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
	s.calls.Add(1)
	if k != s.k {
		s.t.Error("wrong token lookup")
	}
	tok, _ := oauthconnection.NewSecret(bearer)
	if s.wrong {
		k.Account = "another"
	}
	return oauthconnection.Record{Credentials: oauthconnection.Credentials{Key: k, Access: tok, ExpiresAt: time.Now().Add(time.Hour)}, Revision: 1, Active: true}, nil
}
func (s *store) Claim(context.Context, oauthconnection.Key, uint64) (uint64, error) {
	panic("unexpected refresh")
}
func (s *store) Commit(context.Context, oauthconnection.Key, uint64, oauthconnection.Credentials) error {
	panic("unexpected commit")
}

type oracle struct {
	Ref        string
	ModelCases []struct {
		Model, Effort string
		Input, Output json.RawMessage
	}
	QuotaCases []struct {
		Status, Mapped int
		Raw            string
		Rewritten      bool
	}
	StreamCases []struct {
		Frames        []json.RawMessage
		Prompt, Total int64
	}
}

func ref(t *testing.T) oracle {
	t.Helper()
	b, e := os.ReadFile("../minimaxcodewire/testdata/reference.json")
	if e != nil {
		t.Fatal(e)
	}
	var o oracle
	if json.Unmarshal(b, &o) != nil || o.Ref != "39a793a282629ad8f1bfd6ce703e5dad26be700a" || len(o.ModelCases) != 64 || len(o.QuotaCases) != 36 || len(o.StreamCases) != 4 {
		t.Fatal("reference mismatch")
	}
	return o
}

type fixture struct {
	dir     string
	log     *attemptlog.Journal
	manager *oauthconnection.Manager
	store   *store
	tr      *http.Transport
}

func rig(t *testing.T, serve http.HandlerFunc) *fixture {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("durable attempt journal requires linux or darwin")
	}
	dir := t.TempDir()
	if e := os.Chmod(dir, 0700); e != nil {
		t.Fatal(e)
	}
	j, e := attemptlog.Create(dir)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = j.Close() })
	st := &store{t: t, j: j, k: key}
	m, e := oauthconnection.New(provider, st, func(context.Context, oauthconnection.Key, oauthconnection.Secret) (oauthconnection.Credentials, error) {
		panic("unexpected exchange")
	}, time.Now, 0)
	if e != nil {
		t.Fatal(e)
	}
	// Trust is local to this ephemeral TLS fixture. There is no DNS, public
	// network access, global trust store edit or real credential.
	sk, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, e := x509.CreateCertificate(rand.Reader, tpl, tpl, &sk.PublicKey, sk)
	if e != nil {
		t.Fatal(e)
	}
	cert, e := x509.ParseCertificate(der)
	if e != nil {
		t.Fatal(e)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	ts := httptest.NewUnstartedServer(serve)
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: sk}}, MinVersion: tls.VersionTLS12}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	addr := ts.Listener.Addr().String()
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, DialContext: func(ctx context.Context, network, dest string) (net.Conn, error) {
		if dest != host+":443" {
			t.Error("unexpected target")
			return nil, errConfig
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}}
	return &fixture{dir, j, m, st, tr}
}
func (f *fixture) handler(t *testing.T, model, effort string, observe func(string, minimaxcodewire.Usage)) *Handler {
	t.Helper()
	h, e := New(Binding{key, model, effort, 4 * time.Second}, f.manager, f.log, f.tr, observe)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(h.CloseIdleConnections)
	return h
}
func run(h *Handler, raw []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://router.invalid/v1/messages", bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	for _, k := range []string{"X-Api-Key", "X-Mavis-Agent-Id", "X-Mavis-Session-Id", "X-Connection-ID", "Cookie", "Idempotency-Key", "User-Agent", "Authorization"} {
		r.Header.Set(k, "INBOUND-ONLY")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func jEqual(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
func TestPinnedRequestPathAndFencing(t *testing.T) {
	o := ref(t)
	var state atomic.Pointer[json.RawMessage]
	var calls atomic.Int32
	var f *fixture
	var id atomic.Value
	f = rig(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		in, ok, e := f.log.Lookup(id.Load().(string))
		if e != nil || !ok || in.Intent.BodyDigest != sha256.Sum256(b) || in.Intent.Provider != provider || in.Intent.Operation != "messages" || !strings.HasPrefix(in.Intent.ConnectionID, "mm_") {
			t.Error("missing durable scoped pre-send fence")
		}
		if r.Host != host || r.URL.EscapedPath() != "/mavis/api/v1/llm/v1/messages" || r.URL.RawQuery != "" || r.Method != "POST" || r.TLS == nil || r.Header.Get("Authorization") != "Bearer "+bearer || r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "go-router" || r.Header.Get("X-Mavis-Session-Id") == "" {
			t.Error("wrong wire binding")
		}
		for _, v := range r.Header {
			if strings.Contains(strings.Join(v, " "), "INBOUND-ONLY") {
				t.Error("caller header forwarded")
			}
		}
		if !jEqual(*state.Load(), b) {
			t.Error("outbound body does not equal pinned source")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "SENSITIVE-SYNTHETIC")
		io.WriteString(w, response)
	})
	for i, c := range o.ModelCases {
		t.Run(fmt.Sprintf("body-%d", i), func(t *testing.T) {
			id.Store(fmt.Sprintf("attempt-%d", i))
			state.Store(&c.Output)
			var observed int
			h := f.handler(t, c.Model, c.Effort, func(k string, u minimaxcodewire.Usage) {
				observed++
				p, v, ok := u.Totals()
				if k != id.Load().(string) || !ok || p != 3 || v != 3 || u.Output == nil || *u.Output != 0 {
					t.Error("wrong measured usage")
				}
			})
			h.allocate = func() string { return id.Load().(string) }
			var obj map[string]json.RawMessage
			if json.Unmarshal(c.Input, &obj) != nil {
				t.Fatal("fixture")
			}
			// Route the public form as well, with native body still identical.
			if i%2 == 0 {
				obj["model"], _ = json.Marshal(provider + "/" + c.Model)
			}
			raw, _ := json.Marshal(obj)
			w := run(h, raw)
			if w.Code != 200 || w.Body.String() != response || observed != 1 || w.Header().Get("Set-Cookie") != "" {
				t.Fatalf("failed client path %d", w.Code)
			}
			if w := run(h, raw); w.Code != 503 || observed != 1 {
				t.Fatal("duplicate replayed")
			}
		})
	}
	if calls.Load() != 64 || f.store.calls.Load() != 64 {
		t.Fatal("unexpected operation count")
	}
	if e := f.log.Close(); e != nil {
		t.Fatal(e)
	}
	recovered, e := attemptlog.Open(f.dir)
	if e != nil {
		t.Fatal(e)
	}
	defer recovered.Close()
	f.log = recovered
	h := f.handler(t, "MiniMax-M3", "", nil)
	h.allocate = func() string { return "attempt-0" }
	if w := run(h, []byte(request)); w.Code != 503 || calls.Load() != 64 || f.store.calls.Load() != 64 {
		t.Fatal("post-recovery replay")
	}
	b, e := os.ReadFile(f.dir + "/dispatch-intents.v1")
	if e != nil || bytes.Contains(b, []byte(bearer)) || bytes.Contains(b, []byte("INBOUND-ONLY")) || bytes.Contains(b, []byte("messages\":[")) {
		t.Fatal("unsafe journal")
	}
}
func TestNativeUsageStreamsAndRefusalMatrix(t *testing.T) {
	o := ref(t)
	var idx, calls atomic.Int32
	const private = "sensitive-upstream-message"
	f := rig(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		i := int(idx.Load())
		if i >= 36 {
			if r.Header.Get("Accept") != "text/event-stream" {
				t.Error("wrong accept")
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			for _, b := range o.StreamCases[i-36].Frames {
				fmt.Fprintf(w, "data: %s\r\n\r\n", b)
				w.(http.Flusher).Flush()
			}
			return
		}
		c := o.QuotaCases[i]
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Synthetic-Private", private)
		w.WriteHeader(c.Status)
		if c.Status == 200 {
			io.WriteString(w, response)
		} else if json.Valid([]byte(c.Raw)) {
			io.WriteString(w, c.Raw)
		} else {
			fmt.Fprintf(w, "%s %s", private, c.Raw)
		}
	})
	var u minimaxcodewire.Usage
	var seen int
	h := f.handler(t, "MiniMax-M3", "", func(_ string, usage minimaxcodewire.Usage) { seen++; u = usage })
	for i, c := range o.QuotaCases {
		t.Run(fmt.Sprintf("quota-%d", i), func(t *testing.T) {
			idx.Store(int32(i))
			before, beforeCalls := seen, calls.Load()
			w := run(h, []byte(request))
			if w.Code != c.Mapped || w.Header().Get("X-Synthetic-Private") != "" || calls.Load() != beforeCalls+1 {
				t.Fatal("status / header / dispatch count mismatch")
			}
			if c.Status == 200 {
				if w.Body.String() != response || seen != before+1 {
					t.Fatal("successful response changed")
				}
				return
			}
			want := `{"type":"error","error":{"type":"upstream_refused"}}`
			if c.Rewritten {
				// Pinned 9router executor emits this type and message field
				// for quota-related 402/403. Its provider-derived suffix is
				// intentionally removed. Native 429 and unrelated refusals
				// must not be mislabeled as rewritten quota errors.
				want = `{"type":"error","error":{"type":"rate_limit_error","message":"usage limit reached"}}`
			}
			if !media(w.Header(), "application/json") || !uniqueJSON(w.Body.Bytes()) ||
				!jEqual(w.Body.Bytes(), []byte(want)) || seen != before {
				t.Fatal("unexpected error envelope, disclosure, or usage")
			}
		})
	}
	for i, c := range o.StreamCases {
		t.Run(fmt.Sprintf("stream-%d", i), func(t *testing.T) {
			idx.Store(int32(i + 36))
			before := seen
			w := run(h, []byte(strings.TrimSuffix(request, "}")+`,"stream":true}`))
			var want strings.Builder
			for _, b := range c.Frames {
				fmt.Fprintf(&want, "data: %s\r\n\r\n", b)
			}
			p, v, ok := u.Totals()
			if w.Code != 200 || w.Body.String() != want.String() || seen != before+1 || !ok || p != c.Prompt || v != c.Total {
				t.Fatal("incomplete stream")
			}
		})
	}
}
func TestAmbiguousAndBlockedAreNotRetried(t *testing.T) {
	var calls atomic.Int32
	f := rig(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch calls.Load() {
		case 1:
			http.Redirect(w, r, "https://not-allowed.invalid/target", 307)
		case 2:
			c, _, e := w.(http.Hijacker).Hijack()
			if e != nil {
				t.Error(e)
				return
			}
			c.Close()
		case 3:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"type":"message","usage":null}`)
		case 4:
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"type\":\"error\",\"message\":\"PROVIDER-PRIVATE\"}\n\n")
		}
	})
	var seen atomic.Int32
	h := f.handler(t, "MiniMax-M3", "", func(string, minimaxcodewire.Usage) { seen.Add(1) })
	for i := 1; i <= 4; i++ {
		h.allocate = func() string { return fmt.Sprintf("failure-%d", i) }
		raw := request
		if i == 4 {
			raw = strings.TrimSuffix(raw, "}") + `,"stream":true}`
		}
		a, b := run(h, []byte(raw)), run(h, []byte(raw))
		if a.Code != 502 || b.Code != 503 || strings.Contains(a.Body.String(), "PRIVATE") || a.Header().Get("Location") != "" || calls.Load() != int32(i) || seen.Load() != 0 {
			t.Error("failure was ambiguous, replayed, leaked, or published")
		}
	}
	f.store.wrong = true
	h.allocate = func() string { return "wrong-key" }
	if w := run(h, []byte(request)); w.Code != 503 || calls.Load() != 4 {
		t.Fatal("wrong subject dispatch")
	}
	f.store.wrong = false
	if e := f.log.Close(); e != nil {
		t.Fatal(e)
	}
	before := f.store.calls.Load()
	if w := run(h, []byte(request)); w.Code != 503 || calls.Load() != 4 || f.store.calls.Load() != before {
		t.Fatal("failed journal caused effects")
	}
}
func TestIngressAndConfiguration(t *testing.T) {
	f := rig(t, func(w http.ResponseWriter, r *http.Request) { t.Error("invalid input reached upstream") })
	h := f.handler(t, "MiniMax-M3", "", nil)
	for _, s := range []string{`{}`, strings.Replace(request, "MiniMax-M3", "other", 1), strings.Replace(request, `"role"`, `"Role"`, 1), strings.Replace(request, `"model"`, `"m\u006fdel":"wrong","model"`, 1), strings.Replace(request, `"role"`, `"role":"assistant","role"`, 1), strings.TrimSuffix(request, "}") + `,"stream":null}`, strings.TrimSuffix(request, "}") + `,"credentials":{} }`, strings.Repeat("a", maxBody+1)} {
		w := run(h, []byte(s))
		if w.Code != 400 && w.Code != 413 {
			t.Fatal(w.Code)
		}
	}
	for _, path := range []string{"/v1/messages?target=elsewhere", "/v1/messages?", "/v1/chat/completions", "/v1/%6dessages"} {
		r := httptest.NewRequest("POST", path, strings.NewReader(request))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 && w.Code != 404 {
			t.Error(path)
		}
	}
	for _, header := range []string{"Content-Type", "Content-Encoding"} {
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(request))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Add(header, "gzip")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Error(header)
		}
	}
	for _, field := range []string{"proxy", "insecure", "other-server", "provider", "account", "connection", "model", "timeout", "effort"} {
		b := h.binding
		tr := f.tr.Clone()
		switch field {
		case "proxy":
			tr.Proxy = http.ProxyURL(&url.URL{Host: "fake.invalid"})
		case "insecure":
			tr.TLSClientConfig.InsecureSkipVerify = true
		case "other-server":
			tr.TLSClientConfig.ServerName = "other.invalid"
		case "provider":
			b.Key.Provider = "minimax"
		case "account":
			b.Key.Account = "a/b"
		case "connection":
			b.Key.Connection = ""
		case "model":
			b.Model = "m"
		case "timeout":
			b.Timeout = 0
		case "effort":
			b.Effort = "unsupported"
		}
		if _, e := New(b, f.manager, f.log, tr, nil); e == nil {
			t.Error(field)
		}
	}
	if f.store.calls.Load() != 0 {
		t.Fatal("invalid request accessed credential")
	}
}

func TestTCPClientSuccessThenDisconnect(t *testing.T) {
	start := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"usage\":{\"input_tokens\":2}}}\n\n"
	stopped := make(chan struct{})
	var calls, observed atomic.Int32
	f := rig(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, response)
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, start)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(stopped)
			case <-time.After(2 * time.Second):
				t.Error("client cancellation did not reach upstream")
			}
		default:
			t.Error("unexpected retry")
		}
	})
	h := f.handler(t, "MiniMax-M3", "", func(string, minimaxcodewire.Usage) { observed.Add(1) })
	edge := httptest.NewServer(h)
	defer edge.Close()
	a, e := edge.Client().Post(edge.URL+"/v1/messages", "application/json", strings.NewReader(request))
	if e != nil {
		t.Fatal(e)
	}
	raw, e := io.ReadAll(a.Body)
	a.Body.Close()
	if e != nil || a.StatusCode != 200 || string(raw) != response {
		t.Fatal("TCP client message not delivered")
	}
	a, e = edge.Client().Post(edge.URL+"/v1/messages", "application/json", strings.NewReader(strings.TrimSuffix(request, "}")+`,"stream":true}`))
	if e != nil {
		t.Fatal(e)
	}
	got := make([]byte, len(start))
	_, e = io.ReadFull(a.Body, got)
	if e != nil || a.StatusCode != 200 || string(got) != start {
		t.Fatal("native stream not forwarded")
	}
	a.Body.Close()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream not canceled")
	}
	if calls.Load() != 2 || observed.Load() != 1 {
		t.Fatal("canceled attempt counted or replayed")
	}
}

func TestTCPTruncatedStreamCannotFinish(t *testing.T) {
	frame := "data: {\"type\":\"message_start\",\"message\":{\"type\":\"message\"}}\n\n"
	var observed atomic.Int32
	f := rig(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, frame)
		w.(http.Flusher).Flush()
	})
	h := f.handler(t, "MiniMax-M3", "", func(string, minimaxcodewire.Usage) { observed.Add(1) })
	edge := httptest.NewServer(h)
	defer edge.Close()
	resp, e := edge.Client().Post(edge.URL+"/v1/messages", "application/json", strings.NewReader(strings.TrimSuffix(request, "}")+`,"stream":true}`))
	if e != nil {
		t.Fatal(e)
	}
	b, e := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != frame || e == nil || observed.Load() != 0 {
		t.Fatal("truncated stream delivered a clean finish")
	}
}

func TestMissingUsageIsUnknown(t *testing.T) {
	f := rig(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"type":"message","role":"assistant","id":"fixture-2","content":[],"model":"MiniMax-M3"}`)
	})
	seen := false
	h := f.handler(t, "MiniMax-M3", "", func(_ string, u minimaxcodewire.Usage) {
		seen = true
		if u.Input != nil || u.Output != nil || u.CacheCreation != nil || u.CacheRead != nil {
			t.Fatal("usage invented")
		}
	})
	if w := run(h, []byte(request)); w.Code != 200 || !seen {
		t.Fatal("missing usage was not represented")
	}
}
