package minimaxflight

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOtherClientProtocols(t *testing.T) {
	for _, source := range []string{"chat/completions", "responses"} {
		t.Run(source, func(t *testing.T) {
			calls := 0
			f := rig(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/mavis/api/v1/llm/v1/messages" || r.Header.Get("Authorization") != "Bearer "+bearer {
					t.Error("lost native binding")
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, response)
			})
			h := f.handler(t, "MiniMax-M3", "", nil)
			body := `{"model":"MiniMax-M3","stream":false,"messages":[{"role":"user","content":"fixture"}],"max_tokens":64}`
			if source == "responses" {
				body = `{"model":"MiniMax-M3","stream":false,"input":"fixture","max_output_tokens":64}`
			}
			r := httptest.NewRequest("POST", "/v1/"+source, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 || calls != 1 || !strings.Contains(w.Body.String(), "fixture worked") {
				t.Fatalf("HTTP %d, calls=%d, %s", w.Code, calls, w.Body.String())
			}
		})
	}
}
