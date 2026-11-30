//go:build linux || darwin

package codexflight

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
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
	"github.com/codeasier/go-router/internal/codexwire"
	"github.com/codeasier/go-router/internal/oauthconnection"
)

type terminalPeerCase struct {
	attempt string
	write   func(http.ResponseWriter, *http.Request)
}

type terminalPeer struct {
	key   oauthconnection.Key
	queue chan terminalPeerCase
	hits  atomic.Int32
	dials atomic.Int32
	send  Send
}

// Two real local exits, with separate TLS transports and independently bound
// credentials. There is no reference endpoint, redirect-following client,
// default route, or environment-dependent proxy/DNS in this fixture.
func newTerminalPeer(t *testing.T, key oauthconnection.Key, lookup func(string) (attemptlog.Record, bool, error)) (*terminalPeer, string) {
	t.Helper()
	p := &terminalPeer{key: key, queue: make(chan terminalPeerCase, 1)}
	h := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits.Add(1)
		var scenario terminalPeerCase
		select {
		case scenario = <-p.queue:
		default:
			t.Error("unexpected replay or switch to other lane")
			w.WriteHeader(500)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		i, found, logErr := lookup(scenario.attempt)
		if err != nil || logErr != nil || !found || i.Intent.Provider != key.Provider || i.Intent.Operation != "responses" ||
			i.Intent.Model != model.Upstream || i.Intent.BodyDigest != sha256.Sum256(data) ||
			r.TLS == nil || r.Method != "POST" || r.URL.Path != "/fixture/native-responses" ||
			r.Header.Get("Authorization") != "Bearer "+record(key).Access.Reveal() ||
			!bytes.Contains(data, []byte(`"stream":true`)) || !bytes.Contains(data, []byte(`"model":"fixture-model"`)) {
			t.Error("TLS dispatched without exact lane credentials, body, or durable intent")
		}
		scenario.write(w, r)
	}))
	t.Cleanup(h.Close)
	addr := h.Listener.Addr().String()
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		t.Fatal("fixture is not numeric loopback")
	}
	tr := h.Client().Transport.(*http.Transport).Clone()
	tr.Proxy, tr.DisableKeepAlives, tr.DisableCompression = nil, true, true
	tr.DialContext = func(ctx context.Context, network, requested string) (net.Conn, error) {
		p.dials.Add(1)
		if network != "tcp" || requested != addr {
			return nil, errors.New("fixture refuses non-bound addresses")
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
	}
	t.Cleanup(tr.CloseIdleConnections)
	p.send = func(ctx context.Context, k oauthconnection.Key, s oauthconnection.Secret, req codexwire.Request) (*http.Response, error) {
		if k != key || s != record(key).Access {
			t.Error("bound Send received another lane's credential")
			return nil, ErrBinding
		}
		r, err := http.NewRequestWithContext(ctx, "POST", h.URL+"/fixture/native-responses", bytes.NewReader(req.Body))
		if err != nil {
			return nil, err
		}
		r.GetBody = nil
		r.Header.Set("Authorization", "Bearer "+s.Reveal())
		r.Header.Set("Accept-Encoding", "identity")
		return tr.RoundTrip(r)
	}
	return p, addr
}

func writeTerminalSSE(w http.ResponseWriter, data string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	_, _ = io.WriteString(w, data)
}

type terminalResult struct {
	out codexwire.Result
	err error
}

func TestNativeTerminalTwoTLSExits(t *testing.T) {
	j, dir := journal(t)
	var current atomic.Pointer[attemptlog.Journal]
	current.Store(j)
	lookup := func(id string) (attemptlog.Record, bool, error) { return current.Load().Lookup(id) }
	peer0, a := newTerminalPeer(t, primary, lookup)
	peer1, b := newTerminalPeer(t, backup, lookup)
	if a == b {
		t.Fatal("test must exercise independent sockets")
	}
	ps := []*terminalPeer{peer0, peer1}
	bridges := func() []*Bridge {
		return []*Bridge{
			bound(t, primary, model, manager(t, primary.Provider, nil), j, ps[0].send),
			bound(t, backup, model, manager(t, backup.Provider, nil), j, ps[1].send),
		}
	}
	bs := bridges()
	all := map[string]int{}
	totals := [2]int32{}
	checkCounts := func(t *testing.T) {
		t.Helper()
		for i, p := range ps {
			if p.hits.Load() != totals[i] || p.dials.Load() != totals[i] {
				t.Fatalf("wrong exit counts lane=%d (hits=%d, dials=%d, want=%d)", i, p.hits.Load(), p.dials.Load(), totals[i])
			}
		}
	}
	// Includes ordinary text that contains the literal overload marker. A
	// valid output delta is not a provider-error event or failover signal.
	events := []struct{ kind, p string }{
		{"response.created", `{"type":"response.created","response":{"id":"resp_fixture","status":"in_progress"}}`},
		{"response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","delta":"reasoning progress"}`},
		{"response.reasoning_text.delta", `{"type":"response.reasoning_text.delta","delta":"reasoning event"}`},
		{"response.output_text.delta", `{"type":"response.output_text.delta","delta":"user-output literal server_is_overloaded"}`},
		{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","delta":"{\"fixture\":true}"}`},
		{"response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","name":"fixture","arguments":"{}"}}`},
	}
	frame := func(data string) string { return "data: " + data + "\n\n" }

	for lane := range ps {
		t.Run(ps[lane].key.Provider, func(t *testing.T) {
			p, br := ps[lane], bs[lane]
			t.Run("native-no-preflight-progress", func(t *testing.T) {
				id := p.key.Provider + "-progress"
				all[id] = lane
				observed := make(chan codexwire.Event, len(events)+1)
				p.queue <- terminalPeerCase{id, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(200)
					for _, ev := range events {
						_, _ = io.WriteString(w, frame(ev.p))
						w.(http.Flusher).Flush()
						// Send the next piece only once the caller saw this event.
						// In particular preamble must appear BEFORE there are
						// any answer/reasoning/tool bytes or terminal to peek.
						select {
						case seen := <-observed:
							if seen.Type != ev.kind || string(seen.Data) != ev.p {
								t.Error("progress event changed or reordered")
							}
						case <-r.Context().Done():
							t.Error("event was buffered while upstream awaited credit")
							return
						case <-time.After(2 * time.Second):
							t.Error("missing immediate progress event")
							return
						}
					}
					_, _ = io.WriteString(w, terminal)
				}}
				out, err := br.Dispatch(t.Context(), id, "fixture", []byte(`{"stream":true,"input":"local"}`), func(_ context.Context, e codexwire.Event) error {
					observed <- e
					return nil
				})
				if err != nil || out.ID != "resp_fixture" || out.Status != "completed" || len(out.Output) != 1 ||
					!bytes.Contains(out.Output[0], []byte(`"function_call"`)) {
					t.Fatalf("ordinary native stream did not complete: %v", err)
				}
				select {
				case ev := <-observed:
					if ev.Type != "response.completed" || len(observed) != 0 {
						t.Fatal("wrong terminal forwarding")
					}
				default:
					t.Fatal("terminal not delivered")
				}
				totals[lane]++
				checkCounts(t)
			})
			for _, row := range []struct {
				name, contentType, body string
				status                  int
				want                    error
			}{
				{"empty-sse", "text/event-stream", "", 200, codexwire.ErrIncomplete},
				{"done-only", "text/event-stream", frame("[DONE]"), 200, codexwire.ErrIncomplete},
				{"terminal-empty", "text/event-stream", terminal, 200, nil},
				{"empty-json", "application/json", `{"output":[]}`, 200, ErrUpstream},
				{"http-overload", "application/json", `{"error":"fixture-private"}`, 503, ErrUpstream},
				{"typed-overload", "text/event-stream", frame(`{"type":"error","error":{"code":"server_is_overloaded","message":"fixture-private"}}`), 200, codexwire.ErrProvider},
				{"capacity", "text/event-stream", frame(`{"type":"response.failed","response":{"status":"failed","error":{"code":"model_at_capacity","message":"fixture-private"}}}`), 200, codexwire.ErrProvider},
				{"content-filter", "text/event-stream", frame(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}}`), 200, codexwire.ErrProvider},
				{"late-service-unavailable", "text/event-stream", frame(events[3].p) + frame(`{"type":"error","error":{"code":"service_unavailable_error","message":"fixture-private"}}`), 200, codexwire.ErrProvider},
			} {
				t.Run(row.name, func(t *testing.T) {
					id := p.key.Provider + "-" + row.name
					all[id] = lane
					p.queue <- terminalPeerCase{id, func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", row.contentType)
						w.WriteHeader(row.status)
						_, _ = io.WriteString(w, row.body)
					}}
					raw := []byte(`{"input":"local"}`)
					var sink func(context.Context, codexwire.Event) error
					seen := 0
					if row.name == "late-service-unavailable" {
						raw = []byte(`{"stream":true}`)
						sink = func(_ context.Context, e codexwire.Event) error {
							seen++
							if e.Type != events[3].kind {
								t.Error("provider failure frame was emitted")
							}
							return nil
						}
					}
					out, err := br.Dispatch(t.Context(), id, "", raw, sink)
					if row.want == nil {
						if err != nil || out.Status != "completed" || out.ID != "resp_fixture" || len(out.Output) != 0 || out.Usage != nil {
							t.Fatal("coherent empty terminal is not a missing response")
						}
					} else if !errors.Is(err, row.want) || !errors.Is(err, ErrUnknown) || out.ID != "" || strings.Contains(err.Error(), "fixture-private") {
						t.Fatal("incorrect delivery/fence result or unsanitized fault")
					}
					if (row.name == "late-service-unavailable") != (seen == 1) {
						t.Fatal("late error discarded prior delivered progress")
					}
					totals[lane]++
					checkCounts(t)
					for _, candidate := range bs {
						if _, err := candidate.Dispatch(t.Context(), id, "", []byte(input), nil); !errors.Is(err, attemptlog.ErrDuplicate) {
							t.Fatal("possible send can be replayed through a lane")
						}
					}
					checkCounts(t)
				})
			}
			for _, progress := range []bool{false, true} {
				t.Run(fmt.Sprintf("cancellation-after-progress-%t", progress), func(t *testing.T) {
					id := fmt.Sprintf("%s-cancel-%t", p.key.Provider, progress)
					all[id] = lane
					ready, canceled := make(chan struct{}), make(chan struct{})
					first := make(chan codexwire.Event, 1)
					p.queue <- terminalPeerCase{id, func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(200)
						if progress {
							_, _ = io.WriteString(w, frame(events[1].p))
						}
						w.(http.Flusher).Flush()
						close(ready)
						select {
						case <-r.Context().Done():
							close(canceled)
						case <-time.After(5 * time.Second):
							t.Error("upstream did not observe cancellation")
						}
					}}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					result := make(chan terminalResult, 1)
					go func() {
						out, err := br.Dispatch(ctx, id, "", []byte(`{"stream":true}`), func(_ context.Context, e codexwire.Event) error { first <- e; return nil })
						result <- terminalResult{out, err}
					}()
					select {
					case <-ready:
					case <-time.After(4 * time.Second):
						t.Fatal("no native TLS headers")
					}
					if progress {
						select {
						case ev := <-first:
							if ev.Type != events[1].kind {
								t.Fatal("wrong progress event before cancel")
							}
						case <-time.After(4 * time.Second):
							t.Fatal("reasoning not released")
						}
					}
					cancel()
					select {
					case got := <-result:
						if got.out.ID != "" || !errors.Is(got.err, context.Canceled) || !errors.Is(got.err, ErrUnknown) {
							t.Fatalf("cancel became successful or replayable: %v", got.err)
						}
					case <-time.After(4 * time.Second):
						t.Fatal("dispatch stuck")
					}
					select {
					case <-canceled:
					case <-time.After(4 * time.Second):
						t.Fatal("upstream not canceled")
					}
					if len(first) != 0 {
						t.Fatal("unexpected progress")
					}
					totals[lane]++
					checkCounts(t)
				})
			}
		})
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	j, err = attemptlog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	current.Store(j)
	defer j.Close()
	bs = bridges()
	for id, lane := range all {
		rec, found, err := j.Lookup(id)
		if err != nil || !found || rec.Intent.Provider != ps[lane].key.Provider {
			t.Fatal("durable attempt changed after reopen")
		}
		for _, candidate := range bs {
			if _, err := candidate.Dispatch(t.Context(), id, "", []byte(input), nil); !errors.Is(err, attemptlog.ErrDuplicate) {
				t.Fatal("possible send escaped the journal after restart")
			}
		}
	}
	checkCounts(t)
}
