package protocol

import (
	"context"
	"encoding/json"
	"strings"
)

type Options struct {
	Provider, Model, Source, Target, Thinking string
	DropSummary                               bool
	Stream                                    bool
	// TranslateOnly leaves executor rules to an existing native Go adapter.
	TranslateOnly bool
}
type Converter struct {
	options          Options
	custom           map[string]bool
	stream, incoming *streamState
	intent           thinking
}

func Prepare(ctx context.Context, options Options, raw []byte) (*Converter, []byte, error) {
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if !validFormat(options.Source) || !validFormat(options.Target) {
		return nil, nil, ErrShape
	}
	b, err := Decode(raw)
	if err != nil {
		return nil, nil, err
	}
	c := &Converter{options: options, custom: map[string]bool{}, intent: thinkingIntent(b)}
	if options.Model == "" {
		return nil, nil, ErrShape
	}
	repairTools(b, false)
	if options.Source != options.Target {
		switch options.Source {
		case Responses:
			b = c.responsesToChat(b)
		case Messages:
			b = c.messagesToChat(b)
		}
		if b == nil {
			return nil, nil, ErrShape
		}
		switch options.Target {
		case Responses:
			b = c.chatToResponses(b)
		case Messages:
			b = c.chatToMessages(b)
		}
	}
	if b == nil {
		return nil, nil, ErrShape
	}
	b["model"] = options.Model
	c.applyPolicy(b)
	if options.Target == Messages {
		c.prepareMessages(b)
	}
	out := encode(b)
	if len(out) > MaxBody {
		return nil, nil, ErrShape
	}
	return c, out, nil
}

func (c *Converter) responsesToChat(b object) object {
	input := b["input"]
	if input == nil {
		return b
	}
	items, ok := input.([]any)
	if s, isString := input.(string); isString {
		if strings.TrimSpace(s) == "" {
			s = "..."
		}
		items = []any{object{"type": "message", "role": "user", "content": []any{object{"type": "input_text", "text": s}}}}
	} else if !ok {
		return nil
	}
	if len(items) == 0 {
		items = []any{object{"type": "message", "role": "user", "content": []any{object{"type": "input_text", "text": "..."}}}}
	}
	msgs := []any{}
	if truth(b["instructions"]) {
		msgs = append(msgs, object{"role": "system", "content": b["instructions"]})
	}
	var assistant object
	reason, encrypted := "", ""
	additional := []any{}
	flush := func() {
		if assistant != nil {
			msgs = append(msgs, assistant)
			assistant = nil
		}
	}
	attach := func(m object) {
		if reason != "" {
			m["reasoning_content"] = reason
		}
		if encrypted != "" {
			m["encrypted_content"] = encrypted
		}
		reason, encrypted = "", ""
	}
	for _, v := range items {
		m := obj(v)
		kind := text(m["type"])
		if kind == "" && m["role"] != nil {
			kind = "message"
		}
		switch kind {
		case "message":
			flush()
			content := m["content"]
			if parts, ok := content.([]any); ok {
				out := []any{}
				for _, p := range parts {
					a := obj(p)
					switch text(a["type"]) {
					case "input_text", "output_text":
						out = append(out, object{"type": "text", "text": a["text"]})
					case "input_image":
						out = append(out, object{"type": "image_url", "image_url": object{"url": first(a["image_url"], a["file_id"], ""), "detail": first(a["detail"], "auto")}})
					default:
						out = append(out, p)
					}
				}
				content = out
			}
			n := object{"role": m["role"], "content": content}
			if m["role"] == "assistant" {
				attach(n)
			} else {
				reason, encrypted = "", ""
			}
			msgs = append(msgs, n)
		case "function_call", "custom_tool_call":
			if assistant == nil {
				assistant = object{"role": "assistant", "content": nil, "tool_calls": []any{}}
				attach(assistant)
			}
			name := text(m["name"])
			if strings.TrimSpace(name) == "" {
				continue
			}
			args := m["arguments"]
			if kind == "custom_tool_call" {
				c.custom[name] = true
				in := m["input"]
				if _, ok := in.(string); !ok {
					in = stringify(first(in, ""))
				}
				args = object{"input": in}
			}
			if _, ok := args.(string); !ok {
				if args == nil {
					args = object{}
				}
				args = stringify(args)
			}
			assistant["tool_calls"] = append(list(assistant["tool_calls"]), object{"id": m["call_id"], "type": "function", "function": object{"name": name, "arguments": args}})
		case "function_call_output", "custom_tool_call_output":
			flush()
			output := m["output"]
			if _, ok := output.(string); !ok {
				output = stringify(output)
			}
			msgs = append(msgs, object{"role": "tool", "tool_call_id": m["call_id"], "content": output})
		case "additional_tools":
			additional = append(additional, list(m["tools"])...)
		case "reasoning":
			s := joinParts(m["summary"], "\n", "text")
			if s == "" {
				s = joinParts(m["content"], "\n", "text")
			}
			if s != "" {
				if reason != "" {
					reason += "\n"
				}
				reason += s
			}
			if s = text(m["encrypted_content"]); s != "" {
				encrypted = s
			}
		}
	}
	flush()
	b["messages"] = msgs
	tools := append(list(b["tools"]), additional...)
	if len(tools) > 0 {
		out := []any{}
		for _, v := range tools {
			t := obj(v)
			if t["function"] != nil {
				out = append(out, t)
				continue
			}
			name := text(t["name"])
			if strings.TrimSpace(name) == "" {
				continue
			}
			fn := object{"name": name, "description": text(t["description"]), "parameters": schema(t["parameters"])}
			if v, ok := t["strict"]; ok {
				fn["strict"] = v
			}
			if t["type"] == "custom" {
				c.custom[name] = true
				fn["parameters"] = object{"type": "object", "properties": object{"input": object{"type": "string", "description": "Raw freeform input for this custom tool"}}, "required": []any{"input"}, "additionalProperties": false}
				h := joinParts([]any{object{"text": obj(t["format"])["syntax"]}, object{"text": obj(t["format"])["definition"]}}, "\n", "text")
				if h != "" {
					if text(fn["description"]) != "" {
						fn["description"] = text(fn["description"]) + "\n\n" + h
					} else {
						fn["description"] = h
					}
				}
			}
			out = append(out, object{"type": "function", "function": fn})
		}
		b["tools"] = out
	}
	if v, ok := b["max_output_tokens"]; ok {
		if b["max_tokens"] == nil {
			b["max_tokens"] = v
		}
	}
	if s := text(obj(b["reasoning"])["effort"]); s != "" {
		b["reasoning_effort"] = s
	}
	drop(b, "input", "instructions", "include", "prompt_cache_key", "store", "reasoning", "client_metadata", "max_output_tokens")
	return b
}
func schema(v any) any {
	if v == nil {
		return object{"type": "object", "properties": object{}}
	}
	if o := obj(v); o["type"] == "object" && o["properties"] == nil {
		o["properties"] = object{}
	}
	return v
}
func (c *Converter) chatToResponses(b object) object {
	if truth(b["input"]) {
		b["model"] = c.options.Model
		b["stream"] = c.options.Stream
		if b["max_output_tokens"] == nil {
			copyFields(b, b, "max_output_tokens")
			b["max_output_tokens"] = first(b["max_completion_tokens"], b["max_tokens"])
		}
		drop(b, "max_tokens", "max_completion_tokens")
		return b
	}
	o := object{"model": c.options.Model, "input": []any{}, "stream": c.options.Stream, "store": false, "instructions": ""}
	items := []any{}
	found := false
	for i, v := range list(b["messages"]) {
		m := obj(v)
		role := text(m["role"])
		switch role {
		case "system", "developer":
			if !found {
				o["instructions"] = joinParts(m["content"], "\n", "text", "content")
				found = true
			}
			continue
		case "assistant", "user":
			if role == "assistant" {
				reason := text(first(m["reasoning_content"], m["reasoning"]))
				encrypted := text(first(m["encrypted_content"], m["reasoning_encrypted_content"], obj(m["reasoning"])["encrypted_content"]))
				if reason != "" || encrypted != "" {
					r := object{"type": "reasoning"}
					if reason != "" {
						r["summary"] = []any{object{"type": "summary_text", "text": reason}}
					}
					if encrypted != "" {
						r["encrypted_content"] = encrypted
					}
					items = append(items, r)
				}
			}
			kind := "input_text"
			if role == "assistant" {
				kind = "output_text"
			}
			parts := []any{}
			if s, ok := m["content"].(string); ok {
				if s != "" {
					parts = append(parts, object{"type": kind, "text": s})
				}
			} else {
				for _, v := range list(m["content"]) {
					p := obj(v)
					switch p["type"] {
					case "text":
						if text(p["text"]) != "" {
							parts = append(parts, object{"type": kind, "text": p["text"]})
						}
					case "image_url":
						url := p["image_url"]
						detail := any("auto")
						if a := obj(url); a != nil {
							url = a["url"]
							detail = first(a["detail"], "auto")
						}
						parts = append(parts, object{"type": "input_image", "image_url": url, "detail": detail})
					case "input_image":
						parts = append(parts, p)
					default:
						s := first(p["text"], p["content"])
						if s == nil {
							s = stringify(p)
						}
						if _, ok := s.(string); !ok {
							s = stringify(s)
						}
						parts = append(parts, object{"type": kind, "text": s})
					}
				}
			}
			if len(parts) > 0 {
				items = append(items, object{"type": "message", "role": role, "content": parts})
			}
		case "tool":
			output := m["content"]
			if output == nil {
				output = ""
			}
			if _, ok := output.(string); !ok {
				output = stringify(output)
			}
			items = append(items, object{"type": "function_call_output", "call_id": callID(m["tool_call_id"], i, 0, ""), "output": output})
		}
		if role == "assistant" {
			for j, v := range list(m["tool_calls"]) {
				t := obj(v)
				fn := obj(t["function"])
				name := strings.TrimSpace(text(fn["name"]))
				if name == "" {
					continue
				}
				args := fn["arguments"]
				if s, ok := args.(string); ok {
					if !json.Valid([]byte(s)) {
						args = "{}"
					}
				} else {
					if args == nil {
						args = object{}
					}
					args = stringify(args)
				}
				items = append(items, object{"type": "function_call", "call_id": callID(t["id"], i, j, name), "name": name, "arguments": args})
			}
		}
	}
	o["input"] = items
	if tools, ok := b["tools"].([]any); ok {
		out := []any{}
		for _, v := range tools {
			t := obj(v)
			if t["type"] != "function" {
				out = append(out, t)
				continue
			}
			fn := obj(t["function"])
			name := strings.TrimSpace(text(fn["name"]))
			if name == "" {
				continue
			}
			n := object{"type": "function", "name": name, "description": text(fn["description"]), "parameters": schema(fn["parameters"])}
			copyFields(n, fn, "strict")
			out = append(out, n)
		}
		o["tools"] = out
	}
	copyFields(o, b, "temperature", "top_p", "parallel_tool_calls", "reasoning", "service_tier", "prompt_cache_key")
	if v := first(b["max_output_tokens"], b["max_completion_tokens"], b["max_tokens"]); v != nil {
		o["max_output_tokens"] = v
	}
	if v, ok := b["reasoning_effort"]; ok {
		o["reasoning"] = object{"effort": v, "summary": "auto"}
	}
	return o
}
