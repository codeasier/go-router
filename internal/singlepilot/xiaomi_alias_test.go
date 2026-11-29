package singlepilot

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/openaichat"
)

func TestXiaomiLegacyAliasUsesConfiguredCanonicalRoute(t *testing.T) {
	const canonical = "xiaomi-tokenplan/mimo-v2.6-pro"
	const legacy = "xiaomi-tokenplan-cn/mimo-v2.6-pro"
	const key = "test-xiaomi-alias-secret"
	configured, err := Xiaomi([]string{"mimo-v2.6-pro"}, "sgp", key)
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := url.Parse(openaichat.XiaomiTokenPlanChatBaseURL("sgp") + "/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	var calls, intents atomic.Int32
	firstBody := make(chan string, 1)
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if intents.Load() != n || r.TLS == nil || r.Host != upstream.Host || r.URL.RequestURI() != upstream.RequestURI() ||
			r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("outbound route, credential or journal ordering differs")
		}
		b, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(b), `"model":"mimo-v2.6-pro"`) || strings.Contains(string(b), "xiaomi-tokenplan") {
			t.Error("upstream must receive the canonical unqualified model")
		}
		switch n {
		case 1:
			firstBody <- string(b)
		case 2:
			select {
			case body := <-firstBody:
				if body != string(b) {
					t.Error("outbound body differs for alias")
				}
			default:
				t.Error("no canonical request")
			}
		default:
			t.Error("unexpected extra upstream attempt")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer peer.Close()
	tr := peer.Client().Transport.(*http.Transport).Clone()
	defer tr.CloseIdleConnections()
	tr.TLSClientConfig.ServerName = "example.com" // trusted httptest certificate SAN
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != upstream.Host+":443" {
			return nil, fmt.Errorf("unexpected upstream authority")
		}
		return (&net.Dialer{}).DialContext(ctx, network, peer.Listener.Addr().String())
	}
	journal := journalFunc(func(in attemptlog.Intent) error {
		if in.Provider != "xiaomi-tokenplan" || in.Model != canonical || in.ConnectionID != "xiaomi-tokenplan" || in.Operation != "chat" {
			t.Error("legacy ID escaped the canonical journal route")
		}
		intents.Add(1)
		return nil
	})
	h, err := connectionRoutes(journal, tr, 2*time.Second, configured)
	if err != nil {
		t.Fatal(err)
	}
	list := httptest.NewRecorder()
	h.ServeHTTP(list, httptest.NewRequest("GET", "/v1/models", nil))
	if list.Code != 200 || strings.Count(list.Body.String(), canonical) != 1 || strings.Contains(list.Body.String(), "xiaomi-tokenplan-cn") {
		t.Fatalf("expected one canonical catalog entry, got %s", list.Body.String())
	}
	request := func(h http.Handler, model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":false}`, model)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	for _, model := range []string{canonical, legacy} {
		w := request(h, model)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "ok") {
			t.Errorf("%s: status %d, body %s", model, w.Code, w.Body.String())
		}
	}
	if w := request(h, "xiaomi-tokenplan-cn/unknown"); w.Code != 404 {
		t.Fatalf("unknown legacy model status: %d", w.Code)
	}
	withoutXiaomi, err := connectionRoutes(journal, tr, 2*time.Second, XAI([]string{"grok-fixture"}, "test-xai-alias-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if w := request(withoutXiaomi, legacy); w.Code != 404 {
		t.Fatalf("unconfigured alias status: %d", w.Code)
	}
	for _, prefix := range []string{"xiaomi-tokenplan", "xiaomi-tokenplan-cn"} {
		if _, err := Generic(prefix, []string{"mimo-v2.6-pro"}, "https://example.invalid", "test-unrelated-key"); err == nil {
			t.Fatalf("generic connection claimed %s", prefix)
		}
	}
	if calls.Load() != 2 || intents.Load() != 2 {
		t.Fatalf("calls/intents = %d/%d, want 2/2", calls.Load(), intents.Load())
	}
}
