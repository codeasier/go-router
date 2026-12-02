package codexwire

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

func translateChat(body obj, raw []byte) (obj, error) {
	messages := arr(body["messages"])
	if body["messages"] != nil && messages == nil {
		return nil, ErrShape
	}
	// The body was already validated, including duplicate keys and number
	// tokens. Use raw fragments where translation embeds JSON inside a string.
	// Marshaling a decoded map there would reorder its members.
	rawMessages := rawArray(rawObject(raw)["messages"])
	// Repair tool IDs before comparing a call to the next message's result.
	for i, message := range messages {
		m := object(message)
		switch text(m["role"]) {
		case "assistant":
			for j, tool := range arr(m["tool_calls"]) {
				if call := object(tool); call != nil {
					call["id"] = chatCallID(text(call["id"]), i, j, text(object(call["function"])["name"]))
				}
			}
		case "tool":
			m["tool_call_id"] = chatCallID(text(m["tool_call_id"]), i, 0, "")
		}
	}

	input := []any{}
	out := obj{"instructions": ""}
	hasInstructions := false
	for i, message := range messages {
		m := object(message)
		src := rawObject(rawAt(rawMessages, i))
		role := text(m["role"])
		switch role {
		case "system", "developer":
			if !hasInstructions {
				ins, ok := m["content"].(string)
				if !ok {
					ins = joinText(arr(m["content"]), "text", "content")
				}
				out["instructions"], hasInstructions = ins, true
			}
		case "user", "assistant":
			if role == "assistant" {
				if reasoning := chatReasoning(m); reasoning != nil {
					input = append(input, reasoning)
				}
			}
			if content := chatContent(m["content"], src["content"], role); len(content) != 0 {
				input = append(input, obj{"type": "message", "role": role, "content": content})
			}
			if role == "assistant" {
				var ids []string
				rawCalls := rawArray(src["tool_calls"])
				for j, tool := range arr(m["tool_calls"]) {
					tc := object(tool)
					fn := object(tc["function"])
					name := trimReferenceSpace(text(fn["name"]))
					if name == "" {
						continue
					}
					id := text(tc["id"])
					ids = append(ids, id)
					args := rawObject(rawObject(rawAt(rawCalls, j))["function"])["arguments"]
					input = append(input, obj{
						"type": "function_call", "call_id": cutUTF16(id, 64),
						"name": trimName(name), "arguments": chatArguments(fn["arguments"], args),
					})
				}
				// Match the upstream pre-translation repair: fill a missing
				// result only when another turn interrupts the tool calls.
				if i+1 < len(messages) && !hasChatToolResult(object(messages[i+1]), ids) {
					for _, id := range ids {
						input = append(input, callOutput(id, ""))
					}
				}
			}
		case "tool":
			input = append(input, callOutput(text(m["tool_call_id"]), chatOutput(m["content"], src["content"])))
		}
	}
	out["input"] = input

	if tools := arr(body["tools"]); tools != nil {
		translated := []any{}
		for _, tool := range tools {
			t := object(tool)
			if text(t["type"]) != "function" {
				translated = append(translated, tool)
				continue
			}
			fn := object(t["function"])
			name := trimReferenceSpace(text(fn["name"]))
			if name == "" {
				continue
			}
			params := object(fn["parameters"])
			if params == nil {
				params = obj{"type": "object"}
			}
			if text(params["type"]) == "object" && !truthy(params["properties"]) {
				params["properties"] = obj{}
			}
			translated = append(translated, obj{
				"type": "function", "name": trimName(name), "description": fn["description"],
				"parameters": params, "strict": fn["strict"],
			})
		}
		out["tools"] = translated
	}
	for _, key := range []string{"stream", "parallel_tool_calls", "reasoning", "service_tier", "prompt_cache_key"} {
		if v, ok := body[key]; ok {
			out[key] = v
		}
	}
	if effort, ok := body["reasoning_effort"]; ok {
		out["reasoning"] = obj{"effort": effort, "summary": "auto"}
	}
	return out, nil
}

func chatReasoning(m obj) obj {
	encrypted := firstString(m["encrypted_content"], m["reasoning_encrypted_content"], object(m["reasoning"])["encrypted_content"])
	summary := text(m["reasoning_content"])
	if trimReferenceSpace(summary) == "" {
		summary = text(m["reasoning"])
		if trimReferenceSpace(summary) == "" {
			summary = joinText(arr(m["reasoning_details"]), "text", "content")
		}
	}
	if encrypted == "" && summary == "" {
		return nil
	}
	item := obj{"type": "reasoning"}
	if summary != "" {
		item["summary"] = []any{obj{"type": "summary_text", "text": summary}}
	}
	if encrypted != "" {
		item["encrypted_content"] = encrypted
	}
	return item
}

func chatContent(content any, raw json.RawMessage, role string) []any {
	kind := "input_text"
	if role == "assistant" {
		kind = "output_text"
	}
	if s, ok := content.(string); ok && s != "" {
		return []any{obj{"type": kind, "text": s}}
	}
	var out []any
	parts := rawArray(raw)
	for i, part := range arr(content) {
		p := object(part)
		switch text(p["type"]) {
		case "text":
			if s := text(p["text"]); s != "" {
				out = append(out, obj{"type": kind, "text": s})
			}
		case "image_url":
			out = append(out, responsesImage(p))
		case "input_image":
			out = append(out, p)
		default:
			r := rawAt(parts, i)
			s := ""
			for _, key := range []string{"text", "content"} {
				if v := p[key]; truthy(v) {
					if v, ok := v.(string); ok {
						s = v
					} else {
						s = compactFragment(rawObject(r)[key])
					}
					break
				}
			}
			if s == "" {
				s = compactFragment(r)
			}
			out = append(out, obj{"type": kind, "text": s})
		}
	}
	return out
}

func chatCallID(id string, message, call int, name string) string {
	if id = toolIDChars(id); id != "" {
		return id
	}
	id = "call_msg" + strconv.Itoa(message) + "_tc" + strconv.Itoa(call)
	if name != "" {
		id += "_" + toolIDChars(name)
	}
	return id
}

func toolIDChars(s string) string {
	return strings.Map(func(r rune) rune {
		if '0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || r == '_' || r == '-' {
			return r
		}
		return -1
	}, s)
}

func hasChatToolResult(next obj, ids []string) bool {
	switch text(next["role"]) {
	case "tool":
		return oneOf(text(next["tool_call_id"]), ids...)
	case "user":
		for _, part := range arr(next["content"]) {
			p := object(part)
			if text(p["type"]) == "tool_result" && oneOf(text(p["tool_use_id"]), ids...) {
				return true
			}
		}
	}
	return false
}

func callOutput(id, output string) obj {
	return obj{"type": "function_call_output", "call_id": cutUTF16(id, 64), "output": output}
}

func chatArguments(v any, raw json.RawMessage) string {
	if v != nil {
		if s, ok := v.(string); ok {
			if json.Valid([]byte(s)) {
				return s
			}
		} else if s := compactFragment(raw); s != "" {
			return s
		}
	}
	return "{}"
}

func chatOutput(v any, raw json.RawMessage) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case []any:
		parts := rawArray(raw)
		var out strings.Builder
		for i, part := range v {
			if t, ok := object(part)["text"].(string); ok {
				out.WriteString(t)
			} else {
				out.WriteString(compactFragment(rawAt(parts, i)))
			}
		}
		return out.String()
	default:
		return compactFragment(raw)
	}
}

func rawObject(p []byte) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	_ = json.Unmarshal(p, &out)
	return out
}

func rawArray(p []byte) []json.RawMessage {
	var out []json.RawMessage
	_ = json.Unmarshal(p, &out)
	return out
}

func rawAt(parts []json.RawMessage, index int) json.RawMessage {
	if index < len(parts) {
		return parts[index]
	}
	return nil
}

func compactFragment(raw json.RawMessage) string {
	var out bytes.Buffer
	if json.Compact(&out, raw) != nil {
		return ""
	}
	return out.String()
}
