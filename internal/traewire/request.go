package traewire

import (
	"encoding/json"
	"errors"
	"slices"
)

var ErrUnsupported = errors.New("trae: unsupported personal text request")

// PrepareText constructs the personal SOLO envelope for strict text-only chat
// using the catalog-resolved target. It does not silently drop tools, structured
// content, or message extensions: those require a separate request translator.
// Top-level transport/session overrides never enter the SOLO body.
func (p Personal) PrepareText(target Target, input []byte) ([]byte, error) {
	if !p.bound {
		return nil, ErrBinding
	}
	if len(input) > maxDocument {
		return nil, ErrSize
	}
	c := Channels()
	if target.ConfigName == "" || !slices.Contains(c[:], target.Function) {
		return nil, ErrUnsupported
	}
	var src map[string]json.RawMessage
	if json.Unmarshal(input, &src) != nil || src == nil {
		return nil, ErrUnsupported
	}
	type part struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type message struct {
		Role    string  `json:"role"`
		Content [1]part `json:"content"`
		Name    *string `json:"name,omitempty"`
	}
	// Tool selection without declarations can refer to tool state in history.
	// Do not downgrade any such request to text-only.
	if src["tool_choice"] != nil || src["functions"] != nil || src["function_call"] != nil {
		return nil, ErrUnsupported
	}
	if raw := src["tools"]; raw != nil {
		var a []json.RawMessage
		if json.Unmarshal(raw, &a) != nil || len(a) != 0 {
			return nil, ErrUnsupported
		}
	}
	var msgs []map[string]any
	if json.Unmarshal(src["messages"], &msgs) != nil || msgs == nil {
		return nil, ErrUnsupported
	}
	out := make([]message, 0, len(msgs))
	for _, m := range msgs {
		for k := range m {
			if k != "role" && k != "content" && k != "name" {
				return nil, ErrUnsupported
			}
		}
		role, _ := m["role"].(string)
		text, ok := m["content"].(string)
		if !ok {
			return nil, ErrUnsupported
		}
		if role == "developer" {
			role = "system"
		}
		if role != "system" && role != "user" && role != "assistant" {
			return nil, ErrUnsupported
		}
		var name *string
		if n, there := m["name"]; there {
			s, ok := n.(string)
			if !ok {
				return nil, ErrUnsupported
			}
			name = &s
		}
		out = append(out, message{role, [1]part{{"text", text}}, name})
	}
	body := map[string]any{"messages": out, "model": target.ConfigName, "config_name": target.ConfigName, "function": target.Function, "stream": true}
	var effort string
	if json.Unmarshal(src["reasoning_effort"], &effort) == nil && effort != "" && effort != "auto" && effort != "none" {
		body["reasoning_effort"] = effort
	}
	return json.Marshal(body)
}
