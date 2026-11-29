//go:build linux || darwin

package grokcliflight

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/grokcliwire"
	"github.com/codeasier/go-router/internal/oauthconnection"
)

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type store func(context.Context, oauthconnection.Key) (oauthconnection.Record, error)

func (s store) Load(c context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
	return s(c, k)
}
func (store) Claim(context.Context, oauthconnection.Key, uint64) (uint64, error) {
	panic("no refresh in fixture")
}
func (store) Commit(context.Context, oauthconnection.Key, uint64, oauthconnection.Credentials) error {
	panic("no refresh in fixture")
}

var key = oauthconnection.Key{Provider: "grok-cli", Account: "acctA", Connection: "shared-name"}

func record(k oauthconnection.Key) oauthconnection.Record {
	tok, _ := oauthconnection.NewSecret("fixture-" + k.Account)
	return oauthconnection.Record{Credentials: oauthconnection.Credentials{Key: k, Access: tok, ExpiresAt: time.Now().Add(time.Hour)}, Active: true, Revision: 1}
}
func manager(t *testing.T, s store) *oauthconnection.Manager {
	t.Helper()
	m, e := oauthconnection.New(provider, s, func(context.Context, oauthconnection.Key, oauthconnection.Secret) (oauthconnection.Credentials, error) {
		panic("no exchange in fixture")
	}, time.Now, 0)
	if e != nil {
		t.Fatal(e)
	}
	return m
}
func journal(t *testing.T) (*attemptlog.Journal, string) {
	t.Helper()
	d := t.TempDir()
	if e := os.Chmod(d, 0700); e != nil {
		t.Fatal(e)
	}
	j, e := attemptlog.Create(d)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j, d
}
func bind(t *testing.T, k oauthconnection.Key, model string, j *attemptlog.Journal, m *oauthconnection.Manager, tr http.RoundTripper) *Handler {
	t.Helper()
	h, e := New(k, model, m, j, tr, 4*time.Second)
	if e != nil {
		t.Fatal(e)
	}
	return h
}
func simple(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	_, _ = io.WriteString(w, body)
}

const delta = "event: response.output_text.delta\r\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"fixture\"}\r\n\r\n"
const finalJSON = `{"id":"r1","status":"completed","output":[{"type":"message","content":[]}]}`
const terminal = "event: response.completed\r\ndata: {\"type\":\"response.completed\",\"response\":" + finalJSON + "}\r\n\r\n"
const input = `{"model":"grok-build","input":"hello"}`

func send(t *testing.T, client *http.Client, addr string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", addr+"/v1/responses", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer client-should-not-pass")
	req.Header.Set("Cookie", "private=not-propagated")
	req.Header.Set("X-Account", "acctB")
	req.Header.Set("X-Attempt-ID", "caller")
	r, e := client.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Body.Close()
	b, e := io.ReadAll(r.Body)
	if e != nil {
		t.Fatal(e)
	}
	return r.StatusCode, r.Header, b
}
func loop(t *testing.T, s *httptest.Server) rt {
	t.Helper()
	u, _ := url.Parse(s.URL)
	return func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != endpoint || r.Method != "POST" || r.GetBody != nil || r.Header.Get("Accept") != "text/event-stream" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept-Encoding") != "identity" || len(r.Header) != 4 {
			t.Errorf("unexpected outbound operation or headers")
			return nil, fmt.Errorf("unexpected outbound")
		}
		// Only this test remaps the already-checked fixed HTTPS authority to a TLS
		// loopback server. Its client trusts exactly the httptest test certificate.
		q := r.Clone(r.Context())
		q.URL.Scheme = u.Scheme
		q.URL.Host = u.Host
		q.Host = u.Host
		return s.Client().Transport.RoundTrip(q)
	}
}
func TestHTTPReferenceAndNativeModes(t *testing.T) {
	var vectors []struct {
		ID, Model string
		Raw, Want json.RawMessage
	}
	data, e := os.ReadFile("../grokcliwire/testdata/vectors.json")
	if e != nil || json.Unmarshal(data, &vectors) != nil || len(vectors) != 44 {
		t.Fatal("reference unavailable", e)
	}
	for _, v := range vectors {
		t.Run(v.ID, func(t *testing.T) {
			j, d := journal(t)
			var sends, loads atomic.Int32
			up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				if r.Method != "POST" || r.URL.RequestURI() != "/v1/responses" || r.Header.Get("Authorization") != "Bearer fixture-acctA" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Account") != "" || r.Header.Get("X-Attempt-ID") != "" {
					t.Error("unexpected upstream routing or credentials")
				}
				b, err := io.ReadAll(r.Body)
				receipt, ok, je := j.Lookup("local-1")
				if err != nil || je != nil || !ok || receipt.Intent.BodyDigest != sha256.Sum256(b) || receipt.Intent.Provider != provider || receipt.Intent.Model != v.Model || receipt.Intent.Operation != "responses" {
					t.Error("wrong receipt")
				}
				var got, want any
				if json.Unmarshal(b, &got) != nil || json.Unmarshal(v.Want, &want) != nil || !reflect.DeepEqual(got, want) {
					t.Error("outbound differs from pinned reference")
				}
				simple(w, delta+terminal)
			}))
			defer up.Close()
			m := manager(t, func(_ context.Context, selected oauthconnection.Key) (oauthconnection.Record, error) {
				loads.Add(1)
				if _, ok, err := j.Lookup("local-1"); err != nil || !ok || selected != key {
					t.Error("incorrect binding or read before durable intent")
				}
				return record(selected), nil
			})
			h := bind(t, key, v.Model, j, m, loop(t, up))
			h.newID = func() string { return "local-1" }
			// Inject stream mode independent of upstream force-stream. Preserve raw nested
			// JSON ordering including function arguments when changing this top level.
			var raw map[string]json.RawMessage
			if json.Unmarshal(v.Raw, &raw) != nil {
				t.Fatal("invalid reference")
			}
			if _, ok := raw["model"]; !ok {
				raw["model"], _ = json.Marshal(v.Model)
			}
			stream := len(v.ID)%2 == 0
			raw["stream"], _ = json.Marshal(stream)
			b, _ := json.Marshal(raw)
			api := httptest.NewServer(h)
			defer api.Close()
			status, headers, reply := send(t, api.Client(), api.URL, b)
			if status != 200 || stream && (string(reply) != delta+terminal || headers.Get("Content-Type") != "text/event-stream") || !stream && (string(reply) != finalJSON || headers.Get("Content-Type") != "application/json") {
				t.Fatalf("mode=%t status=%d body=%.120s", stream, status, reply)
			}
			if rc, _, _ := send(t, api.Client(), api.URL, b); rc != 503 || loads.Load() != 1 || sends.Load() != 1 {
				t.Fatal("replayed or duplicate lifecycle", rc, loads.Load(), sends.Load())
			}
			if e := j.Close(); e != nil {
				t.Fatal(e)
			}
			again, e := attemptlog.Open(d)
			if e != nil {
				t.Fatal(e)
			}
			defer again.Close()
			if rec, ok, e := again.Lookup("local-1"); !ok || e != nil || rec.Intent.ConnectionID != h.scope {
				t.Fatal("receipt lost on restart", e)
			}
			persistent, e := os.ReadFile(filepath.Join(d, "dispatch-intents.v1"))
			if e != nil || bytes.Contains(persistent, []byte("Bearer")) || bytes.Contains(persistent, []byte("fixture-acctA")) || bytes.Contains(persistent, []byte("acctA")) {
				t.Fatal("journal leak")
			}
		})
	}
}
func response(status int, typ string, b io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {typ}}, Body: b, ContentLength: -1}
}

type counted struct {
	io.Reader
	closed atomic.Int32
}

func (c *counted) Close() error { c.closed.Add(1); return nil }
func TestFailuresAreBoundedNoReplay(t *testing.T) {
	for _, v := range []struct {
		name      string
		code      int
		typ, body string
		want      int
		mark      string
	}{
		{"no_event", 200, "text/event-stream", "", 502, "upstream_incomplete"},
		{"only_done", 200, "text/event-stream", "data: [DONE]\n\n", 502, "upstream_incomplete"},
		{"conflict", 200, "text/event-stream", "event: response.completed\ndata: {\"type\":\"response.failed\"}\n\n", 502, "upstream_incomplete"},
		{"missing_native_obj_nonstream", 200, "text/event-stream", "event: response.completed\ndata: {}\n\n", 502, "upstream_incomplete"},
		{"failed", 200, "text/event-stream", "data: {\"type\":\"response.failed\",\"error\":\"private-trace\"}\n\n", 502, "upstream_failed"},
		{"wrong_type", 200, "application/json", terminal, 502, "upstream_response_invalid"},
		{"quota", 402, "application/json", `{"code":"personal-team-blocked:spending-limit","detail":"private-trace"}`, 402, "spending_limit"},
		{"ordinary_402", 402, "application/json", `{"detail":"private-trace"}`, 402, "upstream_payment_required"},
		{"redirect", 307, "text/plain", "private-trace", 502, "upstream_rejected"},
		{"too_big_frame", 200, "text/event-stream", strings.Repeat("z", grokcliwire.MaxFrame+1) + "\n\n", 502, "upstream_incomplete"},
	} {
		t.Run(v.name, func(t *testing.T) {
			j, _ := journal(t)
			var n atomic.Int32
			c := &counted{Reader: strings.NewReader(v.body)}
			h := bind(t, key, "grok-build", j, manager(t, func(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) { return record(k), nil }), rt(func(*http.Request) (*http.Response, error) {
				n.Add(1)
				r := response(v.code, v.typ, c)
				r.Header.Set("Location", "https://never-contact.invalid/")
				return r, nil
			}))
			api := httptest.NewServer(h)
			defer api.Close()
			code, _, b := send(t, api.Client(), api.URL, []byte(input))
			if code != v.want || !strings.Contains(string(b), v.mark) || strings.Contains(string(b), "private-trace") || c.closed.Load() != 1 || n.Load() != 1 {
				t.Fatalf("status=%d %s closes=%d sends=%d", code, b, c.closed.Load(), n.Load())
			}
		})
	}
}
func TestStreamCancellation(t *testing.T) {
	j, _ := journal(t)
	cancelled := make(chan struct{})
	var count atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		simple(w, delta)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(cancelled)
	}))
	defer up.Close()
	h := bind(t, key, "grok-build", j, manager(t, func(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) { return record(k), nil }), loop(t, up))
	api := httptest.NewServer(h)
	defer api.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", api.URL+"/v1/responses", strings.NewReader(`{"model":"grok-build","input":"hello","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	r, e := api.Client().Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Body.Close()
	buf := make([]byte, len(delta))
	if _, e := io.ReadFull(r.Body, buf); e != nil || string(buf) != delta {
		t.Fatal("delta wasn't streamed promptly", e)
	}
	cancel()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("upstream not canceled")
	}
	if count.Load() != 1 {
		t.Fatal("unexpected repeat")
	}
}
func TestScopeAndNoSideEffectsForRefusals(t *testing.T) {
	j, _ := journal(t)
	var loads, sends atomic.Int32
	m := manager(t, func(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
		loads.Add(1)
		return record(k), nil
	})
	a := key
	b := key
	b.Account = "acctB"
	for _, k := range []oauthconnection.Key{a, b} {
		h := bind(t, k, "grok-build", j, m, rt(func(r *http.Request) (*http.Response, error) {
			sends.Add(1)
			if r.Header.Get("Authorization") != "Bearer fixture-"+k.Account {
				t.Error("credential crossed accounts")
			}
			return response(200, "text/event-stream", io.NopCloser(strings.NewReader(terminal))), nil
		}))
		h.newID = func() string { return k.Account }
		api := httptest.NewServer(h)
		if rc, _, _ := send(t, api.Client(), api.URL, []byte(input)); rc != 200 {
			t.Fatal(rc)
		}
		for _, raw := range []string{`{"model":"grok-4.5","input":"hi"}`, `{"model":"grok-build","input":"hi","stream":null}`, `{"model":"grok-build","model":"grok-build","input":"hi"}`, `{"input":"hi"}`, `{"MODEL":"grok-build","input":"hi"}`} {
			if rc, _, _ := send(t, api.Client(), api.URL, []byte(raw)); rc != 400 {
				t.Fatal("bad body accepted", rc)
			}
		}
		api.Close()
	}
	ar, _, _ := j.Lookup(a.Account)
	br, _, _ := j.Lookup(b.Account)
	if ar.Intent.ConnectionID == br.Intent.ConnectionID || loads.Load() != 2 || sends.Load() != 2 {
		t.Fatal("scope/side-effects")
	}
}
func TestUnrepresentableScopeFailsClosed(t *testing.T) {
	j, _ := journal(t)
	m := manager(t, func(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) { return record(k), nil })
	tr := rt(func(*http.Request) (*http.Response, error) { panic("unexpected send") })
	for i, k := range []oauthconnection.Key{{Provider: "xai", Account: "a", Connection: "c"}, {Provider: provider, Account: "a/b", Connection: "c"}, {Provider: provider, Account: "a", Connection: ""}} {
		if _, e := New(k, "grok-build", m, j, tr, time.Second); e == nil {
			t.Fatal(strconv.Itoa(i))
		}
	}
	if _, e := New(key, "not-a-grok-cli-model", m, j, tr, time.Second); e == nil {
		t.Fatal("model")
	}
	h := bind(t, key, "grok-build", j, m, tr)
	_ = j.Close()
	api := httptest.NewServer(h)
	defer api.Close()
	if code, _, _ := send(t, api.Client(), api.URL, []byte(input)); code != 503 {
		t.Fatal("closed journal", code)
	}
}
