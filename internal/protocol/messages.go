package protocol

import (
	"encoding/json"
	"strings"
)

func (c *Converter) messagesToChat(b object) object {
	o := object{"model": c.options.Model, "messages": []any{}, "stream": c.options.Stream}
	msgs := []any{}
	copyFields(o, b, "temperature", "reasoning", "reasoning_effort")
	if truth(b["max_tokens"]) {
		o["max_tokens"] = adjustedMax(b, 64000)
	}
	if b["system"] != nil {
		if s := joinParts(b["system"], "\n", "text"); s != "" {
			msgs = append(msgs, object{"role": "system", "content": s})
		}
	}
	for _, v := range list(b["messages"]) {
		m := obj(v)
		role := "assistant"
		if m["role"] == "user" || m["role"] == "tool" {
			role = "user"
		}
		if m["role"] == "system" {
			s := joinParts(m["content"], "\n", "text")
			if strings.TrimSpace(s) != "" {
				msgs = append(msgs, object{"role": "user", "content": "<instructions>\n" + s + "\n</instructions>"})
			}
			continue
		}
		if s, ok := m["content"].(string); ok {
			msgs = append(msgs, object{"role": role, "content": s})
			continue
		}
		blocks := list(m["content"])
		if x := obj(m["content"]); x != nil {
			blocks = []any{x}
		}
		parts, calls, results := []any{}, []any{}, []any{}
		for _, v := range blocks {
			p := obj(v)
			switch p["type"] {
			case "text":
				parts = append(parts, object{"type": "text", "text": p["text"]})
			case "image":
				if s := obj(p["source"]); s["type"] == "base64" {
					parts = append(parts, object{"type": "image_url", "image_url": object{"url": "data:" + text(s["media_type"]) + ";base64," + text(s["data"])}})
				}
			case "tool_use":
				in := p["input"]
				if !truth(in) {
					in = object{}
				}
				calls = append(calls, object{"id": p["id"], "type": "function", "function": object{"name": p["name"], "arguments": stringify(in)}})
			case "tool_result":
				content := p["content"]
				images := []any{}
				if a, ok := content.([]any); ok {
					txt := []string{}
					for _, v := range a {
						block := obj(v)
						if block["type"] == "text" {
							txt = append(txt, text(block["text"]))
						}
						s := obj(block["source"])
						if block["type"] == "image" && s["type"] == "base64" {
							images = append(images, object{"type": "image_url", "image_url": object{"url": "data:" + text(s["media_type"]) + ";base64," + text(s["data"])}})
						}
					}
					content = strings.Join(txt, "\n")
					if content == "" && len(images) == 0 {
						content = stringify(a)
					}
				} else if _, ok := content.(string); !ok {
					if truth(content) {
						content = stringify(content)
					} else {
						content = ""
					}
				}
				results = append(results, object{"role": "tool", "tool_call_id": p["tool_use_id"], "content": content})
				if len(images) > 0 {
					parts = append(parts, object{"type": "text", "text": "[Image from tool result " + text(p["tool_use_id"]) + "]"})
					parts = append(parts, images...)
				}
			}
		}
		if len(results) > 0 {
			msgs = append(msgs, results...)
			if len(parts) > 0 {
				msgs = append(msgs, object{"role": "user", "content": collapse(parts)})
			}
		} else if len(calls) > 0 {
			n := object{"role": "assistant", "tool_calls": calls}
			if len(parts) > 0 {
				n["content"] = collapse(parts)
			}
			msgs = append(msgs, n)
		} else if len(parts) > 0 {
			msgs = append(msgs, object{"role": role, "content": collapse(parts)})
		} else if len(blocks) == 0 {
			msgs = append(msgs, object{"role": role, "content": ""})
		}
	}
	o["messages"] = msgs
	if tools, ok := b["tools"].([]any); ok {
		out := []any{}
		for _, v := range tools {
			t := obj(v)
			params := t["input_schema"]
			if params == nil {
				params = object{"type": "object", "properties": object{}}
			}
			out = append(out, object{"type": "function", "function": object{"name": t["name"], "description": text(t["description"]), "parameters": params}})
		}
		o["tools"] = out
	}
	if v := b["tool_choice"]; v != nil {
		if _, ok := v.(string); ok {
			o["tool_choice"] = v
		} else {
			t := obj(v)
			switch t["type"] {
			case "any":
				o["tool_choice"] = "required"
			case "tool":
				o["tool_choice"] = object{"type": "function", "function": object{"name": t["name"]}}
			default:
				o["tool_choice"] = "auto"
			}
		}
	}
	if _, ok := o["reasoning_effort"]; !ok {
		if v := first(obj(b["output_config"])["effort"], obj(b["reasoning"])["effort"]); v != nil {
			o["reasoning_effort"] = v
		}
	}
	repairTools(o, true)
	return o
}
func collapse(parts []any) any {
	s := []string{}
	for _, v := range parts {
		p := obj(v)
		if p["type"] != "text" {
			return parts
		}
		s = append(s, text(p["text"]))
	}
	return strings.Join(s, "")
}
func (c *Converter) chatToMessages(b object) object {
	caps := modelCaps(c.options.Provider, c.options.Model)
	ceiling := int64(caps.MaxOutput)
	if ceiling <= 0 {
		ceiling = 64000
	}
	max := adjustedMax(b, ceiling)
	o := object{"model": c.options.Model, "max_tokens": max, "stream": c.options.Stream}
	copyFields(o, b, "temperature")
	systems := []string{}
	msgs := []any{}
	for _, v := range list(b["messages"]) {
		m := obj(v)
		role := text(m["role"])
		if role == "system" || role == "developer" {
			if s := joinParts(m["content"], "\n", "text"); s != "" {
				systems = append(systems, s)
			}
			continue
		}
		r := "assistant"
		if role == "user" || role == "tool" {
			r = "user"
		}
		parts := []any{}
		if role == "tool" {
			parts = append(parts, object{"type": "tool_result", "tool_use_id": m["tool_call_id"], "content": claudeContent(m["content"]), "is_error": m["is_error"] == true || m["status"] == "error"})
		} else {
			if s, ok := m["content"].(string); ok {
				if s != "" {
					parts = append(parts, object{"type": "text", "text": s})
				}
			} else {
				for _, v := range list(m["content"]) {
					p := obj(v)
					switch p["type"] {
					case "text":
						if truth(p["text"]) {
							parts = append(parts, object{"type": "text", "text": p["text"]})
						}
					case "image_url":
						if image := claudeImage(p["image_url"]); image != nil {
							parts = append(parts, image)
						}
					case "image":
						parts = append(parts, object{"type": "image", "source": p["source"]})
					case "tool_use":
						if role == "assistant" {
							parts = append(parts, p)
						}
					case "thinking":
						if role == "assistant" {
							delete(p, "cache_control")
							parts = append(parts, p)
						}
					case "tool_result":
						if role == "user" {
							p["is_error"] = p["is_error"] == true || p["status"] == "error"
							parts = append(parts, p)
						}
					case "file":
						data := text(obj(p["file"])["file_data"])
						if strings.HasPrefix(data, "data:application/pdf;base64,") {
							parts = append(parts, object{"type": "document", "source": object{"type": "base64", "media_type": "application/pdf", "data": strings.TrimPrefix(data, "data:application/pdf;base64,")}})
						}
					}
				}
			}
			if role == "assistant" {
				for _, v := range list(m["tool_calls"]) {
					t := obj(v)
					if t["type"] != "function" {
						continue
					}
					fn := obj(t["function"])
					in := fn["arguments"]
					if s, ok := in.(string); ok {
						var a any
						if json.Unmarshal([]byte(s), &a) == nil {
							in = a
						}
					}
					parts = append(parts, object{"type": "tool_use", "id": t["id"], "name": fn["name"], "input": in})
				}
			}
		}
		if len(parts) == 0 {
			continue
		}
		if len(msgs) > 0 && obj(msgs[len(msgs)-1])["role"] == r && !hasBlock(parts, "tool_result") && !hasBlock(list(obj(msgs[len(msgs)-1])["content"]), "tool_use") {
			prev := obj(msgs[len(msgs)-1])
			prev["content"] = append(list(prev["content"]), parts...)
		} else {
			msgs = append(msgs, object{"role": r, "content": parts})
		}
	}
	o["messages"] = msgs
	o["system"] = []any{object{"type": "text", "text": "You are Claude Code, Anthropic's official CLI for Claude."}}
	if len(systems) > 0 {
		o["system"] = append(list(o["system"]), object{"type": "text", "text": strings.Join(systems, "\n")})
	}
	obj(list(o["system"])[len(list(o["system"]))-1])["cache_control"] = object{"type": "ephemeral", "ttl": "1h"}
	if a, ok := b["tools"].([]any); ok {
		tools := []any{}
		for _, v := range a {
			t := obj(v)
			if kind := text(t["type"]); kind != "" && kind != "function" {
				tools = append(tools, t)
				continue
			}
			fn := obj(t["function"])
			if fn == nil {
				fn = t
			}
			params := first(fn["parameters"], fn["input_schema"])
			if params == nil {
				params = object{"type": "object", "properties": object{}, "required": []any{}}
			}
			tools = append(tools, object{"name": fn["name"], "description": text(fn["description"]), "input_schema": params})
		}
		if len(tools) > 0 {
			obj(tools[len(tools)-1])["cache_control"] = object{"type": "ephemeral", "ttl": "1h"}
		}
		o["tools"] = tools
	}
	if v := b["tool_choice"]; truth(v) {
		choice := object{"type": "auto"}
		if v == "required" {
			choice["type"] = "any"
		} else if t := obj(v); t != nil {
			if n := obj(t["function"])["name"]; truth(n) {
				choice = object{"type": "tool", "name": n}
			} else {
				switch t["type"] {
				case "auto", "any", "tool", "none":
					choice = t
				}
			}
		}
		o["tool_choice"] = choice
	}
	return o
}
func adjustedMax(b object, ceiling int64) int64 {
	n := number(b["max_tokens"])
	if n <= 0 {
		n = 64000
	}
	if len(list(b["tools"])) > 0 && n < 32000 {
		n = 32000
	}
	if budget := number(obj(b["thinking"])["budget_tokens"]); budget > 0 && n <= budget {
		n = budget + 1024
	}
	if n > ceiling {
		n = ceiling
	}
	return n
}
func (c *Converter) prepareMessages(b object) {
	drop(b, "context_management")
	ceiling := int64(modelCaps(c.options.Provider, c.options.Model).MaxOutput)
	if ceiling <= 0 {
		ceiling = 64000
	}
	if n := number(b["max_tokens"]); n > 0 {
		if n > ceiling {
			n = ceiling
		}
		t := obj(b["thinking"])
		if budget := number(t["budget_tokens"]); t["type"] == "enabled" && budget >= n {
			n = budget + 1024
			if n > ceiling {
				n = ceiling
			}
			if budget >= n {
				budget = n - 1024
				if budget < 1024 {
					budget = 1024
				}
				t["budget_tokens"] = budget
			}
		}
		b["max_tokens"] = n
	}
	for _, v := range list(b["system"]) {
		delete(obj(v), "cache_control")
	}
	a := list(b["system"])
	if len(a) > 0 {
		obj(a[len(a)-1])["cache_control"] = object{"type": "ephemeral", "ttl": "1h"}
	}
	a = list(b["tools"])
	for _, v := range a {
		delete(obj(v), "cache_control")
	}
	for i := len(a) - 1; i >= 0; i-- {
		t := obj(a[i])
		if t["defer_loading"] != true {
			t["cache_control"] = object{"type": "ephemeral", "ttl": "1h"}
			break
		}
	}
	for _, v := range list(b["messages"]) {
		for _, block := range list(obj(v)["content"]) {
			delete(obj(block), "cache_control")
		}
	}
	messages := list(b["messages"])
	for i := len(messages) - 1; i >= 0; i-- {
		m := obj(messages[i])
		if m["role"] != "assistant" {
			continue
		}
		blocks := list(m["content"])
		if len(blocks) == 0 {
			continue
		}
		for j := len(blocks) - 1; j >= 0; j-- {
			block := obj(blocks[j])
			if block["type"] != "thinking" && block["type"] != "redacted_thinking" {
				block["cache_control"] = object{"type": "ephemeral"}
				break
			}
		}
		break
	}
}
func hasBlock(a []any, typ string) bool {
	for _, v := range a {
		if obj(v)["type"] == typ {
			return true
		}
	}
	return false
}
func claudeImage(v any) object {
	url := text(v)
	if p := obj(v); p != nil {
		url = text(p["url"])
	}
	if strings.HasPrefix(url, "data:") {
		typ, data, ok := strings.Cut(strings.TrimPrefix(url, "data:"), ";base64,")
		if ok {
			return object{"type": "image", "source": object{"type": "base64", "media_type": typ, "data": data}}
		}
	}
	if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
		return object{"type": "image", "source": object{"type": "url", "url": url}}
	}
	return nil
}
func claudeContent(v any) any {
	a, ok := v.([]any)
	if !ok {
		return v
	}
	out := []any{}
	for _, v := range a {
		p := obj(v)
		switch p["type"] {
		case "text":
			if truth(p["text"]) {
				out = append(out, object{"type": "text", "text": p["text"]})
			}
		case "image_url":
			if image := claudeImage(p["image_url"]); image != nil {
				out = append(out, image)
			}
		case "image":
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return v
	}
	return out
}

func repairTools(b object, all bool) {
	msgs := list(b["messages"])
	if msgs == nil {
		return
	}
	for i := 0; i < len(msgs); i++ {
		m := obj(msgs[i])
		if m["role"] != "assistant" {
			continue
		}
		calls := list(m["tool_calls"])
		if len(calls) == 0 {
			continue
		}
		ids := []string{}
		for j, v := range calls {
			t := obj(v)
			name := text(obj(t["function"])["name"])
			s := callID(t["id"], i, j, name)
			t["id"] = s
			ids = append(ids, s)
		}
		seen := map[string]bool{}
		at := i + 1
		for at < len(msgs) && obj(msgs[at])["role"] == "tool" {
			seen[text(obj(msgs[at])["tool_call_id"])] = true
			at++
		}
		if !all && i+1 == len(msgs) {
			continue
		}
		missing := []any{}
		for _, id := range ids {
			if !seen[id] {
				s := ""
				if all {
					s = "[No response received]"
				}
				missing = append(missing, object{"role": "tool", "tool_call_id": id, "content": s})
			}
		}
		if len(missing) > 0 {
			tail := append([]any(nil), msgs[at:]...)
			msgs = append(msgs[:at], missing...)
			msgs = append(msgs, tail...)
			i = at + len(missing) - 1
		}
	}
	b["messages"] = msgs
}
