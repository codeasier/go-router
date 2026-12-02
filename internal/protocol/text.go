package protocol

// ProjectText is the bridge into an existing text-only private-wire slice.
// Generation limits are not part of Cursor/SOLO's text envelope. Tools and
// media are rejected instead of being silently reduced to a text request.
func ProjectText(raw []byte) ([]byte, error) {
	b, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"tools", "tool_choice", "response_format", "thinking", "reasoning", "reasoning_effort"} {
		if v := b[key]; v != nil {
			return nil, ErrShape
		}
	}
	out := object{}
	copyFields(out, b, "model", "stream")
	messages := []any{}
	for _, v := range list(b["messages"]) {
		m := obj(v)
		for key := range m {
			if key != "role" && key != "content" && key != orderKey {
				return nil, ErrShape
			}
		}
		content := m["content"]
		if a, ok := content.([]any); ok {
			for _, v := range a {
				if obj(v)["type"] != "text" {
					return nil, ErrShape
				}
			}
			content = joinParts(a, "", "text")
		}
		if _, ok := content.(string); !ok {
			return nil, ErrShape
		}
		messages = append(messages, object{"role": m["role"], "content": content})
	}
	if len(messages) == 0 {
		return nil, ErrShape
	}
	out["messages"] = messages
	return encode(out), nil
}
