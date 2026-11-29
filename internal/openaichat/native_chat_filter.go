package openaichat

import (
	"bytes"
	"encoding/json"
	"strings"
)

// completeNativeChatFilter implements the remaining filterToOpenAIFormat
// transformations for xAI and Xiaomi's native Chat lane. Tool correlation and
// developer-role normalization already ran in prepareChat. Never execute tools.
func completeNativeChatFilter(fields map[string]json.RawMessage) error {
	var msgs []any
	if !decodeNative(fields["messages"], &msgs) || msgs == nil {
		return nil
	}
	cleaned := make([]any, 0, len(msgs))
	for _, entry := range msgs {
		m, ok := entry.(map[string]any)
		if !ok {
			return ErrRequest
		}
		// chatCore.stripContinuityFields: translator-private replay blobs must
		// never reach a native upstream. Only message-level members are stripped.
		delete(m, "encrypted_content")
		delete(m, "reasoning_encrypted_content")
		role, _ := m["role"].(string)
		if role == "tool" || (role == "assistant" && nativeTruthy(m["tool_calls"])) {
			cleaned = append(cleaned, m)
			continue
		}
		switch c := m["content"].(type) {
		case string:
			if trimNativeJS(c) == "" {
				continue
			}
		case []any:
			kept := make([]any, 0, len(c))
			meaningful := false
			for _, raw := range c {
				block, ok := raw.(map[string]any)
				if !ok {
					return ErrRequest
				}
				kind, _ := block["type"].(string)
				switch kind {
				case "text", "image_url", "image", "input_audio", "audio_url", "file", "tool_result":
					delete(block, "signature")
					delete(block, "cache_control")
					kept = append(kept, block)
					if kind != "text" {
						meaningful = true
					} else if v, ok := block["text"].(string); ok && trimNativeJS(v) != "" {
						meaningful = true
					}
				}
			}
			if !meaningful {
				continue
			}
			m["content"] = kept
		}
		cleaned = append(cleaned, m)
	}
	var err error
	if fields["messages"], err = json.Marshal(cleaned); err != nil {
		return ErrRequest
	}
	var tools []any
	if decodeNative(fields["tools"], &tools) && len(tools) > 0 {
		out := make([]any, 0, len(tools))
		for _, t := range tools {
			o, ok := t.(map[string]any)
			if !ok {
				return ErrRequest
			}
			if o["type"] == "function" && nativeTruthy(o["function"]) {
				out = append(out, t)
				continue
			}
			if nativeTruthy(o["name"]) && (nativeTruthy(o["input_schema"]) || nativeTruthy(o["description"])) {
				fn, err := nativeFunction(o, "input_schema")
				if err != nil {
					return err
				}
				out = append(out, fn)
				continue
			}
			if decl, ok := o["functionDeclarations"].([]any); ok {
				for _, d := range decl {
					v, ok := d.(map[string]any)
					if !ok {
						return ErrRequest
					}
					fn, err := nativeFunction(v, "parameters")
					if err != nil {
						return err
					}
					out = append(out, fn)
				}
				continue
			}
			out = append(out, t)
		}
		if fields["tools"], err = json.Marshal(out); err != nil {
			return ErrRequest
		}
	}
	var choice map[string]any
	if decodeNative(fields["tool_choice"], &choice) {
		switch choice["type"] {
		case "auto":
			fields["tool_choice"] = json.RawMessage(`"auto"`)
		case "any":
			fields["tool_choice"] = json.RawMessage(`"required"`)
		case "tool":
			if n, ok := choice["name"].(string); ok && n != "" {
				fields["tool_choice"], _ = json.Marshal(map[string]any{"type": "function", "function": map[string]any{"name": n}})
			}
		}
	}
	return nil
}

// UseNumber preserves numeric arguments and extension fields that do not fit
// exactly in a float64 when reading/redrawing the containing message or tool.
func decodeNative(b []byte, dst any) bool {
	if len(b) == 0 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode(dst) == nil
}
func nativeTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		n, _ := t.Float64()
		return n != 0
	default:
		return true
	}
}

// ECMAScript TrimString uses WhiteSpace plus LineTerminator (including BOM,
// excluding NEL, unlike Go's Unicode White_Space class).
func trimNativeJS(s string) string {
	return strings.Trim(s, "\u0009\u000a\u000b\u000c\u000d\u0020\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
}
func nativeFunction(m map[string]any, schemaKey string) (any, error) {
	f := map[string]any{}
	if name, ok := m["name"]; ok {
		f["name"] = name
	}
	description := ""
	if nativeTruthy(m["description"]) {
		var valid bool
		description, valid = m["description"].(string)
		if !valid {
			return nil, ErrRequest
		}
	}
	f["description"] = description
	if s := m[schemaKey]; nativeTruthy(s) {
		f["parameters"] = s
	} else {
		f["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return map[string]any{"type": "function", "function": f}, nil
}
