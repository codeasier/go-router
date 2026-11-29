// Ordinary Responses function items are data, never executable actions. This
// bounded lane accepts one advertised function and sequential, matched history.
package openaichat

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

var responseIdentifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func literal(v json.RawMessage, s string) bool { word, ok := textValue(v); return ok && word == s }

func responseArgs(s string) bool {
	b := bytes.TrimSpace([]byte(s))
	return len(s) <= 64<<10 && len(b) > 0 && b[0] == '{' && json.Valid(b)
}

func responseFunctionTools(fields responseFields, out responseObject) (string, bool) {
	raw, choice := fields["tools"], fields["tool_choice"]
	if raw == nil {
		return "", choice == nil
	}
	var tools []json.RawMessage
	if json.Unmarshal(raw, &tools) != nil || len(tools) != 1 {
		return "", false
	}
	t, ok := requestFields(tools[0])
	name, named := textValue(t["name"])
	if !ok || !only(t, "type", "name", "description", "parameters", "strict") || !literal(t["type"], "function") || !named || !responseIdentifier.MatchString(name) {
		return "", false
	}
	desc := ""
	if v := t["description"]; v != nil {
		desc, ok = textValue(v)
		if !ok {
			return "", false
		}
	}
	// Restrict to ordinary object schemas with named scalar properties; never
	// silently discard unrecognized schema keywords or follow external refs.
	p := responseFields{"type": json.RawMessage(`"object"`), "properties": json.RawMessage(`{}`)}
	if v := t["parameters"]; v != nil {
		p, ok = requestFields(v)
		if !ok || !only(p, "type", "properties", "required", "additionalProperties") || !literal(p["type"], "object") {
			return "", false
		}
		if p["properties"] == nil {
			p["properties"] = json.RawMessage(`{}`)
		}
		props, ok := requestFields(p["properties"])
		if !ok || len(props) > 64 {
			return "", false
		}
		for key, value := range props {
			def, ok := requestFields(value)
			typ, _ := textValue(def["type"])
			if !ok || !responseIdentifier.MatchString(key) || !only(def, "type", "description") || (typ != "string" && typ != "number" && typ != "integer" && typ != "boolean") {
				return "", false
			}
			if v := def["description"]; v != nil {
				if _, ok := textValue(v); !ok {
					return "", false
				}
			}
		}
		if v := p["required"]; v != nil {
			var keys []string
			if json.Unmarshal(v, &keys) != nil || keys == nil || len(keys) > len(props) {
				return "", false
			}
			seen := map[string]bool{}
			for _, k := range keys {
				if seen[k] || props[k] == nil {
					return "", false
				}
				seen[k] = true
			}
		}
		if v := p["additionalProperties"]; v != nil && string(v) != "true" && string(v) != "false" {
			return "", false
		}
	}
	f := responseObject{"name": name, "description": desc, "parameters": p}
	if v := t["strict"]; v != nil {
		if string(v) != "true" && string(v) != "false" {
			return "", false
		}
		f["strict"] = v
	}
	out["tools"] = []responseObject{{"type": "function", "function": f}}
	if choice != nil {
		s, _ := textValue(choice)
		if s != "auto" && s != "none" && s != "required" {
			return "", false
		}
		out["tool_choice"] = s
		if s == "none" {
			return "", true
		}
	}
	return name, true
}

func responseHistoryCall(m responseFields, id string) (responseObject, bool) {
	name, ok := textValue(m["name"])
	args, okArgs := textValue(m["arguments"])
	if !only(m, "type", "id", "call_id", "name", "arguments") || !responseIdentifier.MatchString(id) || !ok || !responseIdentifier.MatchString(name) || !okArgs || !responseArgs(args) {
		return nil, false
	}
	if v := m["id"]; v != nil && !literal(v, "fc_"+id) {
		return nil, false
	}
	tc := responseObject{"id": id, "type": "function", "function": responseObject{"name": name, "arguments": args}}
	return responseObject{"role": "assistant", "content": nil, "tool_calls": []responseObject{tc}}, true
}

func functionItem(id, name, args string) responseObject {
	return responseObject{"id": "fc_" + id, "type": "function_call", "call_id": id, "name": name, "arguments": args}
}
func singleResponseCall(raw json.RawMessage) (responseFields, bool) {
	if raw == nil || string(raw) == "null" {
		return nil, true
	}
	var nodes []json.RawMessage
	if json.Unmarshal(raw, &nodes) != nil || len(nodes) > 1 {
		return nil, false
	}
	if len(nodes) == 0 {
		return nil, true
	}
	return requestFields(nodes[0])
}

func jsonFunction(call responseFields, declared string) (responseObject, bool) {
	f, ok := requestFields(call["function"])
	id, okID := textValue(call["id"])
	args, okArgs := textValue(f["arguments"])
	if !ok || !only(call, "type", "id", "function") || !literal(call["type"], "function") || !okID || !responseIdentifier.MatchString(id) || !only(f, "name", "arguments") || declared == "" || !literal(f["name"], declared) || !okArgs || !responseArgs(args) {
		return nil, false
	}
	return functionItem(id, declared, args), true
}

// Accumulate only one index, with immutable identity; the final argument
// string is repeated in item.done and completed exactly as sent.
type functionStream struct {
	id, name string
	added    bool
	args     strings.Builder
}

// Compatible Chat serializers use null for optional delta members they would
// otherwise omit. This does not make the index, final identity or finish optional.
func nonNullResponseDelta(v json.RawMessage) bool {
	return v != nil && string(v) != "null"
}

func (s *textStream) functionDelta(call responseFields, sink func([]byte) error) error {
	if s.declared == "" || s.text.Len() > 0 || !only(call, "index", "id", "type", "function") || string(call["index"]) != "0" {
		return ErrInvalidResponse
	}
	if s.call == nil {
		s.call = &functionStream{}
	}
	c := s.call
	if v := call["type"]; nonNullResponseDelta(v) && !literal(v, "function") {
		return ErrInvalidResponse
	}
	if v := call["id"]; nonNullResponseDelta(v) {
		id, ok := textValue(v)
		if !ok || !responseIdentifier.MatchString(id) || (c.id != "" && c.id != id) {
			return ErrInvalidResponse
		}
		c.id = id
	}
	var arg string
	if v := call["function"]; nonNullResponseDelta(v) {
		f, ok := requestFields(v)
		if !ok || !only(f, "name", "arguments") {
			return ErrInvalidResponse
		}
		if v := f["name"]; nonNullResponseDelta(v) {
			if !literal(v, s.declared) {
				return ErrInvalidResponse
			}
			c.name = s.declared
		}
		if v := f["arguments"]; nonNullResponseDelta(v) {
			arg, ok = textValue(v)
			if !ok {
				return ErrInvalidResponse
			}
		}
	}
	if !c.added && c.id != "" && c.name != "" {
		c.added = true
		if err := s.send("response.output_item.added", responseObject{"output_index": 0, "item": functionItem(c.id, c.name, "")}, sink); err != nil {
			return err
		}
	}
	if arg != "" {
		// Reject arguments ahead of identity, rather than losing their deltas.
		if !c.added || len(arg) > 64<<10-c.args.Len() {
			return ErrInvalidResponse
		}
		c.args.WriteString(arg)
		return s.send("response.function_call_arguments.delta", responseObject{"item_id": "fc_" + c.id, "output_index": 0, "delta": arg}, sink)
	}
	if c.id == "" && c.name == "" {
		return ErrInvalidResponse
	}
	return nil
}
func (c *functionStream) finalArgs() string {
	if c.args.Len() == 0 {
		return "{}"
	}
	return c.args.String()
}
func (s *textStream) closeFunction(sink func([]byte) error) error {
	c := s.call
	if c == nil || !c.added || !responseArgs(c.finalArgs()) {
		return ErrInvalidResponse
	}
	args := c.finalArgs()
	if err := s.send("response.function_call_arguments.done", responseObject{"item_id": "fc_" + c.id, "output_index": 0, "arguments": args}, sink); err != nil {
		return err
	}
	return s.send("response.output_item.done", responseObject{"output_index": 0, "item": functionItem(c.id, c.name, args)}, sink)
}
