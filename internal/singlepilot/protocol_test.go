package singlepilot

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/oauthconnection"
	"github.com/codeasier/go-router/internal/protocol"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProviderProtocolDispatches(t *testing.T) {
	xiaomi, err := Xiaomi([]string{"mimo-v2.6-pro"}, "cn", "xiaomi-key")
	if err != nil {
		t.Fatal(err)
	}
	ocChat, _ := OpenCodeGo("oc-chat", []string{"glm-5"}, "oc-key")
	ocResponses, _ := OpenCodeGo("oc-resp", []string{"grok-4.7"}, "oc-key")
	ocMessages, _ := OpenCodeGo("oc-msg", []string{"claude-haiku-5-5"}, "oc-key")
	generic, _ := Generic("compatible", []string{"custom"}, "https://fixed.invalid/v1", "generic-key")
	manager := testOAuthManager(t, "xai", func(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
		return freshRecord(t, k, "oauth-key"), nil
	})
	oauth := testOAuthConn(t, manager)
	for _, connection := range []Connection{Volce([]string{"gpt-5.4"}, "volce-key"), XAI([]string{"grok-4.7"}, "xai-key"), oauth, xiaomi, ocChat, ocResponses, ocMessages, generic} {
		for _, source := range []string{protocol.Responses, protocol.Messages, protocol.Chat} {
			if source == protocol.Chat && (connection.openCodeConnection == "" || connection.models[0] == "glm-5") {
				continue
			}
			t.Run(connection.id+"/"+connection.models[0]+"/"+source, func(t *testing.T) {
				target := protocol.Target(connection.id, connection.models[0], source, "")
				calls := 0
				var intents []attemptlog.Intent
				transport := volcePolicyTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					defer r.Body.Close()
					body, _ := io.ReadAll(r.Body)
					if len(intents) != 1 || intents[0].Provider != connection.id || intents[0].ConnectionID != connection.connectionID() || intents[0].BodyDigest != sha256.Sum256(body) || intents[0].Operation != target || r.GetBody != nil {
						t.Fatalf("invalid dispatch fence: %+v", intents)
					}
					wantKey := "Bearer " + connection.key
					if connection.xaiOAuth != nil {
						wantKey = "Bearer oauth-key"
					}
					header := "Authorization"
					if target == protocol.Messages && (connection.id == "opencode-go" || connection.id == xiaomiProviderID) {
						header, wantKey = "X-Api-Key", connection.key
					}
					if r.Header.Get(header) != wantKey || r.Header.Get("Cookie") != "" {
						t.Fatal("credential binding changed")
					}
					if connection.openCodeConnection != "" && r.Header.Get("X-Opencode-Session") == "" {
						t.Fatal("missing connection session")
					}
					bodyResponse := `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}`
					if target == protocol.Responses {
						bodyResponse = `{"id":"resp_fixture","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}]}`
					}
					if target == protocol.Messages {
						bodyResponse = `{"id":"msg_fixture","type":"message","role":"assistant","content":[{"type":"text","text":"answer"}]}`
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(bodyResponse))}, nil
				})
				routes, err := connectionRoutes(journalFunc(func(in attemptlog.Intent) error { intents = append(intents, in); return nil }), transport, time.Second, connection)
				if err != nil {
					t.Fatal(err)
				}
				body := fmt.Sprintf(`{"model":%q,"stream":false,"messages":[{"role":"user","content":"hello"}],"max_tokens":64}`, connection.id+"/"+connection.models[0])
				if source == protocol.Responses {
					body = fmt.Sprintf(`{"model":%q,"stream":false,"input":"hello"}`, connection.id+"/"+connection.models[0])
				}
				r := httptest.NewRequest("POST", protocol.Path(source), strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Cookie", "ingress-secret")
				w := httptest.NewRecorder()
				routes.ServeHTTP(w, r)
				if w.Code != 200 || calls != 1 || !strings.Contains(w.Body.String(), "answer") {
					t.Fatalf("HTTP %d, calls %d, body %s", w.Code, calls, w.Body.String())
				}
			})
		}
	}
}

func TestConvertedProviderStreamAbortsOnTruncation(t *testing.T) {
	calls, intents := 0, 0
	transport := volcePolicyTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		_ = r.Body.Close()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"id\":\"chatcmpl-fixture01\",\"object\":\"chat.completion.chunk\",\"model\":\"grok-4.7\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n"))}, nil
	})
	routes, err := connectionRoutes(journalFunc(func(attemptlog.Intent) error { intents++; return nil }), transport, time.Second, XAI([]string{"grok-4.7"}, "fixture-key"))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"xai/grok-4.7","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	var aborted any
	func() {
		defer func() { aborted = recover() }()
		routes.ServeHTTP(w, r)
	}()
	if aborted != http.ErrAbortHandler || calls != 1 || intents != 1 || !strings.Contains(w.Body.String(), "partial") || strings.Contains(w.Body.String(), "message_stop") {
		t.Fatalf("abort=%v, calls=%d, intents=%d, body=%s", aborted, calls, intents, w.Body.String())
	}
}
