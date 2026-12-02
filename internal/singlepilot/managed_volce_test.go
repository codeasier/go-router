package singlepilot

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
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
		{Name: "gpt-5.3", Policy: catalog.ModelPolicy{Thinking: "low"}},
		{Name: "gpt-5.4", Policy: catalog.ModelPolicy{Protocol: "responses", Thinking: "high", DropSummary: true}},
		{Name: "claude-opus-4.7", Policy: catalog.ModelPolicy{Protocol: "messages", Thinking: "medium"}},
		{Name: "auto", Policy: catalog.ModelPolicy{Protocol: "auto", DropSummary: true}},
	}

	for _, tc := range []struct {
		name, endpoint, operation, input, model, response, media string
		wantBodyParts, rejectBodyParts                           []string
		wantStatus                                               int
	}{
		{"chat configured", "/chat/completions", "chat", `{"model":"volceapi/gpt-5.3","stream":false}`, "gpt-5.3", chatResult, "application/json", []string{`"reasoning_effort":"low"`}, nil, 200},
		{"chat configured wins", "/chat/completions", "chat", `{"model":"volceapi/gpt-5.3","stream":false,"reasoning_effort":"high"}`, "gpt-5.3", chatResult, "application/json", []string{`"reasoning_effort":"low"`}, nil, 200},
		{"responses configured", "/responses", "responses", `{"model":"volceapi/gpt-5.4","input":"hello","reasoning":{"summary":"detailed"}}`, "gpt-5.4", responsesResult, "application/json", []string{`"reasoning":{"effort":"high"}`}, []string{`"summary"`}, 200},
		{"responses configured wins", "/responses", "responses", `{"model":"volceapi/gpt-5.4","input":"hello","reasoning":{"effort":"low","summary":"auto"},"stream":true}`, "gpt-5.4", responsesSSE, "text/event-stream", []string{`"reasoning":{"effort":"high"}`}, []string{`"summary"`}, 200},
		{"messages configured", "/messages", "messages", `{"model":"volceapi/claude-opus-4.7","messages":[],"max_tokens":64}`, "claude-opus-4.7", messagesResult, "application/json", []string{`"thinking":{"type":"adaptive"}`, `"output_config":{"effort":"medium"}`}, nil, 200},
		{"messages configured wins", "/messages", "messages", `{"model":"volceapi/claude-opus-4.7","messages":[],"max_tokens":64,"thinking":{"type":"disabled"},"stream":true}`, "claude-opus-4.7", messagesSSE, "text/event-stream", []string{`"thinking":{"type":"adaptive"}`, `"output_config":{"effort":"medium"}`}, nil, 200},
		{"omitted protocol follows Responses", "/responses", "responses", `{"model":"volceapi/gpt-5.3","input":"hello"}`, "gpt-5.3", responsesResult, "application/json", []string{`"input":"hello"`}, nil, 200},
		{"omitted protocol follows Messages", "/messages", "messages", `{"model":"volceapi/gpt-5.3","messages":[],"max_tokens":64}`, "gpt-5.3", messagesResult, "application/json", []string{`"max_tokens":64`}, nil, 200},
		{"auto follows Responses", "/responses", "responses", `{"model":"volceapi/auto","input":[{"role":"user","content":"hi"},{"type":"reasoning","summary":[{"type":"summary_text","text":"keep"}]}],"reasoning":{"summary":"drop"}}`, "auto", responsesResult, "application/json", []string{`"type":"message"`, `"text":"keep"`}, []string{`"reasoning":`}, 200},
		{"auto follows Chat", "/chat/completions", "chat", `{"model":"volceapi/auto","stream":false}`, "auto", chatResult, "application/json", []string{`"stream":false`}, nil, 200},
		{"auto follows Messages", "/messages", "messages", `{"model":"volceapi/auto","messages":[],"max_tokens":64,"stream":false,"stream_options":{"include_usage":true}}`, "auto", messagesResult, "application/json", []string{`"max_tokens":64`}, []string{`"stream_options"`}, 200},
		{"unknown model", "/chat/completions", "chat", `{"model":"volceapi/absent"}`, "", "", "", nil, nil, 404},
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
					t.Fatal("unknown model dispatched or silently fell back")
				}
			} else if calls != 1 || len(intents) != 1 || w.Header().Get("Content-Type") != tc.media || w.Body.String() != tc.response {
				t.Fatalf("did not forward the native result exactly once: %s", w.Body.String())
			}
		})
	}
}

func TestManagedVolceRejectionDoesNotTryAnotherProtocol(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			intents, calls := 0, 0
			transport := volcePolicyTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				defer r.Body.Close()
				if r.URL.Path != "/v1/responses" || intents != 1 {
					t.Fatalf("unexpected dispatch: %s, after %d intents", r.URL.Path, intents)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"error":"private-upstream-details"}`))}, nil
			})
			log := journalFunc(func(in attemptlog.Intent) error { intents++; return nil })
			routes, err := managedVolceCompiler("fixture-provider-key", log, transport, make(chan struct{}, 1))([]catalog.Model{{Name: "only-auto"}})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"volceapi/only-auto","input":"hi"}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			routes.ServeHTTP(w, r)
			if calls != 1 || intents != 1 || w.Code != status || strings.Contains(w.Body.String(), "private-upstream-details") {
				t.Fatalf("got %d calls, %d intents, response %d %s", calls, intents, w.Code, w.Body.String())
			}
		})
	}
}

func TestManagedVolceProtocolConversions(t *testing.T) {
	type wire struct {
		protocol, path, input, requestField, response, sse, outputField, event string
	}
	named := func(event, fields string) string {
		return fmt.Sprintf("event: %s\ndata: {\"type\":%q,%s}\n\n", event, event, fields)
	}
	const responseObject = `{"id":"resp_one","object":"response","status":"completed","model":"gpt-5.4","created_at":1234,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}],"usage":{"input_tokens":4,"output_tokens":3,"total_tokens":7}}`
	const messageObject = `{"id":"msg_one","type":"message","role":"assistant","model":"gpt-5.4","content":[{"type":"text","text":"answer"}],"stop_reason":"end_turn","usage":{"input_tokens":4,"output_tokens":3}}`
	wires := []wire{
		{"chat", "/chat/completions", `"messages":[{"role":"user","content":"question"}],"max_tokens":64`, "messages",
			`{"id":"chatcmpl-one","object":"chat.completion","model":"gpt-5.4","created":1234,"choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7}}`,
			"data: {\"id\":\"chatcmpl-one\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5.4\",\"created\":1234,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"answer\"},\"finish_reason\":null}]}\n\n" +
				"data: {\"id\":\"chatcmpl-one\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5.4\",\"created\":1234,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":3,\"total_tokens\":7}}\n\n" +
				"data: [DONE]\n\n", `"object":"chat.completion"`, `"finish_reason":"stop"`},
		{"responses", "/responses", `"input":[{"role":"user","content":"question"}],"max_output_tokens":64`, "input", responseObject,
			named("response.created", `"response":{"id":"resp_one","object":"response","model":"gpt-5.4","created_at":1234,"status":"in_progress","output":[]}`) +
				named("response.output_text.delta", `"delta":"answer","output_index":0,"content_index":0`) +
				named("response.completed", `"response":`+responseObject), `"object":"response"`, "event: response.completed"},
		{"messages", "/messages", `"messages":[{"role":"user","content":"question"}],"max_tokens":64`, "messages", messageObject,
			named("message_start", `"message":{"id":"msg_one","type":"message","role":"assistant","model":"gpt-5.4","content":[],"usage":{"input_tokens":4}}`) +
				named("content_block_start", `"index":0,"content_block":{"type":"text","text":""}`) +
				named("content_block_delta", `"index":0,"delta":{"type":"text_delta","text":"answer"}`) +
				named("content_block_stop", `"index":0`) +
				named("message_delta", `"delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}`) +
				named("message_stop", `"fixture":true`), `"type":"message"`, "event: message_stop"},
	}
	for _, source := range wires {
		for _, target := range wires {
			if source.protocol == target.protocol {
				continue
			}
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s-to-%s/stream=%v", source.protocol, target.protocol, stream), func(t *testing.T) {
					var intents []attemptlog.Intent
					calls := 0
					media, response := "application/json", target.response
					want := source.outputField
					// The pinned 9router JSON translator returns Chat Completions
					// for a Messages upstream even when the client uses Responses.
					if source.protocol == "responses" && target.protocol == "messages" {
						want = `"object":"chat.completion"`
					}
					if stream {
						media, response, want = "text/event-stream", target.sse, source.event
					}
					transport := volcePolicyTransport(func(r *http.Request) (*http.Response, error) {
						calls++
						defer r.Body.Close()
						body, err := io.ReadAll(r.Body)
						if err != nil || len(intents) != 1 || intents[0].Operation != target.protocol || intents[0].BodyDigest != sha256.Sum256(body) ||
							r.URL.String() != openaichat.VolceChatBaseURL+target.path || r.GetBody != nil ||
							!strings.Contains(string(body), `"`+target.requestField+`":`) || !strings.Contains(string(body), "question") {
							t.Fatalf("unexpected request %s %s, %v", r.URL, body, err)
						}
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(response))}, nil
					})
					log := journalFunc(func(in attemptlog.Intent) error { intents = append(intents, in); return nil })
					routes, err := managedVolceCompiler("fixture-provider-key", log, transport, make(chan struct{}, 1))(
						[]catalog.Model{{Name: "gpt-5.4", Policy: catalog.ModelPolicy{Protocol: target.protocol}}})
					if err != nil {
						t.Fatal(err)
					}
					r := httptest.NewRequest(http.MethodPost, "/v1"+source.path,
						strings.NewReader(fmt.Sprintf(`{"model":"volceapi/gpt-5.4","stream":%v,%s}`, stream, source.input)))
					r.Header.Set("Content-Type", "application/json")
					w := httptest.NewRecorder()
					routes.ServeHTTP(w, r)
					if calls != 1 || w.Code != 200 || w.Header().Get("Content-Type") != media ||
						!strings.Contains(w.Body.String(), "answer") || !strings.Contains(w.Body.String(), want) {
						t.Fatalf("calls=%d, HTTP %d, want %s in %s", calls, w.Code, want, w.Body.String())
					}
				})
			}
		}
	}
}
