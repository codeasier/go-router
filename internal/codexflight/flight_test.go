//go:build linux || darwin

package codexflight

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/codexwire"
	"github.com/codeasier/go-router/internal/oauthconnection"
)

type storeFunc func(context.Context, oauthconnection.Key) (oauthconnection.Record, error)

func (s storeFunc) Load(ctx context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
	return s(ctx, k)
}
func (storeFunc) Claim(context.Context, oauthconnection.Key, uint64) (uint64, error) {
	panic("unexpected refresh")
}
func (storeFunc) Commit(context.Context, oauthconnection.Key, uint64, oauthconnection.Credentials) error {
	panic("unexpected refresh")
}

var now = time.Unix(1700000000, 0)
var model = codexwire.Model{Upstream: "fixture-model", DefaultInstructions: "synthetic"}
var primary = oauthconnection.Key{Provider: "codex", Account: "acct", Connection: "conn"}
var backup = oauthconnection.Key{Provider: "codex-backup", Account: "acct", Connection: "conn"}

func record(k oauthconnection.Key) oauthconnection.Record {
	token, _ := oauthconnection.NewSecret("fixture-" + k.Provider + "-" + k.Account + "-" + k.Connection)
	return oauthconnection.Record{Credentials: oauthconnection.Credentials{Key: k, Access: token, ExpiresAt: now.Add(time.Hour)}, Revision: 1, Active: true}
}
func manager(t *testing.T, p string, s storeFunc) *oauthconnection.Manager {
	t.Helper()
	if s == nil {
		s = func(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) { return record(k), nil }
	}
	m, err := oauthconnection.New(p, s, func(context.Context, oauthconnection.Key, oauthconnection.Secret) (oauthconnection.Credentials, error) {
		panic("unexpected exchange")
	}, func() time.Time { return now }, 0)
	if err != nil {
		t.Fatal(err)
	}
	return m
}
func journal(t *testing.T) (*attemptlog.Journal, string) {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0700); err != nil {
		t.Fatal(err)
	}
	j, err := attemptlog.Create(d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j, d
}
func bound(t *testing.T, k oauthconnection.Key, m codexwire.Model, access *oauthconnection.Manager, j *attemptlog.Journal, send Send) *Bridge {
	t.Helper()
	b, err := New(k, m, access, j, send, time.Second*3)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func reply(body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream; charset=UTF-8"}}, Body: body, ContentLength: -1}
}
func good(s string) *http.Response { return reply(io.NopCloser(strings.NewReader(s))) }

const terminal = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\"}}\n\n"
const input = `{"input":"synthetic","prompt_cache_key":"same","model":"untrusted","provider":"other","account":"other"}`

func lines[T any](t *testing.T, name string) []T {
	t.Helper()
	f, e := os.Open(filepath.Join("..", "codexwire", "testdata", name))
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	var rows []T
	s := bufio.NewScanner(f)
	for s.Scan() {
		var v T
		if err := json.Unmarshal(s.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, v)
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}
func obj(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var o map[string]any
	if e := json.Unmarshal(b, &o); e != nil {
		t.Fatal(e)
	}
	return o
}
func encode(t *testing.T, v any) []byte {
	t.Helper()
	p, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return p
}
func digestID(t *testing.T, tuple ...string) string {
	t.Helper()
	s := sha256.Sum256(encode(t, tuple))
	return hex.EncodeToString(s[:])
}

func TestPinnedBridgeVectors(t *testing.T) {
	// Oracles were generated from pinned 9router @39a793a2, not from this bridge.
	type reqVector struct {
		Name, Model, RefCache string
		Lite, Max             bool
		Request, Want         json.RawMessage
	}
	type resVector struct {
		Name, Wire string
		Want       json.RawMessage
	}
	requests := lines[reqVector](t, "requests.jsonl")
	replies := lines[resVector](t, "response.jsonl")
	if len(requests) != 27 || len(replies) != 4 {
		t.Fatal("oracle manifest changed")
	}
	j, _ := journal(t)
	for _, key := range []oauthconnection.Key{primary, backup} {
		m := manager(t, key.Provider, nil)
		for i, v := range requests {
			for r, w := range replies {
				for _, stream := range []bool{false, true} {
					name := fmt.Sprintf("%s-%02d-%d-%t", key.Provider, i, r, stream)
					t.Run(name, func(t *testing.T) {
						body := obj(t, v.Request)
						body["stream"] = stream
						scoped := "cx_" + digestID(t, "codexflight:v1", key.Provider, key.Account, key.Connection)
						session := "ses_" + digestID(t, "codexwire:v1", key.Provider, scoped, "fixture-session")[:32]
						hint := v.RefCache
						if hint == "<scoped-session>" {
							hint = "fixture-session"
						}
						cache := "ses_" + digestID(t, "codexwire:v1", key.Provider, scoped, hint)[:32]
						calls := 0
						egress := func(_ context.Context, k oauthconnection.Key, tok oauthconnection.Secret, q codexwire.Request) (*http.Response, error) {
							calls++
							if k != key || tok.Reveal() != record(key).Access.Reveal() {
								t.Fatal("wrong OAuth binding")
							}
							if q.SessionID != session || q.ClientStreams != stream {
								t.Fatal("session or client mode")
							}
							b := obj(t, q.Body)
							if b["prompt_cache_key"] != cache {
								t.Fatal("wrong cache namespace")
							}
							delete(b, "prompt_cache_key")
							if !reflect.DeepEqual(b, obj(t, v.Want)) {
								t.Fatalf("request differs from pinned %s", v.Name)
							}
							rec, found, e := j.Lookup(name)
							if e != nil || !found || rec.Intent.ConnectionID != scoped || rec.Intent.Provider != k.Provider || rec.Intent.BodyDigest != sha256.Sum256(q.Body) || rec.Intent.Model != v.Model || rec.Intent.Operation != "responses" {
								t.Fatal("send before matching durable intent")
							}
							return good(w.Wire), nil
						}
						b := bound(t, key, codexwire.Model{Upstream: v.Model, DefaultInstructions: "default instruction for fixture", Lite: v.Lite, SupportsMax: v.Max}, m, j, egress)
						var events []string
						got, e := b.Dispatch(t.Context(), name, "fixture-session", encode(t, body), func(_ context.Context, event codexwire.Event) error {
							tp, ok := obj(t, event.Data)["type"].(string)
							if !ok || tp != event.Type {
								t.Fatal("event mismatch")
							}
							events = append(events, string(event.Data))
							return nil
						})
						if e != nil || calls != 1 || !reflect.DeepEqual(obj(t, encode(t, got)), obj(t, w.Want)) {
							t.Fatalf("aggregate/dispatch mismatch %s: %v", w.Name, e)
						}
						var wanted []string
						if stream {
							for line := range strings.SplitSeq(w.Wire, "\n") {
								if d, ok := strings.CutPrefix(line, "data: "); ok {
									wanted = append(wanted, d)
								}
							}
						}
						if !reflect.DeepEqual(events, wanted) {
							t.Fatal("event order or data differs")
						}
					})
				}
			}
		}
	}
}

func TestIsolationUnknownAndRecovery(t *testing.T) {
	j, dir := journal(t)
	scopeIDs := map[string]bool{}
	cacheIDs := map[string]bool{}
	sessionIDs := map[string]bool{}
	for i, key := range []oauthconnection.Key{primary, backup, {Provider: "codex", Account: "second", Connection: primary.Connection}, {Provider: "codex", Account: primary.Account, Connection: "second"}} {
		id := fmt.Sprintf("local-id-%d", i)
		var loads, sends int
		m := manager(t, key.Provider, func(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
			loads++
			_, found, e := j.Lookup(id)
			if e != nil || !found || k != key {
				t.Fatal("credential lookup before durable fence or wrong key")
			}
			return record(k), nil
		})
		b := bound(t, key, model, m, j, func(_ context.Context, k oauthconnection.Key, tok oauthconnection.Secret, q codexwire.Request) (*http.Response, error) {
			sends++
			got := obj(t, q.Body)
			if k != key || tok.Reveal() != record(key).Access.Reveal() || got["model"] != model.Upstream || got["provider"] != nil || got["account"] != nil {
				t.Fatal("untrusted routing override")
			}
			scopeIDs[bindingID(t, j, id)] = true
			cacheIDs[got["prompt_cache_key"].(string)] = true
			sessionIDs[q.SessionID] = true
			return nil, errors.New("raw-upstream-secret")
		})
		_, e := b.Dispatch(t.Context(), id, "same", []byte(input), nil)
		if !errors.Is(e, ErrUnknown) || strings.Contains(e.Error(), "raw-upstream-secret") {
			t.Fatalf("unsafe error: %v", e)
		}
		_, e = b.Dispatch(t.Context(), id, "same", []byte(input), nil)
		if !errors.Is(e, attemptlog.ErrDuplicate) || loads != 1 || sends != 1 {
			t.Fatal("duplicate replay")
		}
	}
	if len(scopeIDs) != 4 || len(cacheIDs) != 4 || len(sessionIDs) != 4 {
		t.Fatal("cross-account/lane/connection mix")
	}
	if e := j.Close(); e != nil {
		t.Fatal(e)
	}
	j, e := attemptlog.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer j.Close()
	b := bound(t, backup, model, manager(t, backup.Provider, nil), j, func(context.Context, oauthconnection.Key, oauthconnection.Secret, codexwire.Request) (*http.Response, error) {
		t.Fatal("sent after restart")
		return nil, nil
	})
	if _, e := b.Dispatch(t.Context(), "local-id-0", "", []byte(input), nil); !errors.Is(e, attemptlog.ErrDuplicate) {
		t.Fatal(e)
	}
}
func bindingID(t *testing.T, j *attemptlog.Journal, id string) string {
	t.Helper()
	r, ok, e := j.Lookup(id)
	if !ok || e != nil {
		t.Fatal(e)
	}
	return r.Intent.ConnectionID
}

type closeSpy struct {
	io.Reader
	n int
}

func (c *closeSpy) Close() error { c.n++; return nil }
func TestRejectionAndRedaction(t *testing.T) {
	j, _ := journal(t)
	cases := []struct {
		name      string
		mutate    func(*http.Response)
		raw       string
		secretErr bool
		sinkErr   bool
		expect    error
	}{
		{name: "redirect", mutate: func(r *http.Response) { r.StatusCode = 303; r.Header.Set("Location", "https://example.invalid/secret") }, expect: ErrUpstream},
		{name: "denied", mutate: func(r *http.Response) { r.StatusCode = 401 }, expect: ErrUpstream},
		{name: "throttle", mutate: func(r *http.Response) { r.StatusCode = 429 }, expect: ErrUpstream},
		{name: "partial", mutate: func(r *http.Response) { r.StatusCode = 206 }, expect: ErrUpstream},
		{name: "oversize", mutate: func(r *http.Response) { r.ContentLength = 32<<20 + 1 }, expect: ErrUpstream},
		{name: "encoding", mutate: func(r *http.Response) { r.Header.Set("Content-Encoding", "gzip") }, expect: ErrUpstream},
		{name: "uncompressed", mutate: func(r *http.Response) { r.Uncompressed = true }, expect: ErrUpstream},
		{name: "json", mutate: func(r *http.Response) { r.Header.Set("Content-Type", "application/json") }, expect: ErrUpstream},
		{name: "duplicateType", mutate: func(r *http.Response) { r.Header.Add("Content-Type", "text/event-stream") }, expect: ErrUpstream},
		{name: "charset", mutate: func(r *http.Response) { r.Header.Set("Content-Type", "text/event-stream; charset=latin-1") }, expect: ErrUpstream},
		{name: "truncated", raw: "data: [DONE]\n\n", expect: codexwire.ErrIncomplete},
		{name: "providerError", raw: "data: {\"type\":\"error\",\"error\":\"sensitive-original\"}\n\n", expect: codexwire.ErrProvider},
		{name: "sendAmbiguous", secretErr: true, expect: ErrUpstream},
		{name: "sinkDisconnect", sinkErr: true, expect: ErrSink},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sends := 0
			wire := tc.raw
			if wire == "" {
				wire = terminal
			}
			body := &closeSpy{Reader: strings.NewReader(wire)}
			b := bound(t, primary, model, manager(t, primary.Provider, nil), j, func(context.Context, oauthconnection.Key, oauthconnection.Secret, codexwire.Request) (*http.Response, error) {
				sends++
				r := reply(body)
				if tc.mutate != nil {
					tc.mutate(r)
				}
				if tc.secretErr {
					return r, errors.New("sensitive-original")
				}
				return r, nil
			})
			out, e := b.Dispatch(t.Context(), tc.name, "", []byte(`{"stream":true}`), func(_ context.Context, _ codexwire.Event) error {
				if tc.sinkErr {
					return errors.New("sensitive-original")
				}
				return nil
			})
			if !errors.Is(e, tc.expect) || !errors.Is(e, ErrUnknown) || strings.Contains(e.Error(), "sensitive-original") || out.ID != "" || sends != 1 || body.n != 1 {
				t.Fatalf("unbounded/replayed/unsafe: %v sends=%d closed=%d", e, sends, body.n)
			}
		})
	}
}

func TestBarriers(t *testing.T) {
	j, _ := journal(t)
	var sends, loads int
	s := func(context.Context, oauthconnection.Key, oauthconnection.Secret, codexwire.Request) (*http.Response, error) {
		sends++
		return good(terminal), nil
	}
	m := manager(t, primary.Provider, func(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
		loads++
		return record(backup), nil
	})
	b := bound(t, primary, model, m, j, s)
	for _, tc := range []struct {
		name   string
		raw    string
		want   error
		cancel bool
	}{{"malformed", "`", codexwire.ErrShape, false}, {"no-sink", `{"stream":true}`, ErrSink, false}, {"cancel", "{}", context.Canceled, true}} {
		ctx, cancel := context.WithCancel(t.Context())
		if tc.cancel {
			cancel()
		}
		_, e := b.Dispatch(ctx, tc.name, "", []byte(tc.raw), nil)
		cancel()
		_, found, _ := j.Lookup(tc.name)
		if !errors.Is(e, tc.want) || found || loads != 0 || sends != 0 {
			t.Fatal(tc.name, e)
		}
	}
	_, e := b.Dispatch(t.Context(), "wrong-store-key", "", []byte(input), nil)
	if !errors.Is(e, oauthconnection.ErrBinding) || loads != 1 || sends != 0 {
		t.Fatal("wrong account dispatched", e)
	}
	_, e = bound(t, backup, model, m, j, s).Dispatch(t.Context(), "wrong-manager", "", []byte(input), nil)
	if !errors.Is(e, oauthconnection.ErrBinding) || loads != 1 || sends != 0 {
		t.Fatal("wrong manager dispatched", e)
	}
	if e := j.Close(); e != nil {
		t.Fatal(e)
	}
	_, e = b.Dispatch(t.Context(), "closed", "", []byte(input), nil)
	if !errors.Is(e, attemptlog.ErrUnavailable) || loads != 1 || sends != 0 {
		t.Fatal("journal failure unguarded")
	}
	for _, key := range []oauthconnection.Key{{Provider: "other", Account: "a", Connection: "c"}, {Provider: "codex", Account: "", Connection: "c"}, {Provider: "codex", Account: "a/b", Connection: "c"}, {Provider: "codex", Account: "a", Connection: "c/b"}} {
		if _, e := New(key, model, m, j, s, time.Second); !errors.Is(e, ErrBinding) {
			t.Fatalf("accepted invalid key: %v", key)
		}
	}
	if _, e := New(primary, model, m, j, nil, time.Second); !errors.Is(e, ErrBinding) {
		t.Fatal("implicit egress")
	}
	if _, e := New(primary, model, m, j, s, time.Hour); !errors.Is(e, ErrBinding) {
		t.Fatal("unbounded timeout")
	}
}

func TestCancelDuringBody(t *testing.T) {
	j, _ := journal(t)
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprintf("deadline-%t", deadline), func(t *testing.T) {
			reader, writer := io.Pipe()
			defer writer.Close()
			sent := make(chan struct{})
			ret := make(chan error, 1)
			s := func(context.Context, oauthconnection.Key, oauthconnection.Secret, codexwire.Request) (*http.Response, error) {
				close(sent)
				return reply(reader), nil
			}
			timeout := time.Second * 5
			if deadline {
				timeout = 100 * time.Millisecond
			}
			b, e := New(primary, model, manager(t, primary.Provider, nil), j, s, timeout)
			if e != nil {
				t.Fatal(e)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			id := fmt.Sprintf("cancel-%t", deadline)
			go func() { _, e := b.Dispatch(ctx, id, "", []byte(input), nil); ret <- e }()
			select {
			case <-sent:
			case <-time.After(time.Second * 3):
				t.Fatal("no dispatch")
			}
			want := context.DeadlineExceeded
			if !deadline {
				want = context.Canceled
				cancel()
			}
			select {
			case e := <-ret:
				if !errors.Is(e, ErrUnknown) || !errors.Is(e, want) {
					t.Fatalf("wrong cancel: %v", e)
				}
			case <-time.After(time.Second * 3):
				t.Fatal("blocked reader did not stop")
			}
			if _, e := writer.Write([]byte("x")); !errors.Is(e, io.ErrClosedPipe) {
				t.Fatal("body still live", e)
			}
			if _, e := b.Dispatch(t.Context(), id, "", []byte(input), nil); !errors.Is(e, attemptlog.ErrDuplicate) {
				t.Fatal("retry after cancellation", e)
			}
		})
	}
}
