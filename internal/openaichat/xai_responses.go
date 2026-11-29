// Fixed 9router 39a793a: openai-responses -> openai -> DefaultExecutor("xai").
// Scope is single-choice text. Nothing here selects an endpoint or credential.
package openaichat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/codeasier/go-router/internal/chatwire"
)

type responseFields = map[string]json.RawMessage
type responseObject = map[string]any

func only(f responseFields, allowed ...string) bool {
	for k := range f {
		found := false
		for _, s := range allowed {
			if k == s {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
func textValue(v json.RawMessage) (string, bool) {
	var s string
	ok := len(v) > 0 && v[0] == '"' && json.Unmarshal(v, &s) == nil
	return s, ok
}
func inputItems(input json.RawMessage) ([]responseObject, bool) {
	if text, ok := textValue(input); ok {
		if text == "" {
			return nil, false
		} // pinned translator short circuits the empty string
		if trimNativeJS(text) == "" {
			text = "..."
		}
		return []responseObject{{"role": "user", "content": []responseObject{{"type": "text", "text": text}}}}, true
	}
	var items []json.RawMessage
	if len(input) == 0 || input[0] != '[' || json.Unmarshal(input, &items) != nil || len(items) > 256 {
		return nil, false
	}
	if len(items) == 0 {
		return inputItems(json.RawMessage(`"..."`))
	}
	result := make([]responseObject, 0, len(items))
	for _, item := range items {
		m, ok := requestFields(item)
		if !ok || !only(m, "type", "role", "content") {
			return nil, false
		}
		if v := m["type"]; v != nil {
			if s, ok := textValue(v); !ok || s != "message" {
				return nil, false
			}
		}
		role, ok := textValue(m["role"])
		if !ok || (role != "assistant" && role != "user" && role != "developer" && role != "system") {
			return nil, false
		}
		var content any
		if text, ok := textValue(m["content"]); ok {
			content = text
		} else {
			var parts []json.RawMessage
			if json.Unmarshal(m["content"], &parts) != nil || len(parts) == 0 || len(parts) > 256 {
				return nil, false
			}
			out := make([]responseObject, 0, len(parts))
			for _, part := range parts {
				p, ok := requestFields(part)
				t, okT := textValue(p["type"])
				txt, okS := textValue(p["text"])
				if !ok || !only(p, "type", "text") || !okT || !okS || (t != "input_text" && t != "output_text") {
					return nil, false
				}
				out = append(out, responseObject{"type": "text", "text": txt})
			}
			content = out
		}
		result = append(result, responseObject{"role": role, "content": content})
	}
	return result, true
}

// ParseXAIResponses accepts only the implemented request subset. In particular a
// caller cannot switch provider/endpoint, resume a stored response or mix tools.
func ParseXAIResponses(source []byte) (*ParsedRequest, error) {
	if len(source) > maxRequest || !utf8.Valid(source) || !schemaScalarEscapes(source) {
		return nil, ErrRequest
	}
	f, ok := requestFields(source)
	if !ok || !only(f, "model", "input", "instructions", "stream", "store", "max_output_tokens") {
		return nil, ErrRequest
	}
	model, ok := textValue(f["model"])
	if !ok || model == "" {
		return nil, ErrRequest
	}
	if v := f["store"]; v != nil && !bytes.Equal(v, []byte("false")) {
		return nil, ErrRequest
	}
	messages, ok := inputItems(f["input"])
	if !ok {
		return nil, ErrRequest
	}
	if inst := f["instructions"]; inst != nil {
		s, ok := textValue(inst)
		if !ok {
			return nil, ErrRequest
		}
		if s != "" {
			messages = append([]responseObject{{"role": "system", "content": s}}, messages...)
		}
	}
	out := responseObject{"model": model, "messages": messages}
	if stream := f["stream"]; stream != nil {
		out["stream"] = stream
	}
	if v := f["max_output_tokens"]; v != nil {
		var n int32
		if json.Unmarshal(v, &n) != nil || n < 1 {
			return nil, ErrRequest
		}
		out["max_tokens"] = n
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, ErrRequest
	}
	return ParseClientRequest(data)
}

type XAIResponsesRequest struct{ *Prepared }

// Unlike native Chat, the crossed-format result must project the original provider
// bytes, not the compatibility-buffered Chat response (double counting usage).
func PrepareXAIResponses(model string, p *ParsedRequest, accept []string) (*XAIResponsesRequest, error) {
	if strings.ContainsAny(model, "()") {
		return nil, ErrRequest
	} // thinking suffixes require a different request contract
	q, err := (&Adapter{endpoint: XAIChatBaseURL + "/chat/completions"}).prepareChat(model, p, accept, completeNativeChatFilter)
	if err != nil {
		return nil, err
	}
	return &XAIResponsesRequest{q}, nil
}

func (p *XAIResponsesRequest) DecodeMedia(ctx context.Context, resp *http.Response, emit func(string, []byte) error) (Observation, error) {
	now := time.Now()
	s := textStream{created: now.Unix(), fallbackID: now.UnixMilli(), budget: maxResponse}
	return p.Prepared.DecodeMedia(ctx, resp, func(media string, raw []byte) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if media == "application/json" {
			b, err := responseJSON(raw, s.created)
			if err != nil {
				return err
			}
			if emit != nil {
				return emit(media, b)
			}
			return nil
		}
		// Prepared validates the Chat envelope/framing; extract only its data,
		// not upstream comments, event names, headers or unrecognized fields.
		remain := len(raw)
		event, ok := chatwire.NextEvent(bufio.NewReaderSize(bytes.NewReader(raw), min(len(raw), chatwire.MaxEvent)), &remain)
		if !ok || !event.HasData || remain != 0 {
			return ErrInvalidResponse
		}
		sink := func(b []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if emit != nil {
				return emit(media, b)
			}
			return nil
		}
		return s.consume(event.Data, sink)
	})
}

func envelope(raw []byte, kind string) (responseFields, []json.RawMessage, error) {
	if !utf8.Valid(raw) || !schemaScalarEscapes(raw) {
		return nil, nil, ErrInvalidResponse
	}
	f, ok := requestFields(raw)
	obj, _ := textValue(f["object"])
	var choices []json.RawMessage
	if !ok || obj != kind || f["error"] != nil || json.Unmarshal(f["choices"], &choices) != nil || choices == nil || len(choices) > 1 {
		return nil, nil, ErrInvalidResponse
	}
	return f, choices, nil
}
func count(v json.RawMessage) (int64, bool) {
	var n int64
	ok := len(v) > 0 && v[0] >= '0' && v[0] <= '9' && json.Unmarshal(v, &n) == nil && n <= 1<<51
	return n, ok
}
func responseUsage(raw json.RawMessage) (responseObject, error) {
	if raw == nil || string(raw) == "null" {
		return nil, nil
	}
	u, ok := requestFields(raw)
	if !ok {
		return nil, ErrInvalidResponse
	}
	r := responseObject{}
	for _, p := range [][2]string{{"prompt_tokens", "input_tokens"}, {"completion_tokens", "output_tokens"}} {
		a, b := u[p[0]], u[p[1]]
		if a != nil && b != nil {
			return nil, ErrInvalidResponse
		}
		if a == nil {
			a = b
		}
		if a != nil {
			n, ok := count(a)
			if !ok {
				return nil, ErrInvalidResponse
			}
			r[p[1]] = n
		}
	}
	for _, p := range [][3]string{{"prompt_tokens_details", "input_tokens_details", "cached_tokens"}, {"completion_tokens_details", "output_tokens_details", "reasoning_tokens"}} {
		a, b := u[p[0]], u[p[1]]
		if a != nil && b != nil {
			return nil, ErrInvalidResponse
		}
		if a == nil {
			a = b
		}
		if a != nil && string(a) != "null" {
			d, ok := requestFields(a)
			if !ok {
				return nil, ErrInvalidResponse
			}
			if v := d[p[2]]; v != nil {
				n, ok := count(v)
				if !ok {
					return nil, ErrInvalidResponse
				}
				r[p[1]] = responseObject{p[2]: n}
			}
		}
	}
	return r, nil
}

// Known empty optional members do not turn an ordinary text reply into a
// tool/refusal reply. Never discard nonempty content for an unsupported type.
func plainTextExtras(f responseFields) bool {
	if v := f["tool_calls"]; v != nil && string(v) != "null" {
		var calls []json.RawMessage
		if json.Unmarshal(v, &calls) != nil || len(calls) != 0 {
			return false
		}
	}
	if v := f["refusal"]; v != nil && string(v) != "null" && string(v) != `""` {
		return false
	}
	return true
}

func responseJSON(raw []byte, now int64) ([]byte, error) {
	f, cs, err := envelope(raw, "chat.completion")
	if err != nil || len(cs) != 1 {
		return nil, ErrInvalidResponse
	}
	c, ok := requestFields(cs[0])
	if !ok {
		return nil, ErrInvalidResponse
	}
	m, ok := requestFields(c["message"])
	if !ok || !only(m, "role", "content", "reasoning", "reasoning_content", "refusal", "tool_calls") || !plainTextExtras(m) {
		return nil, ErrInvalidResponse
	}
	role, _ := textValue(m["role"])
	if role != "assistant" {
		return nil, ErrInvalidResponse
	}
	finish, _ := textValue(c["finish_reason"])
	if finish != "stop" && finish != "length" && finish != "content_filter" {
		return nil, ErrInvalidResponse
	}
	if finish == "stop" {
		finish = "completed"
	}
	text, ok := textValue(m["content"])
	if !ok && string(m["content"]) != "null" {
		return nil, ErrInvalidResponse
	}
	output := make([]responseObject, 0, 2)
	reason := ""
	for _, k := range []string{"reasoning_content", "reasoning"} {
		if v := m[k]; v != nil && string(v) != "null" {
			s, ok := textValue(v)
			if !ok {
				return nil, ErrInvalidResponse
			}
			if reason == "" {
				reason = s
			}
		}
	}
	if reason != "" {
		output = append(output, responseObject{"type": "reasoning", "summary": []responseObject{{"type": "summary_text", "text": reason}}})
	}
	if text != "" {
		output = append(output, responseObject{"type": "message", "role": "assistant", "content": []responseObject{{"type": "output_text", "text": text, "annotations": []any{}}}})
	}
	id, _ := textValue(f["id"])
	model, _ := textValue(f["model"])
	if model == "" {
		model = "unknown"
	}
	if ts, ok := count(f["created"]); ok && ts > 0 {
		now = ts
	}
	usage, err := responseUsage(f["usage"])
	if err != nil {
		return nil, err
	}
	in, _ := usage["input_tokens"].(int64)
	out, _ := usage["output_tokens"].(int64)
	b, err := json.Marshal(responseObject{"id": "resp_" + strings.TrimPrefix(id, "chatcmpl-"), "object": "response", "created_at": now, "model": model, "status": finish, "background": false, "error": nil, "output": output, "usage": responseObject{"input_tokens": in + nativeUsageBuffer, "output_tokens": out}})
	if err != nil || len(b) > maxResponse {
		return nil, ErrInvalidResponse
	}
	return b, nil
}
