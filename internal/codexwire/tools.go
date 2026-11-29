package codexwire

import (
	"unicode/utf8"
)

// Outside a JSON schema keyword, the spelling "pattern" is a user field name.
func cleanSchema(v any) {
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			cleanSchema(item)
		}
	case map[string]any:
		for k, item := range x {
			if k == "properties" && object(item) != nil {
				for _, s := range object(item) {
					cleanSchema(s)
				}
				continue
			}
			if k == "pattern" && propertyEscape(text(item)) {
				delete(x, k)
			} else {
				cleanSchema(item)
			}
		}
	}
}
func propertyEscape(s string) bool {
	runs := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			runs++
			continue
		}
		if (s[i] == 'p' || s[i] == 'P') && runs%2 == 1 && i+1 < len(s) && s[i+1] == '{' {
			return true
		}
		runs = 0
	}
	return false
}

// Bound names by UTF-16 code units; do not emit half of a surrogate.
func trimName(s string) string {
	n := 0
	for i, r := range s {
		k := 1
		if r > 0xffff {
			k = 2
		}
		if n+k > 128 {
			return s[:i]
		}
		n += k
	}
	return s
}
func normalizeTool(t obj, names map[string]bool) obj {
	typ := text(t["type"])
	switch typ {
	case "namespace":
		for _, s := range arr(t["tools"]) {
			m := object(s)
			n := trimName(trimReferenceSpace(text(m["name"])))
			if n != "" {
				names[n] = true
			}
			cleanSchema(m["parameters"])
		}
		return t
	case "custom":
		return t
	case "function":
		fn := object(t["function"])
		raw, ok := t["name"].(string)
		if !ok {
			raw = text(fn["name"])
		}
		n := trimReferenceSpace(raw)
		if n == "" || !utf8.ValidString(n) {
			return nil
		}
		desc, ok := t["description"].(string)
		if !ok {
			desc = text(fn["description"])
		}
		p := object(t["parameters"])
		if p == nil {
			p = object(fn["parameters"])
		}
		if p == nil {
			p = obj{"type": "object", "properties": obj{}}
		}
		cleanSchema(p)
		out := obj{"type": "function", "name": trimName(n), "parameters": p}
		if desc != "" {
			out["description"] = desc
		}
		if strict, ok := t["strict"].(bool); ok {
			out["strict"] = strict
		} else if strict, ok := fn["strict"].(bool); ok {
			out["strict"] = strict
		}
		names[n] = true
		return out
	default:
		if !oneOf(typ, "image_generation", "web_search", "web_search_preview", "file_search", "computer", "computer_use_preview", "code_interpreter", "mcp", "local_shell", "tool_search") || t["function"] != nil {
			return nil
		}
		if _, ok := t["name"].(string); ok {
			return nil
		}
		return t
	}
}
