package openaichat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Admit text deltas or one declared ordinary function call, never mixed lanes. Retain bounded text to reproduce the reference
// item.done and response.completed snapshots; a truncated stream never gets a
// success terminal, even if we already relayed text.
type textStream struct {
	declared           string
	call               *functionStream
	fallbackID         int64
	created            int64
	seq, budget        int
	id                 string
	started, stopped   bool
	discardedReasoning bool
	text               strings.Builder
	usage              responseObject
}

func (s *textStream) send(kind string, payload responseObject, sink func([]byte) error) error {
	s.seq++
	payload["type"] = kind
	payload["sequence_number"] = s.seq
	b, e := json.Marshal(payload)
	if e != nil {
		return e
	}
	n := len("event: \ndata: \n\n") + len(kind) + len(b)
	if n > s.budget {
		return ErrInvalidResponse
	}
	s.budget -= n
	frame := make([]byte, 0, n)
	frame = append(frame, "event: "...)
	frame = append(frame, kind...)
	frame = append(frame, "\ndata: "...)
	frame = append(frame, b...)
	frame = append(frame, '\n', '\n')
	return sink(frame)
}
func (s *textStream) part(text string) responseObject {
	return responseObject{"type": "output_text", "annotations": []any{}, "logprobs": []any{}, "text": text}
}
func (s *textStream) item(empty bool) responseObject {
	parts := []responseObject{}
	if !empty {
		parts = append(parts, s.part(s.text.String()))
	}
	return responseObject{"id": "msg_" + s.id + "_0", "type": "message", "content": parts, "role": "assistant"}
}
func (s *textStream) snapshot(status string) responseObject {
	return responseObject{"id": s.id, "object": "response", "created_at": s.created, "status": status}
}
func (s *textStream) consume(raw []byte, sink func([]byte) error) error {
	if bytes.Equal(raw, []byte("[DONE]")) {
		if !s.stopped {
			return ErrIncompleteSSE
		}
		r := s.snapshot("completed")
		r["background"] = false
		r["error"] = nil
		r["output"] = []any{}
		if s.text.Len() > 0 {
			r["output"] = []any{s.item(false)}
		}
		if s.call != nil {
			r["output"] = []any{functionItem(s.call.id, s.call.name, s.call.finalArgs())}
		}
		if s.usage != nil {
			r["usage"] = s.usage
		}
		return s.send("response.completed", responseObject{"response": r}, sink)
	}
	f, cs, err := envelope(raw, "chat.completion.chunk")
	if err != nil {
		return err
	}
	if u, err := responseUsage(f["usage"]); err != nil {
		return err
	} else if a, ok := u["input_tokens"].(int64); ok {
		if b, ok := u["output_tokens"].(int64); ok && a+b > 0 {
			u["total_tokens"] = a + b
			s.usage = u
		}
	}
	if len(cs) == 0 {
		if !s.stopped {
			return ErrIncompleteSSE
		}
		return nil
	}
	if s.stopped {
		return ErrIncompleteSSE
	}
	c, ok := requestFields(cs[0])
	if !ok {
		return ErrInvalidResponse
	}
	if idx := c["index"]; idx != nil && string(idx) != "0" {
		return ErrInvalidResponse
	}
	d, ok := requestFields(c["delta"])
	if !ok || !only(d, "role", "content", "refusal", "tool_calls", "reasoning_content", "reasoning") || !noRefusal(d) {
		return ErrInvalidResponse
	}
	if v := d["reasoning"]; nonNullResponseDelta(v) && string(v) != `""` {
		return ErrInvalidResponse
	}
	discardReasoning := false
	if v := d["reasoning_content"]; nonNullResponseDelta(v) && string(v) != `""` {
		// The bounded, validated JSON permits checking the type without
		// decoding, storing, or returning the opaque upstream text.
		// Keep the existing function-call lane's admission unchanged.
		if v[0] != '"' || s.declared != "" {
			return ErrInvalidResponse
		}
		discardReasoning = true
	}
	if v := d["role"]; v != nil && (s.declared == "" || nonNullResponseDelta(v)) {
		if role, ok := textValue(v); !ok || role != "assistant" {
			return ErrInvalidResponse
		}
	}
	content := ""
	if v := d["content"]; v != nil && string(v) != "null" {
		var ok bool
		content, ok = textValue(v)
		if !ok || strings.Contains(content, "<think>") || strings.Contains(content, "</think>") {
			return ErrInvalidResponse
		}
	}
	call, ok := singleResponseCall(d["tool_calls"])
	if !ok || (call != nil && (s.declared == "" || s.text.Len() > 0)) || ((s.call != nil || call != nil) && content != "") {
		return ErrInvalidResponse
	}
	finish := ""
	if v := c["finish_reason"]; v != nil && string(v) != "null" {
		finish, ok = textValue(v)
		if !ok || (finish != "stop" && finish != "length" && finish != "content_filter" && finish != "tool_calls") {
			return ErrInvalidResponse
		}
	}
	if finish != "" && (finish == "tool_calls") != (s.call != nil || call != nil) {
		return ErrInvalidResponse
	}
	if discardReasoning {
		s.discardedReasoning = true
		if content == "" && finish == "" {
			return nil // Do not start a client stream for opaque data alone.
		}
	}
	if finish != "" && s.discardedReasoning && s.text.Len() == 0 && content == "" {
		return ErrIncompleteSSE
	}
	if !s.started {
		id, _ := textValue(f["id"])
		if id == "" {
			id = fmt.Sprint(s.fallbackID)
		}
		s.id = "resp_" + id
		s.started = true
		r := s.snapshot("in_progress")
		r["background"] = false
		r["error"] = nil
		r["output"] = []any{}
		if err := s.send("response.created", responseObject{"response": r}, sink); err != nil {
			return err
		}
		if err := s.send("response.in_progress", responseObject{"response": s.snapshot("in_progress")}, sink); err != nil {
			return err
		}
	}
	mid := "msg_" + s.id + "_0"
	offset := func() responseObject { return responseObject{"item_id": mid, "output_index": 0, "content_index": 0} }
	if content != "" {
		if s.text.Len()+len(content) > maxResponse/4 {
			return ErrInvalidResponse
		}
		if s.text.Len() == 0 {
			if err := s.send("response.output_item.added", responseObject{"output_index": 0, "item": s.item(true)}, sink); err != nil {
				return err
			}
			p := offset()
			p["part"] = s.part("")
			if err := s.send("response.content_part.added", p, sink); err != nil {
				return err
			}
		}
		s.text.WriteString(content)
		p := offset()
		p["delta"] = content
		p["logprobs"] = []any{}
		if err := s.send("response.output_text.delta", p, sink); err != nil {
			return err
		}
	}
	if call != nil {
		if err := s.functionDelta(call, sink); err != nil {
			return err
		}
	}
	if finish != "" {
		if s.call != nil {
			if err := s.closeFunction(sink); err != nil {
				return err
			}
		}
		s.stopped = true
		if s.text.Len() > 0 {
			p := offset()
			p["text"] = s.text.String()
			p["logprobs"] = []any{}
			if err := s.send("response.output_text.done", p, sink); err != nil {
				return err
			}
			p = offset()
			p["part"] = s.part(s.text.String())
			if err := s.send("response.content_part.done", p, sink); err != nil {
				return err
			}
			if err := s.send("response.output_item.done", responseObject{"output_index": 0, "item": s.item(false)}, sink); err != nil {
				return err
			}
		}
	}
	return nil
}
