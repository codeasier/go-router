package antigravityflight

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOtherClientProtocols(t *testing.T) {
	for _, source := range []string{"messages", "responses"} {
		t.Run(source, func(t *testing.T) {
			_, j := newJournal(t)
			calls := 0
			h, err := New(model, "fixture", j, func(_ context.Context, m string, body []byte) (io.ReadCloser, error) {
				calls++
				if m != model || !strings.Contains(string(body), `"contents"`) {
					t.Fatal("not a native Gemini envelope")
				}
				return io.NopCloser(strings.NewReader(sse(first) + sse(final))), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			body := `{"model":"gemini-pro-agent","messages":[{"role":"user","content":"hello"}],"stream":false}`
			if source == "responses" {
				body = `{"model":"gemini-pro-agent","input":"hello","stream":false}`
			}
			r := httptest.NewRequest("POST", "/v1/"+source, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 || calls != 1 || !strings.Contains(w.Body.String(), "一二") {
				t.Fatalf("HTTP %d, calls=%d, %s", w.Code, calls, w.Body.String())
			}
		})
	}
}
