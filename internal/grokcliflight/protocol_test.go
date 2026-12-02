//go:build linux || darwin

package grokcliflight

import (
	"context"
	"github.com/codeasier/go-router/internal/oauthconnection"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOtherClientProtocols(t *testing.T) {
	for _, source := range []string{"chat/completions", "messages"} {
		t.Run(source, func(t *testing.T) {
			j, _ := journal(t)
			calls := 0
			m := manager(t, store(func(_ context.Context, k oauthconnection.Key) (oauthconnection.Record, error) { return record(k), nil }))
			h := bind(t, key, "grok-build", j, m, rt(func(r *http.Request) (*http.Response, error) {
				calls++
				defer r.Body.Close()
				body, _ := io.ReadAll(r.Body)
				if r.URL.String() != endpoint || !strings.Contains(string(body), `"input"`) {
					t.Fatal("wrong protocol boundary")
				}
				result := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"answer\"}]}]}}\n\n"
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(result))}, nil
			}))
			raw := `{"model":"grok-build","stream":false,"messages":[{"role":"user","content":"hello"}],"max_tokens":64}`
			r := httptest.NewRequest("POST", "/v1/"+source, strings.NewReader(raw))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 || calls != 1 || !strings.Contains(w.Body.String(), "answer") {
				t.Fatalf("HTTP %d, calls=%d, %s", w.Code, calls, w.Body.String())
			}
		})
	}
}
