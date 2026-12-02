package singlepilot

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/openaichat"
)

type volcePolicyTransport func(*http.Request) (*http.Response, error)

func (f volcePolicyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestManagedVolceRoutesSendPerModelPolicy(t *testing.T) {
	const chatResult = `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`
	const responsesResult = `{"id":"resp_1","object":"response","status":"completed","output":[],"reasoning":{"summary":"provider summary"}}`
	const messagesResult = `{"id":"msg_1","type":"message","role":"assistant","content":[]}`
	sse := func(typ, body string) string { return "event: " + typ + "\ndata: " + body + "\n\n" }
	responsesSSE := sse("response.created", `{"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}`) +
		sse("response.completed", `{"type":"response.completed","response":`+responsesResult+`}`)
	messagesSSE := sse("message_start", `{"type":"message_start","message":`+messagesResult+`}`) + sse("message_stop", `{"type":"message_stop"}`)
	policies := []catalog.Model{
		{Name: "first", Policy: catalog.ModelPolicy{Thinking: "low"}},
		{Name: "second", Policy: catalog.ModelPolicy{Protocol: "responses", Thinking: "high", DropSummary: true}},
		{Name: "third", Policy: catalog.ModelPolicy{Protocol: "messages", Thinking: "medium"}},
	}

	for _, tc := range []struct {
		name, endpoint, operation, input, model, response, media string
		wantBodyParts, rejectBodyParts                           []string
		wantStatus                                               int
	}{
		{"chat default", "/chat/completions", "chat", `{"model":"volceapi/first","stream":false}`, "first", chatResult, "application/json", []string{`"reasoning_effort":"low"`}, nil, 200},
		{"chat explicit", "/chat/completions", "chat", `{"model":"volceapi/first","stream":false,"reasoning_effort":"high"}`, "first", chatResult, "application/json", []string{`"reasoning_effort":"high"`}, nil, 200},
		{"responses default", "/responses", "responses", `{"model":"volceapi/second","input":"hello","reasoning":{"summary":"detailed"}}`, "second", responsesResult, "application/json", []string{`"reasoning":{"effort":"high"}`}, []string{`"summary"`}, 200},
		{"responses explicit stream", "/responses", "responses", `{"model":"volceapi/second","input":"hello","reasoning":{"effort":"low","summary":"auto"},"stream":true}`, "second", responsesSSE, "text/event-stream", []string{`"reasoning":{"effort":"low"}`}, []string{`"summary"`}, 200},
		{"messages default", "/messages", "messages", `{"model":"volceapi/third","messages":[],"max_tokens":64}`, "third", messagesResult, "application/json", []string{`"thinking":{"type":"adaptive"}`, `"output_config":{"effort":"medium"}`}, nil, 200},
		{"messages explicit stream", "/messages", "messages", `{"model":"volceapi/third","messages":[],"max_tokens":64,"thinking":{"type":"disabled"},"stream":true}`, "third", messagesSSE, "text/event-stream", []string{`"thinking":{"type":"disabled"}`}, []string{`"output_config"`}, 200},
		{"wrong protocol", "/chat/completions", "chat", `{"model":"volceapi/second"}`, "", "", "", nil, nil, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var intents []attemptlog.Intent
			calls := 0
			transport := volcePolicyTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				body, err := io.ReadAll(r.Body)
				_ = r.Body.Close()
				if err != nil || !json.Valid(body) || r.URL.String() != openaichat.VolceChatBaseURL+tc.endpoint ||
					r.Header.Get("Authorization") != "Bearer fixture-provider-key" || r.Header.Get("Cookie") != "" || r.GetBody != nil {
					t.Fatalf("did not build a fixed, single-attempt provider request: %v", err)
				}
				if want := (tc.operation == "messages"); (r.Header.Get("Anthropic-Version") == "2023-06-01") != want {
					t.Fatal("incorrect protocol-specific version header")
				}
				if len(intents) != 1 || intents[0].Operation != tc.operation || intents[0].Model != "volceapi/"+tc.model || intents[0].BodyDigest != sha256.Sum256(body) {
					t.Fatal("changed body or protocol without the matching durable intent")
				}
				for _, part := range append([]string{`"model":"` + tc.model + `"`}, tc.wantBodyParts...) {
					if !strings.Contains(string(body), part) {
						t.Errorf("outbound body missing %s: %s", part, body)
					}
				}
				for _, part := range tc.rejectBodyParts {
					if strings.Contains(string(body), part) {
						t.Errorf("outbound body should omit %s: %s", part, body)
					}
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {tc.media}}, Body: io.NopCloser(strings.NewReader(tc.response))}, nil
			})
			log := journalFunc(func(in attemptlog.Intent) error { intents = append(intents, in); return nil })
			routes, err := managedVolceCompiler("fixture-provider-key", log, transport, make(chan struct{}, 16))(policies)
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodPost, "/v1"+tc.endpoint, strings.NewReader(tc.input))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer client-key")
			r.Header.Set("Cookie", "client-value")
			w := httptest.NewRecorder()
			routes.ServeHTTP(w, r)
			if w.Code != tc.wantStatus {
				t.Fatalf("got HTTP %d, want %d: %s", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantStatus != 200 {
				if calls != 0 || len(intents) != 0 {
					t.Fatal("protocol mismatch dispatched or silently fell back")
				}
			} else if calls != 1 || len(intents) != 1 || w.Header().Get("Content-Type") != tc.media || w.Body.String() != tc.response {
				t.Fatalf("did not forward the native result exactly once: %s", w.Body.String())
			}
		})
	}
}
