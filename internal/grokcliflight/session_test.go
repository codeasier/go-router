//go:build linux || darwin

package grokcliflight

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/grokcliwire"
	"github.com/codeasier/go-router/internal/oauthconnection"
)

type turnVector struct {
	Name  string
	At    int64
	Raw   json.RawMessage
	Count uint64
	Turn  uint64
}

func pinnedTurns(t *testing.T) []turnVector {
	t.Helper()
	r, err := os.Open("testdata/turn-oracle.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	sc := bufio.NewScanner(r)
	var vectors []turnVector
	for sc.Scan() {
		var v turnVector
		if json.Unmarshal(sc.Bytes(), &v) != nil {
			t.Fatal("invalid pinned vector")
		}
		if len(v.Raw) != 0 {
			vectors = append(vectors, v)
		}
	}
	if sc.Err() != nil || len(vectors) != 7 {
		t.Fatal("missing pinned vectors")
	}
	return vectors
}

func TestLocalGrokSessionHintPrecedenceAndBounds(t *testing.T) {
	for _, row := range []struct{ raw, want string }{
		{`{"prompt_cache_key":"cache","session_id":"sid","conversation_id":"cid"}`, "cache"},
		{`{"prompt_cache_key":"  ","session_id":"sid","conversation_id":"cid"}`, "sid"},
		{`{"prompt_cache_key":"a\u000ab","session_id":0,"conversation_id":" cid "}`, "cid"},
		{`{"metadata":{"user_id":"not-an-identity"},"account":"other","device_id":"other"}`, ""},
		{`{"session_id":"旅","conversation_id":"example"}`, "example"},
		{`{"session_id":"` + strings.Repeat("a", 256) + `"}`, strings.Repeat("a", 256)},
		{`{"session_id":"` + strings.Repeat("a", 257) + `"}`, ""},
	} {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(row.raw), &fields); err != nil || sessionHint(fields) != row.want {
			t.Fatal("unexpected session selector")
		}
	}
	st := NewSessionTurns()
	st.now = func() time.Time { return time.Unix(1234, 0) }
	const older = "kept-by-access"
	if st.next(older, 1) != 1 || st.next("evicted-oldest", 1) != 1 || st.next(older, 1) != 2 {
		t.Fatal("bad starting state")
	}
	for i := 0; i < sessionTurnMax-1; i++ {
		st.next(strconv.Itoa(i), 1)
	}
	// Redo with a separately checked access order around capacity to avoid
	// counting implementation-only internal list movement as external proof.
	if len(st.turns) != sessionTurnMax || st.turns[older] == nil || st.turns["evicted-oldest"] != nil ||
		st.next("evicted-oldest", 1) != 1 || len(st.turns) != sessionTurnMax {
		t.Fatal("session turn cache not bounded/LRU or evicted turn not reset")
	}
	for i := 0; i < sessionTurnMax; i++ {
		if !st.reserve("active-" + strconv.Itoa(i)) {
			t.Fatal("unexpected reservation limit")
		}
	}
	if st.reserve("another") || st.reserve("active-0") {
		t.Fatal("busy session state not bounded")
	}
	st.release("active-0")
	if !st.reserve("another") {
		t.Fatal("freed reservation not reusable")
	}
}

type turnWireStep struct {
	id        string
	turn      uint64
	count     uint64
	scoped    string // empty if caller will establish the opaque ID
	interrupt bool
	entered   chan struct{}
	canceled  chan struct{}
}
type turnWireSeen struct{ session, request string }

var wireTurnUUID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)

func TestLocalGrokTurnsBoundHTTPAndTLS(t *testing.T) {
	j, dir := journal(t)
	var current atomic.Pointer[attemptlog.Journal]
	current.Store(j)
	st := NewSessionTurns()
	var millis atomic.Int64
	st.now = func() time.Time { return time.UnixMilli(millis.Load()) }
	keys := []oauthconnection.Key{
		key,
		{Provider: provider, Account: "acctB", Connection: key.Connection},
		{Provider: provider, Account: key.Account, Connection: "another-slot"},
	}
	type laneState struct {
		k        oauthconnection.Key
		in       chan turnWireStep
		out      chan turnWireSeen
		seq      atomic.Int32
		calls    atomic.Int32
		lookups  atomic.Int32
		tr       *http.Transport
		retained string
	}
	lanes := make([]*laneState, 0, len(keys))
	for _, k := range keys {
		l := &laneState{k: k, in: make(chan turnWireStep, 1), out: make(chan turnWireSeen, 1)}
		lanes = append(lanes, l)
		peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			l.calls.Add(1)
			var step turnWireStep
			select {
			case step = <-l.in:
			default:
				t.Error("unexpected resend or account selection")
				w.WriteHeader(500)
				return
			}
			b, err := io.ReadAll(io.LimitReader(r.Body, 8<<10))
			i, found, je := current.Load().Lookup(step.id)
			sid, rid := r.Header.Get("X-Grok-Session-Id"), r.Header.Get("X-Grok-Req-Id")
			var body map[string]json.RawMessage
			n, countErr := grokcliwire.UserTurns(b)
			if err != nil || je != nil || !found || countErr != nil || n != step.count || i.Intent.Provider != provider ||
				i.Intent.Operation != "responses" || i.Intent.BodyDigest != sha256.Sum256(b) || i.Intent.ConnectionID == "" ||
				r.TLS == nil || r.TLS.ServerName != "example.com" || r.Host != "cli-chat-proxy.grok.com" ||
				r.Method != "POST" || r.URL.RequestURI() != "/v1/responses" ||
				r.Header.Get("Authorization") != "Bearer "+record(k).Access.Reveal() ||
				r.Header.Get("X-Account") != "" || r.Header.Get("X-Grok-Agent-Id") != "" || r.Header.Get("X-Email") != "" ||
				sid != r.Header.Get("X-Grok-Conv-Id") || !wireTurnUUID.MatchString(sid) || !wireTurnUUID.MatchString(rid) ||
				step.scoped != "" && sid != step.scoped || r.Header.Get("X-Grok-Turn-Idx") != strconv.FormatUint(step.turn, 10) ||
				json.Unmarshal(b, &body) != nil || body["session_id"] != nil || body["conversation_id"] != nil {
				t.Error("unknown scoped continuity, transmitted identity, or durable wire binding")
			}
			l.out <- turnWireSeen{sid, rid}
			if step.entered != nil {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				close(step.entered)
				select {
				case <-r.Context().Done():
					close(step.canceled)
				case <-time.After(4 * time.Second):
					t.Error("held upstream not canceled")
				}
				return
			}
			if step.interrupt {
				simple(w, delta) // source read happened, no terminal response follows
			} else {
				simple(w, delta+terminal)
			}
		}))
		t.Cleanup(peer.Close)
		addr := peer.Listener.Addr().String()
		host, _, err := net.SplitHostPort(addr)
		if err != nil || host != "127.0.0.1" {
			t.Fatal("TLS fixture is not numeric loopback")
		}
		tr := peer.Client().Transport.(*http.Transport).Clone()
		tr.Proxy, tr.DisableKeepAlives, tr.DisableCompression = nil, true, true
		tr.TLSClientConfig = tr.TLSClientConfig.Clone()
		tr.TLSClientConfig.ServerName = "example.com"
		tr.TLSClientConfig.MinVersion = tls.VersionTLS12
		tr.DialContext = func(ctx context.Context, network, requested string) (net.Conn, error) {
			if network != "tcp" || requested != "cli-chat-proxy.grok.com:443" {
				return nil, errors.New("fixture refuses non-bound address")
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
		}
		l.tr = tr
		t.Cleanup(tr.CloseIdleConnections)
	}
	build := func(l *laneState, j *attemptlog.Journal, st *SessionTurns, newID func() string) *Handler {
		t.Helper()
		h := bind(t, l.k, "grok-build", j, manager(t, func(_ context.Context, selected oauthconnection.Key) (oauthconnection.Record, error) {
			l.lookups.Add(1)
			if selected != l.k {
				t.Error("unbound account lookup")
			}
			return record(selected), nil
		}), l.tr)
		h.newID = newID
		out, err := h.WithSessionTurns(st)
		if err != nil || h.sessions != nil {
			t.Fatal("optional session layer changed original handler")
		}
		return out
	}
	local := http.NewServeMux()
	for idx, l := range lanes {
		label := strconv.Itoa(idx)
		h := build(l, j, st, func() string { return label + "-" + strconv.Itoa(int(l.seq.Add(1))) })
		mount := "/" + label
		local.Handle(mount+"/", http.StripPrefix(mount, h))
	}
	front := httptest.NewServer(local)
	defer front.Close()
	must := func(i int, raw []byte, want, count uint64, interrupted bool) turnWireSeen {
		t.Helper()
		l := lanes[i]
		id := fmt.Sprintf("%d-%d", i, l.seq.Load()+1)
		l.in <- turnWireStep{id: id, turn: want, count: count, scoped: l.retained, interrupt: interrupted}
		rc, _, body := send(t, front.Client(), front.URL+"/"+strconv.Itoa(i), raw)
		if !interrupted && (rc != 200 || string(body) != finalJSON) ||
			interrupted && (rc != 502 || !bytes.Contains(body, []byte("upstream_incomplete")) || bytes.Contains(body, []byte("[DONE]"))) {
			t.Fatal("unexpected wire result")
		}
		select {
		case out := <-l.out:
			return out
		case <-time.After(4 * time.Second):
			t.Fatal("no TLS receipt")
			return turnWireSeen{}
		}
	}
	vectors := pinnedTurns(t)
	requests := make(map[string]bool)
	for _, v := range vectors {
		millis.Store(v.At)
		out := must(0, v.Raw, v.Turn, v.Count, false)
		if requests[out.request] || out.request == out.session {
			t.Fatal("request correlation reused")
		}
		requests[out.request] = true
		lanes[0].retained = out.session
	}
	for i := 1; i < len(lanes); i++ {
		out := must(i, vectors[0].Raw, 1, 1, false)
		lanes[i].retained = out.session
	}
	if lanes[0].retained == lanes[1].retained || lanes[1].retained == lanes[2].retained || lanes[2].retained == lanes[0].retained {
		t.Fatal("shared session across accounts or connections")
	}
	if lanes[0].calls.Load() != 7 || lanes[1].calls.Load() != 1 || lanes[2].calls.Load() != 1 {
		t.Fatal("multi-account state touched another exit")
	}
	must(0, vectors[0].Raw, 3, 1, true)
	ambiguousID := "0-8"
	must(0, vectors[0].Raw, 4, 1, false)
	// A busy session returns before journaling/credential access. The other
	// account, even sharing the same raw hint and connection label, can work.
	hold, gotCancel := make(chan struct{}), make(chan struct{})
	l := lanes[0]
	l.in <- turnWireStep{id: "0-10", turn: 5, count: 1, scoped: l.retained, entered: hold, canceled: gotCancel}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		r, _ := http.NewRequestWithContext(ctx, "POST", front.URL+"/0/v1/responses", bytes.NewReader(vectors[0].Raw))
		r.Header.Set("Content-Type", "application/json")
		// These cannot replace the explicit native session or scope.
		r.Header.Set("X-Session-Id", "caller-control")
		r.Header.Set("X-Grok-Turn-Idx", "999")
		resp, e := front.Client().Do(r)
		if resp != nil {
			_, e = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		done <- e
	}()
	select {
	case <-hold:
	case <-time.After(4 * time.Second):
		t.Fatal("hold did not start")
	}
	<-l.out
	status, _, body := send(t, front.Client(), front.URL+"/0", vectors[0].Raw)
	if status != 409 || !bytes.Contains(body, []byte("session_unavailable")) || l.seq.Load() != 10 ||
		l.lookups.Load() != 10 || l.calls.Load() != 10 {
		t.Fatal("busy conversation read credentials, allocated an attempt or dispatched")
	}
	must(1, vectors[0].Raw, 2, 1, false)
	cancel()
	select {
	case <-gotCancel:
	case <-time.After(4 * time.Second):
		t.Fatal("peer not canceled")
	}
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("caller not canceled")
	}
	front.Close() // wait for active handlers and journal lease teardown
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err := attemptlog.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	current.Store(j)
	fresh := NewSessionTurns()
	duplicate := httptest.NewServer(build(l, j, fresh, func() string { return ambiguousID }))
	defer duplicate.Close()
	if rc, _, _ := send(t, duplicate.Client(), duplicate.URL, vectors[0].Raw); rc != 503 ||
		l.calls.Load() != 10 || l.lookups.Load() != 10 || len(fresh.turns) != 0 {
		t.Fatal("ambiguous dispatch replayed across journal reopen or allocated a turn")
	}
	restarted := httptest.NewServer(build(l, j, fresh, func() string { return "new-unique" }))
	defer restarted.Close()
	l.in <- turnWireStep{id: "new-unique", turn: 1, count: 1}
	if rc, _, _ := send(t, restarted.Client(), restarted.URL, vectors[0].Raw); rc != 200 {
		t.Fatal("fresh process store did not recover for new requests")
	}
	if out := <-l.out; out.session == l.retained || requests[out.request] {
		t.Fatal("restart recovered a prior session or request ID")
	}
	bytesOnDisk, err := os.ReadFile(filepath.Join(dir, "dispatch-intents.v1"))
	if err != nil || bytes.Contains(bytesOnDisk, []byte("same-thread")) ||
		bytes.Contains(bytesOnDisk, []byte(l.retained)) || bytes.Contains(bytesOnDisk, []byte("fixture-acct")) {
		t.Fatal("local receipt exposes session metadata or a credential")
	}
}
