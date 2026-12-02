//go:build linux || darwin

package codexflight

import (
	"context"
	"github.com/codeasier/go-router/internal/codexwire"
	"github.com/codeasier/go-router/internal/oauthconnection"
	"github.com/codeasier/go-router/internal/protocol"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMessagesClientBothCodexLanes(t *testing.T) {
	for _, key := range []oauthconnection.Key{primary, backup} {
		t.Run(key.Provider, func(t *testing.T) {
			j, _ := journal(t)
			calls := 0
			b := bound(t, key, model, manager(t, key.Provider, nil), j, func(_ context.Context, k oauthconnection.Key, _ oauthconnection.Secret, request codexwire.Request) (*http.Response, error) {
				calls++
				if k != key || !strings.Contains(string(request.Body), `"input"`) {
					t.Fatal("wrong native binding")
				}
				return good("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"answer\"}]}]}}\n\n"), nil
			})
			h := protocol.Wrap(key.Provider, "fixture-model", protocol.Responses, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				serveCodex(w, r, b, raw, "fixture-model", codexwire.UpstreamOptions{Format: codexwire.FormatResponses})
			}))
			r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"fixture-model","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 || calls != 1 || !strings.Contains(w.Body.String(), `"type":"message"`) || !strings.Contains(w.Body.String(), "answer") {
				t.Fatalf("HTTP %d, calls=%d, %s", w.Code, calls, w.Body.String())
			}
		})
	}
}
