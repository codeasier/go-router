package protocol

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

func (c *Converter) JSON(ctx context.Context, raw []byte, isSSE bool) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if isSSE {
		return c.aggregate(ctx, raw)
	}
	b, e := Decode(raw)
	if e != nil {
		return nil, e
	}
	if truth(b["error"]) {
		return nil, ErrShape
	}
	o := c.convertJSON(b, c.options.Target, c.options.Source)
	return encode(o), nil
}
func (c *Converter) convertJSON(b object, from, to string) object {
	if from == to {
		return b
	}
	switch from {
	case Responses:
		b = responsesJSONToChat(b)
	case Messages:
		b = messagesJSONToChat(b)
	}
	if to == Messages {
		return chatJSONToMessages(b)
	}
	if to == Responses {
		// This is the reference's nonstreaming branch, not the streaming pivot.
		if from == Messages {
			return b
		}
		return c.chatJSONToResponses(b)
	}
	return b
}
func responsesJSONToChat(b object) object {
	if b["choices"] != nil {
		return b
	}
	txt := text(b["output_text"])
	reason := []string{}
	calls := []any{}
	for _, v := range list(b["output"]) {
		i := obj(v)
		switch i["type"] {
		case "reasoning":
			s := joinParts(i["summary"], "\n", "text")
			if s == "" {
				s = joinParts(i["content"], "\n", "text")
			}
			if s != "" {
				reason = append(reason, s)
			}
		case "function_call", "custom_tool_call":
			args := i["arguments"]
			if i["type"] == "custom_tool_call" {
				if s, ok := i["input"].(string); ok {
					args = stringify(object{"input": s})
				} else {
					args = stringify(first(i["input"], object{}))
				}
			} else if _, ok := args.(string); !ok {
				args = stringify(first(args, object{}))
			}
			cid := first(i["call_id"], i["id"])
			if cid == nil {
				cid = id("call_")
			}
			calls = append(calls, object{"id": cid, "type": "function", "function": object{"name": text(i["name"]), "arguments": args}})
		default:
			if i["type"] == "message" || i["type"] == "output_text" || i["role"] == "assistant" {
				if s := text(i["text"]); s != "" {
					txt += s
				} else {
					txt += joinParts(i["content"], "", "text")
				}
			}
		}
	}
	m := object{"role": "assistant", "content": txt}
	if len(calls) > 0 {
		m["tool_calls"] = calls
		if txt == "" {
			m["content"] = nil
		}
	}
	if len(reason) > 0 {
		m["reasoning_content"] = strings.Join(reason, "\n")
	}
	finish := "stop"
	if len(calls) > 0 {
		finish = "tool_calls"
	}
	if b["status"] == "incomplete" {
		finish = "length"
	}
	u := obj(b["usage"])
	in := number(first(u["input_tokens"], u["prompt_tokens"]))
	out := number(first(u["output_tokens"], u["completion_tokens"]))
	total := number(u["total_tokens"])
	if u["total_tokens"] == nil {
		total = in + out
	}
	return object{"id": strings.Replace(text(first(b["id"], id("chatcmpl-"))), "resp_", "chatcmpl-", 1), "object": "chat.completion", "created": first(b["created_at"], b["created"], time.Now().Unix()), "model": first(b["model"], "unknown"), "choices": []any{object{"index": 0, "message": m, "finish_reason": finish}}, "usage": object{"prompt_tokens": in, "completion_tokens": out, "total_tokens": total}}
}
func messagesJSONToChat(b object) object {
	if b["choices"] != nil {
		return b
	}
	txt, reason := "", ""
	calls := []any{}
	for _, v := range list(b["content"]) {
		p := obj(v)
		switch p["type"] {
		case "text":
			txt += text(p["text"])
		case "thinking":
			reason += text(p["thinking"])
		case "tool_use":
			calls = append(calls, object{"id": p["id"], "type": "function", "function": object{"name": p["name"], "arguments": stringify(first(p["input"], object{}))}})
		}
	}
	m := object{"role": "assistant"}
	if txt != "" {
		m["content"] = txt
	}
	if reason != "" {
		m["reasoning_content"] = reason
	}
	if len(calls) > 0 {
		m["tool_calls"] = calls
	} else if txt == "" {
		m["content"] = ""
	}
	finish := text(first(b["stop_reason"], "stop"))
	if finish == "end_turn" {
		finish = "stop"
	}
	if finish == "tool_use" {
		finish = "tool_calls"
	}
	o := object{"id": "chatcmpl-" + text(first(b["id"], id(""))), "object": "chat.completion", "created": time.Now().Unix(), "model": first(b["model"], "claude"), "choices": []any{object{"index": 0, "message": m, "finish_reason": finish}}}
	if u := obj(b["usage"]); u != nil {
		in, out := number(u["input_tokens"]), number(u["output_tokens"])
		o["usage"] = object{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out}
	}
	return o
}
func chatJSONToMessages(b object) object {
	choices := list(b["choices"])
	if len(choices) == 0 {
		return b
	}
	choice := obj(choices[0])
	m := obj(choice["message"])
	parts := []any{}
	if s := text(first(m["reasoning_content"], obj(m["provider_specific_fields"])["reasoning_content"], m["reasoning"])); s != "" {
		parts = append(parts, object{"type": "thinking", "thinking": s})
	}
	if s := text(m["content"]); s != "" {
		parts = append(parts, object{"type": "text", "text": s})
	}
	for _, v := range list(m["tool_calls"]) {
		t := obj(v)
		fn := obj(t["function"])
		args := fn["arguments"]
		if s, ok := args.(string); ok {
			var in any
			if json.Unmarshal([]byte(s), &in) == nil {
				args = in
			} else {
				args = object{}
			}
		}
		if args == nil {
			args = object{}
		}
		parts = append(parts, object{"type": "tool_use", "id": first(t["id"], id("toolu_")), "name": text(first(fn["name"], t["name"])), "input": args})
	}
	if len(parts) == 0 {
		parts = append(parts, object{"type": "text", "text": ""})
	}
	u := obj(b["usage"])
	return object{"id": strings.TrimPrefix(text(first(b["id"], id("msg_"))), "chatcmpl-"), "type": "message", "role": "assistant", "model": first(b["model"], "unknown"), "content": parts, "stop_reason": claudeFinish(text(choice["finish_reason"])), "stop_sequence": nil, "usage": object{"input_tokens": number(first(u["prompt_tokens"], u["input_tokens"])), "output_tokens": number(first(u["completion_tokens"], u["output_tokens"]))}}
}
func claudeFinish(s string) string {
	switch s {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "end_turn"
	default:
		return "end_turn"
	}
}
func (c *Converter) chatJSONToResponses(b object) object {
	choices := list(b["choices"])
	if len(choices) == 0 {
		return b
	}
	choice := obj(choices[0])
	m := obj(choice["message"])
	out := []any{}
	if s := text(first(m["reasoning_content"], m["reasoning"])); s != "" {
		out = append(out, object{"type": "reasoning", "summary": []any{object{"type": "summary_text", "text": s}}})
	}
	if s := text(m["content"]); s != "" {
		out = append(out, object{"type": "message", "role": "assistant", "content": []any{object{"type": "output_text", "text": s, "annotations": []any{}}}})
	}
	for _, v := range list(m["tool_calls"]) {
		t := obj(v)
		fn := obj(t["function"])
		name := text(fn["name"])
		prefix, kind := "fc_", "function_call"
		if c.custom[name] {
			prefix, kind = "ctc_", "custom_tool_call"
		}
		i := object{"type": kind, "id": prefix + text(t["id"]), "call_id": text(t["id"]), "name": name}
		args := fn["arguments"]
		if _, ok := args.(string); !ok {
			args = stringify(first(args, object{}))
		}
		if kind == "custom_tool_call" {
			var a object
			if json.Unmarshal([]byte(text(args)), &a) == nil && a["input"] != nil {
				args = a["input"]
			}
			i["input"] = args
		} else {
			i["arguments"] = args
		}
		out = append(out, i)
	}
	u := obj(b["usage"])
	finish := text(first(choice["finish_reason"], "completed"))
	if finish == "stop" || finish == "tool_calls" {
		finish = "completed"
	}
	return object{"id": strings.Replace("resp_"+text(b["id"]), "resp_chatcmpl-", "resp_", 1), "object": "response", "created_at": first(b["created"], time.Now().Unix()), "model": first(b["model"], "unknown"), "status": finish, "background": false, "error": nil, "output": out, "usage": object{"input_tokens": number(first(u["prompt_tokens"], u["input_tokens"])), "output_tokens": number(first(u["completion_tokens"], u["output_tokens"])), "total_tokens": number(first(u["total_tokens"], number(u["prompt_tokens"])+number(u["completion_tokens"])))}}
}
