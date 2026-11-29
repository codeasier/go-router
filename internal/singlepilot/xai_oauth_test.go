package singlepilot

import (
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
	"github.com/codeasier/go-router/internal/oauthconnection"
)

var fixtureBinding = oauthconnection.Key{Provider: "xai", Account: "account-a", Connection: "slot-a"}

type readOnlyLookup func(context.Context, oauthconnection.Key) (oauthconnection.Record, error)

func (f readOnlyLookup) Load(ctx context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
	return f(ctx, k)
}
func (readOnlyLookup) Claim(context.Context, oauthconnection.Key, uint64) (uint64, error) {
	panic("unexpected refresh claim")
}
func (readOnlyLookup) Commit(context.Context, oauthconnection.Key, uint64, oauthconnection.Credentials) error {
	panic("unexpected refresh commit")
}

func testOAuthManager(t *testing.T, provider string, load readOnlyLookup) *oauthconnection.Manager {
	t.Helper()
	m, e := oauthconnection.New(provider, load, func(context.Context, oauthconnection.Key, oauthconnection.Secret) (oauthconnection.Credentials, error) {
		panic("unexpected refresh")
	}, time.Now, 0)
	if e != nil {
		t.Fatal(e)
	}
	return m
}
func freshRecord(t *testing.T, k oauthconnection.Key, token string) oauthconnection.Record {
	t.Helper()
	s, e := oauthconnection.NewSecret(token)
	if e != nil {
		t.Fatal(e)
	}
	return oauthconnection.Record{Credentials: oauthconnection.Credentials{Key: k, Access: s, ExpiresAt: time.Now().Add(time.Hour)}, Revision: 1, Active: true}
}
func testOAuthConn(t *testing.T, m *oauthconnection.Manager) Connection {
	t.Helper()
	c, e := XAIOAuth([]string{"grok-4"}, fixtureBinding, m)
	if e != nil {
		t.Fatal(e)
	}
	return c
}
func callOAuth(h http.Handler, ctx context.Context, model string, stream bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"stream":%t}`, model, stream))).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	for _, k := range []string{"Authorization", "Cookie", "X-Account", "X-Connection", "X-Opencode-Session", "X-Forwarded-Host"} {
		r.Header.Set(k, "ingress-marker")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestXAIOAuthBindingBeforeSideEffects(t *testing.T) {
	m := testOAuthManager(t, "xai", func(context.Context, oauthconnection.Key) (oauthconnection.Record, error) {
		t.Fatal("startup or invalid request touched credential store")
		return oauthconnection.Record{}, nil
	})
	for _, tc := range []struct {
		k       oauthconnection.Key
		models  []string
		manager *oauthconnection.Manager
	}{
		{fixtureBinding, []string{"grok-4"}, nil},
		{oauthconnection.Key{Provider: "other", Account: "account-a", Connection: "slot-a"}, []string{"grok-4"}, m},
		{oauthconnection.Key{Provider: "xai", Account: "account-a"}, []string{"grok-4"}, m},
		{oauthconnection.Key{Provider: "xai", Connection: "slot-a"}, []string{"grok-4"}, m},
		{oauthconnection.Key{Provider: "xai", Account: "a/b", Connection: "slot-a"}, []string{"grok-4"}, m},
		{fixtureBinding, []string{"grok-imagine-video"}, m}, {fixtureBinding, nil, m},
	} {
		if c, e := XAIOAuth(tc.models, tc.k, tc.manager); e == nil || c.id != "" {
			t.Fatal("partial binding accepted")
		}
	}
	c := testOAuthConn(t, m)
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected dispatch"); return nil, nil })
	log := journalFunc(func(attemptlog.Intent) error { t.Fatal("unexpected journal"); return nil })
	for _, mutate := range []func(*Connection){func(c *Connection) { c.key = "fixture-key" }, func(c *Connection) { c.headers = map[string]string{} }, func(c *Connection) { c.openCodeConnection = "other" }, func(c *Connection) { c.prepare = XAI(nil, "").prepare }} {
		bad := c
		mutate(&bad)
		if h, e := connectionRoutes(log, rt, time.Second, bad); e == nil || h != nil {
			t.Fatal("mixed route admitted")
		}
	}
	if h, e := connectionRoutes(log, rt, time.Second, c, XAI([]string{"grok-3"}, "fixture-static")); e == nil || h != nil {
		t.Fatal("ambiguous dual-mode provider accepted")
	}
	h, e := connectionRoutes(log, rt, time.Second, c)
	if e != nil {
		t.Fatal(e)
	}
	for _, path := range []string{"/readyz", "/v1/models"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || strings.Contains(w.Body.String(), "account-a") || strings.Contains(w.Body.String(), "slot-a") {
			t.Fatal("bad startup metadata")
		}
	}
	if w := callOAuth(h, context.Background(), "xai/unknown", false); w.Code != 404 {
		t.Fatal(w.Code)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	callOAuth(h, ctx, "xai/grok-4", false)
}

func TestXAIOAuthLookupAndJournalFailClosed(t *testing.T) {
	for _, mode := range []string{"journal", "provider", "load", "foreign-account", "foreign-connection", "foreign-provider", "inactive", "pending", "invalid-wire-token"} {
		t.Run(mode, func(t *testing.T) {
			intents, loads := 0, 0
			provider := "xai"
			if mode == "provider" {
				provider = "other"
			}
			m := testOAuthManager(t, provider, func(ctx context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
				loads++
				if intents != 1 || k != fixtureBinding {
					t.Fatal("unbound lookup before journal")
				}
				if mode == "load" {
					return oauthconnection.Record{}, errors.New("private-marker")
				}
				r := freshRecord(t, k, "fixture-token")
				switch mode {
				case "foreign-account":
					r.Credentials.Key.Account = "other"
				case "foreign-connection":
					r.Credentials.Key.Connection = "other"
				case "foreign-provider":
					r.Credentials.Key.Provider = "other"
				case "inactive":
					r.Active = false
				case "pending":
					r.Pending = true
				case "invalid-wire-token":
					r = freshRecord(t, k, "!private-marker!")
				}
				return r, nil
			})
			h, e := connectionRoutes(journalFunc(func(in attemptlog.Intent) error {
				intents++
				if mode == "journal" {
					return errors.New("private-marker")
				}
				return nil
			}),
				roundTripFunc(func(*http.Request) (*http.Response, error) {
					t.Fatal("failed credential reached inference")
					return nil, nil
				}), time.Second, testOAuthConn(t, m))
			if e != nil {
				t.Fatal(e)
			}
			w := callOAuth(h, context.Background(), "xai/grok-4", false)
			want := 1
			if mode == "provider" || mode == "journal" {
				want = 0
			}
			if w.Code != 503 || intents != 1 || loads != want || strings.Contains(w.Body.String(), "private-marker") {
				t.Fatalf("status=%d intents=%d loads=%d", w.Code, intents, loads)
			}
		})
	}
}

func TestXAIOAuthSingleNodeLoopbackTLS(t *testing.T) {
	var calls, lookups, intents atomic.Int32
	digest := make(chan [sha256.Size]byte, 1)
	headersForCancel := make(chan struct{})
	peerCanceled := make(chan struct{})
	const frame = "data: " + `{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"fixture-ok"}}]}` + "\n\n"
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := calls.Add(1)
		if r.Method != "POST" || r.Host != "api.x.ai" || r.URL.Path != "/v1/chat/completions" || r.URL.RawQuery != "" || r.TLS == nil || r.Header.Get("Authorization") != fmt.Sprintf("Bearer synth-token-%d", i) || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("wrong fixed native route or credential")
		}
		for _, k := range []string{"Cookie", "X-Account", "X-Connection", "X-Opencode-Session", "X-Forwarded-Host"} {
			if r.Header.Get(k) != "" {
				t.Error("ingress hint leaked")
			}
		}
		b, _ := io.ReadAll(r.Body)
		if sha256.Sum256(b) != <-digest || calls.Load() != lookups.Load() || lookups.Load() != intents.Load() || !strings.Contains(string(b), `"model":"grok-4"`) {
			t.Error("journal/body/credential order mismatch")
		}
		switch i {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"fixture-ok"}}]}`)
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, frame+"data: [DONE]\n\n")
		case 3:
			w.Header().Set("Location", "https://unrouted.invalid/")
			w.WriteHeader(307)
		case 4:
			w.WriteHeader(401)
			io.WriteString(w, "provider-private")
		case 5:
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, frame)
			w.(http.Flusher).Flush()
			close(headersForCancel)
			select {
			case <-r.Context().Done():
				close(peerCanceled)
			case <-time.After(3 * time.Second):
				t.Error("upstream SSE not closed on cancel")
			}
		default:
			t.Error("unexpected replay")
		}
	}))
	defer peer.Close()
	tr := peer.Client().Transport.(*http.Transport).Clone()
	defer tr.CloseIdleConnections()
	tr.Proxy = nil
	tr.TLSClientConfig.ServerName = "example.com"
	tr.DialContext = func(ctx context.Context, n, addr string) (net.Conn, error) {
		if addr != "api.x.ai:443" {
			t.Errorf("unexpected dial: %s", addr)
			return nil, net.ErrClosed
		}
		return (&net.Dialer{}).DialContext(ctx, n, peer.Listener.Addr().String())
	}
	m := testOAuthManager(t, "xai", func(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
		i := lookups.Add(1)
		if i != intents.Load() || k != fixtureBinding {
			t.Error("lookup order or key")
		}
		return freshRecord(t, k, fmt.Sprintf("synth-token-%d", i)), nil
	})
	j := journalFunc(func(in attemptlog.Intent) error {
		intents.Add(1)
		if in.Provider != "xai" || in.ConnectionID != "slot-a" || in.Model != "xai/grok-4" || in.Operation != "chat" {
			t.Error("wrong recorded route")
		}
		digest <- in.BodyDigest
		return nil
	})
	h, e := connectionRoutes(j, tr, 5*time.Second, testOAuthConn(t, m))
	if e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		stream bool
		code   int
		want   string
	}{{false, 200, "fixture-ok"}, {true, 200, "[DONE]"}, {false, 502, "invalid upstream"}, {false, 502, "invalid upstream"}} {
		w := callOAuth(h, context.Background(), "xai/grok-4", tc.stream)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), "provider-private") || strings.Contains(w.Body.String(), "synth-token") || w.Header().Get("Location") != "" {
			t.Errorf("status=%d", w.Code)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- callOAuth(h, ctx, "xai/grok-4", true) }()
	select {
	case <-headersForCancel:
	case <-time.After(2 * time.Second):
		t.Fatal("no stream")
	}
	cancel()
	select {
	case w := <-done:
		if strings.Contains(w.Body.String(), "[DONE]") {
			t.Fatal("fabricated stream terminator")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("router stuck")
	}
	select {
	case <-peerCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream body stayed open")
	}
	if calls.Load() != 5 || lookups.Load() != 5 || intents.Load() != 5 {
		t.Fatal("wrong attempt count")
	}
}

// Single-threaded lifecycle fixture: exercise the real manager's claim/commit
// through the handler. Do not confuse this with durable-store or real issuer acceptance.
type rotatingFixture struct {
	r     oauthconnection.Record
	steps []string
}

func (s *rotatingFixture) Load(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
	s.steps = append(s.steps, "load")
	if s.r.Key != k {
		return oauthconnection.Record{}, errors.New("wrong key")
	}
	return s.r, nil
}
func (s *rotatingFixture) Claim(_ context.Context, k oauthconnection.Key, rev uint64) (uint64, error) {
	s.steps = append(s.steps, "claim")
	if s.r.Key != k || s.r.Revision != rev || s.r.Pending {
		return 0, errors.New("invalid claim")
	}
	s.r.Pending = true
	s.r.Revision++
	return s.r.Revision, nil
}
func (s *rotatingFixture) Commit(_ context.Context, k oauthconnection.Key, rev uint64, c oauthconnection.Credentials) error {
	s.steps = append(s.steps, "commit")
	if c.Key != k || s.r.Key != k || s.r.Revision != rev || !s.r.Pending {
		return errors.New("invalid commit")
	}
	s.r.Credentials = c
	s.r.Pending = false
	s.r.Revision++
	return nil
}
func TestXAIOAuthRefreshBeforeInferenceAndUnknownOutcomeFence(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		t.Run(fmt.Sprintf("uncertain=%t", uncertain), func(t *testing.T) {
			s := &rotatingFixture{r: freshRecord(t, fixtureBinding, "expired-fixture")}
			s.r.ExpiresAt = time.Now().Add(-time.Hour)
			s.r.Refresh, _ = oauthconnection.NewSecret("first-refresh")
			m, e := oauthconnection.New("xai", s, func(_ context.Context, k oauthconnection.Key, r oauthconnection.Secret) (oauthconnection.Credentials, error) {
				s.steps = append(s.steps, "exchange")
				if r.Reveal() != "first-refresh" || k != fixtureBinding || !s.r.Pending {
					t.Fatal("wrong exchange scope or fence")
				}
				if uncertain {
					return oauthconnection.Credentials{}, errors.New("unknown-sensitive-outcome")
				}
				c := freshRecord(t, k, "rotated-fixture").Credentials
				c.Refresh, _ = oauthconnection.NewSecret("next-refresh")
				return c, nil
			}, time.Now, time.Second)
			if e != nil {
				t.Fatal(e)
			}
			tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				s.steps = append(s.steps, "infer")
				if s.r.Pending || s.r.Revision != 3 || r.Header.Get("Authorization") != "Bearer rotated-fixture" {
					t.Fatal("inference before refresh was committed")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`))}, nil
			})
			h, e := connectionRoutes(journalFunc(func(attemptlog.Intent) error { s.steps = append(s.steps, "intent"); return nil }), tr, time.Second, testOAuthConn(t, m))
			if e != nil {
				t.Fatal(e)
			}
			for i := 0; i < 2; i++ {
				w := callOAuth(h, context.Background(), "xai/grok-4", false)
				want := 200
				if uncertain {
					want = 503
				}
				if w.Code != want || strings.Contains(w.Body.String(), "unknown-sensitive-outcome") {
					t.Fatal(w.Code)
				}
			}
			want := "intent load claim exchange commit infer intent load infer"
			if uncertain {
				want = "intent load claim exchange intent load"
			}
			if got := strings.Join(s.steps, " "); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}
