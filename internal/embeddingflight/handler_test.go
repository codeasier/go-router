//go:build linux || darwin

package embeddingflight

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/chatwire"
	"github.com/codeasier/go-router/internal/embeddingwire"
)

const publicModel = "custom-embedding-demo/alias"
const body = `{"model":"custom-embedding-demo/alias","input":"sensitive-input","encoding_format":"base64","api_key":"intruder","base_url":"https://untrusted.invalid","input_type":"query"}`
const syntheticKey = "test-operator-key"
const response = `{"object":"list","data":[{"embedding":"AQID"}],"usage":{"prompt_tokens":5,"total_tokens":5},"ext":1}`

type rtFunc func(*http.Request) (*http.Response, error)

func (r rtFunc) RoundTrip(q *http.Request) (*http.Response, error) { return r(q) }
func sample(base string) Route {
	// Fixtures dial a loopback peer, so the sample route opts in explicitly.
	return Route{Provider: "custom-embedding-demo", Model: "alias", ConnectionID: "connection-1", UpstreamModel: "upstream-embed", BaseURL: base, AllowPrivateUpstream: true}
}
func fixture(t *testing.T, base string, tr *http.Transport, timeout time.Duration, obs func(string, chatwire.Usage)) (*flight, *attemptlog.Journal, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	l, err := attemptlog.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	h, err := New(sample(base), syntheticKey, tr, l, timeout, obs)
	if err != nil {
		t.Fatal(err)
	}
	return h.(*flight), l, dir
}
func req(method, path, raw string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestTLSFlightAndDurableBarrier(t *testing.T) {
	type received struct {
		path, method, body, ctype, auth, enc string
		leak                                 bool
		intent                               attemptlog.Intent
		durable                              bool
	}
	in := make(chan attemptlog.Intent, 1)
	seen := make(chan received, 1)
	var l *attemptlog.Journal
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := <-in
		b, _ := io.ReadAll(r.Body)
		saved, ok, e := l.Lookup(i.AttemptID)
		seen <- received{r.URL.RequestURI(), r.Method, string(b), r.Header.Get("Content-Type"), r.Header.Get("Authorization"), r.Header.Get("Accept-Encoding"), r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Idempotency-Key") != "", i, ok && e == nil && saved.Intent == i}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "do-not-forward")
		w.WriteHeader(201)
		fmt.Fprint(w, response)
	}))
	defer up.Close()
	var h *flight
	var dir string
	observed := make(chan string, 1)
	h, l, dir = fixture(t, up.URL+"/private/v1/embeddings/", up.Client().Transport.(*http.Transport), time.Second*3, func(id string, u chatwire.Usage) {
		observed <- fmt.Sprintf("%s:%d:%d:%d", id, u.PromptTokens, u.CompletionTokens, u.TotalTokens)
	})
	record := h.record
	h.record = func(i attemptlog.Intent) error {
		if e := record(i); e != nil {
			return e
		}
		in <- i
		return nil
	}
	front := httptest.NewServer(h)
	defer front.Close()
	r, _ := http.NewRequest("POST", front.URL+"/v1/embeddings", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	for _, k := range []string{"Authorization", "Cookie", "Idempotency-Key", "X-Forwarded-For"} {
		r.Header.Set(k, "intruder")
	}
	res, e := front.Client().Do(r)
	if e != nil {
		t.Fatal(e)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if string(raw) != response || res.StatusCode != 200 || res.Header.Get("Set-Cookie") != "" || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected client response %d %s", res.StatusCode, raw)
	}
	s := <-seen
	if s.path != "/private/v1/embeddings" || s.method != "POST" || s.auth != "Bearer "+syntheticKey || s.ctype != "application/json" || s.enc != "identity" || s.leak || !s.durable {
		t.Fatalf("bad wire/barrier %#v", s)
	}
	if s.body != `{"model":"upstream-embed","input":"sensitive-input","encoding_format":"base64"}` {
		t.Fatalf("projection %s", s.body)
	}
	i := s.intent
	if i.Operation != "embeddings" || i.Model != publicModel || i.Provider != "custom-embedding-demo" || i.ConnectionID != "connection-1" || len(i.AttemptID) != 32 || i.RequestID != i.AttemptID || i.BodyDigest != sha256.Sum256([]byte(s.body)) {
		t.Fatalf("intent %+v", i)
	}
	if got := <-observed; got != i.AttemptID+":5:0:5" {
		t.Fatalf("usage %s", got)
	}
	l.Close()
	again, e := attemptlog.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer again.Close()
	recorded, ok, e := again.Lookup(i.AttemptID)
	if e != nil || !ok || recorded.Intent != i {
		t.Fatal("intent not durable")
	}
	entries, e := os.ReadDir(dir)
	if e != nil || len(entries) != 1 {
		t.Fatal(entries, e)
	}
	data, e := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"sensitive-input", syntheticKey, "intruder", "https://", "AQID"} {
		if bytes.Contains(data, []byte(s)) {
			t.Fatal("journal leaked field")
		}
	}
}

func TestPreDispatchFailures(t *testing.T) {
	f, l, _ := fixture(t, "https://fixed.invalid/v1", &http.Transport{}, time.Second, nil)
	calls := 0
	f.transport = rtFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("unexpected") })
	types := []struct {
		name, method, path, data string
		edit                     func(*http.Request)
		status                   int
	}{
		{"wrong-route", "POST", "/v1/chat/completions", body, nil, 404}, {"wrong-method", "GET", "/v1/embeddings", body, nil, 405},
		{"escaped-path", "POST", "/v1/%65mbeddings", body, nil, 404}, {"url-switch", "POST", "/v1/embeddings?base_url=other", body, nil, 400},
		{"wrong-media", "POST", "/v1/embeddings", body, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, 400},
		{"second-media", "POST", "/v1/embeddings", body, func(r *http.Request) { r.Header.Add("Content-Type", "application/json") }, 400},
		{"encoded", "POST", "/v1/embeddings", body, func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }, 400},
		{"alias", "POST", "/v1/embeddings", strings.Replace(body, publicModel, "another/provider", 1), nil, 404},
		{"case", "POST", "/v1/embeddings", strings.Replace(body, "model", "MODEL", 1), nil, 400},
		{"duplicate", "POST", "/v1/embeddings", strings.Replace(body, `"input":`, `"model":"other","input":`, 1), nil, 400},
		{"invalid-input", "POST", "/v1/embeddings", strings.Replace(body, `"sensitive-input"`, `null`, 1), nil, 400},
		{"limit", "POST", "/v1/embeddings", strings.Repeat(" ", embeddingwire.MaxRequest) + body, nil, 413},
	}
	records := 0
	record := f.record
	f.record = func(i attemptlog.Intent) error { records++; return record(i) }
	for _, k := range types {
		t.Run(k.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := req(k.method, k.path, k.data)
			if k.edit != nil {
				k.edit(r)
			}
			f.ServeHTTP(w, r)
			if w.Code != k.status || calls != 0 || records != 0 {
				t.Fatalf("status %d calls %d metadata %d", w.Code, calls, records)
			}
		})
	}
	l.Close()
	w := httptest.NewRecorder()
	f.ServeHTTP(w, req("POST", "/v1/embeddings", body))
	if w.Code != 503 || calls != 0 || records != 1 {
		t.Fatal("journal failure did not stop dispatch")
	}
}

type tracked struct {
	io.Reader
	closed bool
}

func (t *tracked) Close() error { t.closed = true; return nil }
func TestUpstreamClassificationAndClose(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		media, raw string
		want       int
		length     int64
		encoding   string
	}{
		{"redirect", 307, "text/html", "TOP-SECRET", 502, -1, ""}, {"forbidden", 403, "application/json", "TOP-SECRET", 403, -1, ""},
		{"unauthorized", 401, "application/json", "TOP-SECRET", 401, -1, ""}, {"rate", 429, "text/plain", "TOP-SECRET", 429, -1, ""},
		{"malformed", 200, "application/json", "TOP-SECRET", 502, -1, ""}, {"nonobject", 200, "application/json", "[]", 502, -1, ""},
		{"missing-media", 200, "", "{}", 502, -1, ""}, {"wrong-media", 200, "text/html", "{}", 502, -1, ""},
		{"declared-size", 200, "application/json", "{}", 502, embeddingwire.MaxResponse + 1, ""},
		{"chunk-limit", 200, "application/json", strings.Repeat(" ", embeddingwire.MaxResponse) + "{}", 502, -1, ""},
		{"gzip", 200, "application/json", "{}", 502, -1, "gzip"}, {"unknown-usage", 200, "application/json", `{"usage":{"total_tokens":9}}`, 200, -1, "identity"},
	}
	f, _, _ := fixture(t, "https://fixed.invalid/v1", &http.Transport{}, time.Second, func(string, chatwire.Usage) { t.Fatal("invented usage") })
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			count := 0
			rd := &tracked{Reader: strings.NewReader(c.raw)}
			f.transport = rtFunc(func(q *http.Request) (*http.Response, error) {
				if q.GetBody != nil {
					t.Fatal("POST replayable")
				}
				count++
				head := http.Header{"Content-Type": {c.media}, "Location": {"https://never.invalid"}, "Set-Cookie": {"TOP-SECRET"}}
				if c.encoding != "" {
					head.Set("Content-Encoding", c.encoding)
				}
				return &http.Response{StatusCode: c.status, Header: head, Body: rd, ContentLength: c.length}, nil
			})
			w := httptest.NewRecorder()
			f.ServeHTTP(w, req("POST", "/v1/embeddings", body))
			if w.Code != c.want || !rd.closed || count != 1 || strings.Contains(w.Body.String(), "TOP-SECRET") || w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" {
				t.Fatalf("status=%d close=%v calls=%d body=%q", w.Code, rd.closed, count, w.Body.String())
			}
		})
	}
}

// Exercise redirects on a real RoundTripper, not just the status projector.
func TestTLSRedirectNoReplay(t *testing.T) {
	var original, redirected atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer other.Close()
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		original.Add(1)
		w.Header().Set("Location", other.URL+"/new")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer up.Close()
	f, _, _ := fixture(t, up.URL, up.Client().Transport.(*http.Transport), 3*time.Second, nil)
	w := httptest.NewRecorder()
	f.ServeHTTP(w, req("POST", "/v1/embeddings", body))
	if w.Code != 502 || original.Load() != 1 || redirected.Load() != 0 || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), other.URL) {
		t.Fatalf("redirect escaped fixed flight: status=%d original=%d redirected=%d", w.Code, original.Load(), redirected.Load())
	}
}

func TestCancellationBeforeAndAfterBarrier(t *testing.T) {
	f, _, _ := fixture(t, "https://fixed.invalid/v1", &http.Transport{}, time.Second, nil)
	calls, records := 0, 0
	record := f.record
	f.transport = rtFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("unexpected") })
	for _, after := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		f.record = func(in attemptlog.Intent) error { records++; err := record(in); cancel(); return err }
		if !after {
			cancel()
		}
		w := httptest.NewRecorder()
		f.ServeHTTP(w, req("POST", "/v1/embeddings", body).WithContext(ctx))
		cancel()
		want := 0
		if after {
			want = 1
		}
		if records != want || calls != 0 || w.Body.Len() != 0 {
			t.Fatalf("after=%t records=%d calls=%d", after, records, calls)
		}
	}
}

func TestMidBodyCancellationAndDeadline(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprintf("timeout-%t", timeout), func(t *testing.T) {
			started, stopped := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"part":`)
				w.(http.Flusher).Flush()
				close(started)
				<-r.Context().Done()
				close(stopped)
			}))
			defer up.Close()
			d := 5 * time.Second
			if timeout {
				d = time.Second
			}
			f, _, _ := fixture(t, up.URL, up.Client().Transport.(*http.Transport), d, func(string, chatwire.Usage) { t.Fatal("usage on interrupted stream") })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			w := httptest.NewRecorder()
			go func() { defer close(done); f.ServeHTTP(w, req("POST", "/v1/embeddings", body).WithContext(ctx)) }()
			select {
			case <-started:
			case <-time.After(4 * time.Second):
				t.Fatal("never connected")
			}
			if !timeout {
				cancel()
			}
			select {
			case <-done:
			case <-time.After(4 * time.Second):
				t.Fatal("caller not canceled")
			}
			select {
			case <-stopped:
			case <-time.After(4 * time.Second):
				t.Fatal("upstream not canceled")
			}
			if calls.Load() != 1 || (!timeout && w.Body.Len() != 0) || (timeout && w.Code != 504) || strings.Contains(w.Body.String(), "part") {
				t.Fatal("invalid termination", calls.Load(), w.Code, w.Body.String())
			}
		})
	}
}

func TestConfiguration(t *testing.T) {
	for _, tgt := range []string{"https://fixed.invalid", "https://fixed.invalid/v1", "https://fixed.invalid/v1/embeddings/", "https://[::1]:8443"} {
		out, ok := endpoint(tgt)
		if !ok || !strings.HasSuffix(out, "/embeddings") || strings.Count(out, "/embeddings") != 1 {
			t.Fatal("invalid binding", tgt)
		}
	}
	for _, tgt := range []string{"", "http://fixed.invalid", "https://u@fixed.invalid", "https://fixed.invalid/?", "https://fixed.invalid/#", "https://fixed.invalid/v1/../secret", "https://fixed.invalid//abc", "https://fixed.invalid/%2F", "https://a.b:65536", "https://a.b:/", "https://[abc]/", "https://[127.0.0.1]/"} {
		if _, ok := endpoint(tgt); ok {
			t.Fatalf("accepted %q", tgt)
		}
	}
	f, l, _ := fixture(t, "https://fixed.invalid", &http.Transport{}, time.Second, nil)
	for _, bad := range []string{"", "other", "custom-embedding-", "builtin", "custom-embedding-/"} {
		r := sample("https://fixed.invalid")
		r.Provider = bad
		if _, err := New(r, syntheticKey, &http.Transport{}, l, time.Second, nil); err == nil {
			t.Fatal("accepted noncustom route")
		}
	}
	if _, err := New(sample("https://fixed.invalid"), "bad\r\nkey", &http.Transport{}, l, time.Second, nil); err == nil {
		t.Fatal("bad credential accepted")
	}
	if _, err := New(sample("https://fixed.invalid"), syntheticKey, nil, l, time.Second, nil); err == nil {
		t.Fatal("nil transport accepted")
	}
	for _, transport := range []*http.Transport{{Proxy: http.ProxyFromEnvironment}, {TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} {
		if _, err := New(sample("https://fixed.invalid"), syntheticKey, transport, l, time.Second, nil); err == nil {
			t.Fatal("unsafe or ambient transport accepted")
		}
	}
	if strings.Contains(fmt.Sprintf("%#v", f), syntheticKey) {
		t.Fatal("credential formatted")
	}
}

// Reuse the #57 vectors for this fixed route, with the public alias resolved
// here rather than injected into embeddingsCore as in the reference replay.
func TestPinnedVectorsThroughHandler(t *testing.T) {
	p, err := os.ReadFile("../embeddingwire/testdata/parity.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	f, _, _ := fixture(t, "https://oracle.invalid/v1", &http.Transport{}, time.Second, nil)
	requests, responses := 0, 0
	for _, line := range bytes.Split(bytes.TrimSpace(p), []byte("\n")) {
		var v struct {
			Kind, Name      string
			Input, Upstream json.RawMessage
			Status          int
			Usage           *chatwire.Usage
		}
		if err := json.Unmarshal(line, &v); err != nil {
			t.Fatal(err)
		}
		t.Run(v.Kind+"/"+v.Name, func(t *testing.T) {
			var projected []byte
			var got *chatwire.Usage
			f.usage = func(_ string, u chatwire.Usage) { got = &u }
			f.transport = rtFunc(func(r *http.Request) (*http.Response, error) {
				projected, _ = io.ReadAll(r.Body)
				send := v.Input
				if v.Kind == "request" {
					send = json.RawMessage("{}")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(send))}, nil
			})
			raw := body
			if v.Kind == "request" {
				requests++
				var input map[string]json.RawMessage
				json.Unmarshal(v.Input, &input)
				input["model"], _ = json.Marshal(publicModel)
				b, e := json.Marshal(input)
				if e != nil {
					t.Fatal(e)
				}
				raw = string(b)
			} else {
				responses++
			}
			w := httptest.NewRecorder()
			f.ServeHTTP(w, req("POST", "/v1/embeddings", raw))
			if v.Kind == "request" {
				if bytes.Equal(v.Upstream, []byte("null")) {
					if projected != nil || w.Code != v.Status {
						t.Fatal("invalid body dispatched")
					}
					return
				}
				if w.Code != 200 || !sameJSON(projected, v.Upstream) {
					t.Fatalf("wire mismatch %d %s", w.Code, projected)
				}
			} else if w.Code != 200 || !sameJSON(w.Body.Bytes(), v.Upstream) || !reflect.DeepEqual(got, v.Usage) {
				t.Fatalf("response/usage mismatch %d %+v %+v", w.Code, got, v.Usage)
			}
		})
	}
	if requests != 44 || responses != 30 {
		t.Fatalf("lost vectors %d/%d", requests, responses)
	}
}
func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
