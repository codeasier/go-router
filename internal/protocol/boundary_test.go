package protocol

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestToolStringOrderAndAmbiguousJSON(t *testing.T) {
	if got := stringify("line\u2028paragraph\u2029literal\\u2028"); got != "\"line\u2028paragraph\u2029literal\\\\u2028\"" {
		t.Fatalf("JS string encoding changed: %q", got)
	}
	raw := []byte(`{"model":"gpt-5.4","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_one","name":"example","input":{"z":1,"10":"ten","2":"two","a":2}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_one","content":"ok"}]}]}`)
	_, body, err := Prepare(t.Context(), Options{Provider: "volceapi", Model: "gpt-5.4", Source: Messages, Target: Chat, TranslateOnly: true}, raw)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Decode(body)
	fn := obj(obj(list(obj(list(b["messages"])[0])["tool_calls"])[0])["function"])
	if fn["arguments"] != `{"2":"two","10":"ten","z":1,"a":2}` {
		t.Fatal(fn["arguments"])
	}
	for _, raw := range []string{`{"model":"a","model":"b"}`, `{"model":"a","messages":[{"role":"user","role":"assistant","content":"x"}]}`, `{"model":"a","stream":null}`} {
		if _, _, err := Inspect([]byte(raw)); err == nil {
			t.Fatal("ambiguous request accepted")
		}
	}
}
func TestHTTPConversionSplitCRLFAndFailure(t *testing.T) {
	const frame = "event: message_start\r\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_fixture01\",\"model\":\"gpt-5.4\"}}\r\n\r\nevent: content_block_delta\r\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"answer\"}}\r\n\r\nevent: message_delta\r\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\r\n\r\nevent: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n"
	for _, status := range []int{200, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			h := Wrap("volceapi", "gpt-5.4", Messages, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/v1/messages" {
					t.Fatal(r.URL.Path)
				}
				if status != 200 {
					w.WriteHeader(status)
					w.Write([]byte(`{"error":{"message":"rejected"}}`))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, b := range []byte(frame) {
					if _, err := w.Write([]byte{b}); err != nil {
						t.Fatal(err)
					}
				}
			}))
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.4","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if calls != 1 || w.Code != status {
				t.Fatalf("calls=%d, status=%d, %s", calls, w.Code, w.Body.String())
			}
			if status == 200 && (!strings.Contains(w.Body.String(), "answer") || strings.Count(w.Body.String(), "[DONE]") != 1) {
				t.Fatal(w.Body.String())
			}
		})
	}
}
func BenchmarkConvertChatToResponses(b *testing.B) {
	raw := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true,"tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`)
	b.ReportAllocs()
	for b.Loop() {
		_, out, e := Prepare(context.Background(), Options{Provider: "volceapi", Model: "gpt-5.4", Source: Chat, Target: Responses, Stream: true}, raw)
		if e != nil || !json.Valid(out) {
			b.Fatal(e)
		}
	}
}
func TestCustomToolStreamUnwrapsInput(t *testing.T) {
	c, _, err := Prepare(t.Context(), Options{Provider: "xai", Model: "grok-4.7", Source: Responses, Target: Chat, Stream: true, TranslateOnly: true}, []byte(`{"model":"grok-4.7","input":"hi","tools":[{"type":"custom","name":"edit"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	frames := []string{`{"id":"chatcmpl-tool","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_edit","function":{}}]},"finish_reason":null}]}`, `{"id":"chatcmpl-tool","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"edit","arguments":"{\"input\":\"patch\"}"}}]},"finish_reason":null}]}`, `{"id":"chatcmpl-tool","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`}
	var result strings.Builder
	for i, f := range frames {
		raw := []byte("data: " + f + "\n\n")
		if i == len(frames)-1 {
			raw = append(raw, []byte("data: [DONE]\n\n")...)
		}
		out, e := c.Event(t.Context(), raw, i == len(frames)-1)
		if e != nil {
			t.Fatal(e)
		}
		result.Write(out)
	}
	s := result.String()
	if strings.Contains(s, `"type":"function_call"`) || strings.Count(s, "event: response.completed") != 1 || !strings.Contains(s, `"input":"patch"`) || strings.Count(s, "event: response.output_item.added") != 1 {
		t.Fatal(s)
	}
}
