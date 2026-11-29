package singlepilot

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/attemptlog"
)

type unreadErrorBody struct{ reads, closes int }

func (b *unreadErrorBody) Read(p []byte) (int, error) {
	b.reads++
	return copy(p, "upstream-private-fixture"), io.EOF
}
func (b *unreadErrorBody) Close() error { b.closes++; return nil }

func TestOpenCodeGoUpstreamBadRequestScope(t *testing.T) {
	oc, err := OpenCodeGo("slot-a", []string{"glm-5"}, "fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	gen, err := Generic("custom", []string{"glm-5"}, "https://custom.invalid/v1", "fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		provider       string
		upstream, want int
		msg            string
	}{
		{"opencode-go", 400, 400, "upstream rejected Chat request"},
		{"custom", 400, 502, "invalid upstream response"},
		{"opencode-go", 401, 502, "invalid upstream response"},
		{"opencode-go", 307, 502, "invalid upstream response"},
		{"opencode-go", 429, 429, "upstream rate limited"},
		{"opencode-go", 500, 502, "invalid upstream response"},
	} {
		body := &unreadErrorBody{}
		intents, calls := 0, 0
		log := journalFunc(func(attemptlog.Intent) error { intents++; return nil })
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: tc.upstream, Header: http.Header{"Location": {"https://private.invalid"}, "X-Upstream": {"private-marker"}}, Body: body}, nil
		})
		h, err := connectionRoutes(log, rt, time.Second, oc, gen)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+tc.provider+`/glm-5","messages":[{"role":"user","content":"ok"}],"stream":false}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		wantBody := `{"error":{"message":"` + tc.msg + `"}}` + "\n"
		if calls != 1 || intents != 1 || body.reads != 0 || body.closes != 1 || w.Code != tc.want || w.Body.String() != wantBody || w.Header().Get("Location") != "" || w.Header().Get("X-Upstream") != "" {
			t.Fatalf("%s upstream %d: got %d %q, calls/intents/reads/closes %d/%d/%d/%d", tc.provider, tc.upstream, w.Code, w.Body.String(), calls, intents, body.reads, body.closes)
		}
	}
}
