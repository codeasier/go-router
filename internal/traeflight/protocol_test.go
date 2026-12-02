package traeflight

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
	for _, lane := range []string{"trae", "trae-enterprise"} {
		for _, source := range []string{"responses", "messages"} {
			t.Run(lane+"/"+source, func(t *testing.T) {
				j, _ := journal(t)
				calls := 0
				h := handler(t, owner(lane), j, func(_ context.Context, out Outbound, _ oauthconnection.Secret) (*http.Response, error) {
					calls++
					if !strings.Contains(string(out.Body), `"messages"`) {
						t.Fatal("not a native SOLO envelope")
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(finite))}, nil
				})
				body := `{"model":"m1","stream":false,"messages":[{"role":"user","content":"hi"}],"max_tokens":64}`
				if source == "responses" {
					body = `{"model":"m1","stream":false,"input":"hi"}`
				}
				r := httptest.NewRequest("POST", "/v1/"+source, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != 200 || calls != 1 || !strings.Contains(w.Body.String(), "yes") {
					t.Fatalf("HTTP %d, calls=%d, %s", w.Code, calls, w.Body.String())
				}
			})
		}
	}
}
