// Package grokcliwire prepares native Responses request bodies offline. It does
// not acquire credentials, impersonate a client, or register a network route.
package grokcliwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Limits are local guards, not provider-advertised limits.
const MaxBody = 256 << 10
const maxDepth = 48

var (
	ErrInvalid     = errors.New("invalid Grok CLI request")
	ErrLimit       = errors.New("Grok CLI request exceeds local limit")
	ErrUnsupported = errors.New("unsupported Grok CLI request shape")
	nativeID       = regexp.MustCompile("(?i)^(rs|fc|msg)_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
)

type obj = map[string]any
type arr = []any

func set(s string) map[string]bool {
	v := map[string]bool{}
	for _, key := range strings.Fields(s) {
		v[key] = true
	}
	return v
}

var allowed = set("model input instructions tools tool_choice stream store reasoning include temperature top_p max_output_tokens parallel_tool_calls text metadata prompt_cache_key")
var hosted = set("web_search x_search web_search_preview file_search image_generation code_interpreter mcp local_shell")
var efforts = set("low medium high xhigh")
var models = set("grok-build grok-4.5 grok-4.7")

func str(v any) string { s, _ := v.(string); return s }
func stored(id string) bool {
	prefix, _, ok := strings.Cut(id, "_")
	return ok && (prefix == "rs" || prefix == "fc" || prefix == "msg" || prefix == "resp")
}

// readValue rejects ambiguous duplicate keys before any field is projected.
// ordered keeps property insertion order for JSON.stringify of tool arguments
// and outputs; ordinary JSON object member order is otherwise immaterial.
// Keep the literal for usage counters; use JS Number semantics only for request projection.
type number struct {
	literal string
	value   float64
}

func (n number) MarshalJSON() ([]byte, error) {
	if n.value == 0 {
		return []byte("0"), nil
	}
	return json.Marshal(n.value)
}

type object struct {
	fields obj
	keys   []string
}

func readValue(dec *json.Decoder, depth int) (any, error) {
	if depth > maxDepth {
		return nil, ErrLimit
	}
	t, err := dec.Token()
	if err != nil {
		return nil, ErrInvalid
	}
	switch t {
	case json.Delim('{'):
		o := &object{fields: obj{}}
		for dec.More() {
			k, err := dec.Token()
			s, ok := k.(string)
			if err != nil || !ok {
				return nil, ErrInvalid
			}
			if _, dup := o.fields[s]; dup {
				return nil, ErrInvalid
			}
			v, err := readValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			o.fields[s] = v
			o.keys = append(o.keys, s)
		}
		if _, err := dec.Token(); err != nil {
			return nil, ErrInvalid
		}
		return o, nil
	case json.Delim('['):
		a := arr{}
		for dec.More() {
			v, err := readValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		if _, err := dec.Token(); err != nil {
			return nil, ErrInvalid
		}
		return a, nil
	}
	if n, ok := t.(json.Number); ok {
		f, err := strconv.ParseFloat(n.String(), 64)
		if err != nil || math.IsInf(f, 0) {
			return nil, ErrInvalid
		}
		return number{n.String(), f}, nil
	}
	return t, nil
}

func fields(v any) obj {
	o, ok := v.(*object)
	if !ok {
		return nil
	}
	return o.fields
}
func (o *object) MarshalJSON() ([]byte, error) { return json.Marshal(o.fields) }
func pickText(a, b any) string {
	if s, ok := a.(string); ok {
		return s
	}
	return str(b)
}
func trim(s string) string {
	return strings.Trim(s, "\u0009\u000a\u000b\u000c\u000d\u0020\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
}

// Prepare requires native Responses input and a model selected by the caller;
// it never chooses an account or transport. Chat conversion is a separate stage.
func Prepare(selectedModel string, raw []byte) ([]byte, error) {
	if len(raw) > MaxBody {
		return nil, ErrLimit
	}
	if !utf8.Valid(raw) || !validEscapes(raw) {
		return nil, ErrInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := readValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err = dec.Token(); err != io.EOF {
		return nil, ErrInvalid
	}
	b := fields(v)
	if b == nil {
		return nil, ErrInvalid
	}
	if val, exists := b["model"]; exists {
		if _, ok := val.(string); !ok {
			return nil, ErrInvalid
		}
	}
	declared := str(b["model"])
	if declared != "" && declared != selectedModel {
		return nil, ErrInvalid
	}
	model, suffix := selectedModel, ""
	if pos := strings.LastIndexByte(selectedModel, '-'); pos >= 0 {
		last := selectedModel[pos+1:]
		if efforts[last] {
			model = selectedModel[:pos]
			suffix = last
		}
	}
	if !models[model] {
		return nil, ErrUnsupported
	}
	input, err := normalizeInput(b)
	if err != nil {
		return nil, err
	}
	b["input"] = input
	if err := normalizeTools(b); err != nil {
		return nil, err
	}
	reason := fields(b["reasoning"])
	if reason == nil {
		if b["reasoning"] != nil {
			return nil, ErrUnsupported
		}
		reason = obj{}
	}
	if s, ok := reason["summary"].(string); !ok || s == "" {
		if reason["summary"] != nil && !ok {
			return nil, ErrUnsupported
		}
		reason["summary"] = "concise"
	}
	if model == "grok-4.5" {
		e := str(reason["effort"])
		if e == "" {
			e = str(b["reasoning_effort"])
		}
		if e == "" {
			e = suffix
		}
		e = strings.ToLower(trim(e))
		if e == "max" {
			e = "xhigh"
		}
		if !efforts[e] {
			e = "high"
		}
		reason["effort"] = e
	} else {
		delete(reason, "effort")
	}
	b["model"], b["reasoning"], b["stream"], b["store"] = model, reason, true, false
	inc, ok := b["include"].(arr)
	if !ok {
		inc = arr{}
	}
	found := false
	for _, k := range inc {
		if str(k) == "reasoning.encrypted_content" {
			found = true
		}
	}
	if !found {
		inc = append(inc, "reasoning.encrypted_content")
	}
	b["include"] = inc
	for k := range b {
		if !allowed[k] {
			delete(b, k)
		}
	}
	packed, err := json.Marshal(b)
	if err != nil {
		return nil, ErrInvalid
	}
	if len(packed) > MaxBody {
		return nil, ErrLimit
	}
	return packed, nil
}
func normalizeInput(b obj) (arr, error) {
	var a arr
	switch v := b["input"].(type) {
	case string:
		if trim(v) == "" {
			v = "..."
		}
		a = textInput(v)
	case arr:
		a = v
		if len(a) == 0 {
			a = textInput("...")
		}
	case nil:
		if b["messages"] != nil {
			return nil, ErrUnsupported
		}
		a = arr{obj{"type": "message", "role": "user", "content": "..."}}
		return a, nil
	default:
		return nil, ErrUnsupported
	}
	out := arr{}
	calls := map[string]bool{}
	for _, item := range a {
		if s, ok := item.(string); ok {
			if s != "" && !stored(s) {
				out = append(out, s)
			}
			continue
		}
		o := fields(item)
		if o == nil {
			if t, ok := item.(obj); ok {
				out = append(out, t)
				continue
			}
			return nil, ErrUnsupported
		}
		delete(o, "internal_chat_message_metadata_passthrough")
		id, typ := str(o["id"]), str(o["type"])
		call := str(o["call_id"])
		if call == "" {
			call = id
		}
		name := trim(str(o["name"]))
		switch typ {
		case "item_reference":
			continue
		case "reasoning":
			if _, ok := o["encrypted_content"].(string); !ok || !nativeID.MatchString(id) {
				continue
			}
		case "function_call", "custom_tool_call":
			if call == "" || name == "" {
				continue
			}
			c := obj{"type": "function_call", "call_id": call, "name": name}
			if typ == "custom_tool_call" {
				x, ok := o["input"]
				if x == nil {
					x, ok = o["arguments"]
				}
				j := stringValue(x, ok)
				c["arguments"] = "{\"input\":" + jsQuote(j) + "}"
			} else {
				arg, ok := o["arguments"].(string)
				if !ok {
					if o["arguments"] == nil {
						arg = "{}"
					} else {
						arg = jsJSON(o["arguments"])
					}
				}
				c["arguments"] = arg
				if nativeID.MatchString(id) {
					c["id"] = id
				}
				if s, ok := o["status"].(string); ok {
					c["status"] = s
				}
			}
			calls[call] = true
			out = append(out, c)
			continue
		case "function_call_output", "custom_tool_call_output":
			if call == "" {
				continue
			}
			x, ok := o["output"]
			out = append(out, obj{"type": "function_call_output", "call_id": call, "output": stringValue(x, ok)})
			continue
		}
		if stored(id) && !nativeID.MatchString(id) {
			delete(o, "id")
		}
		out = append(out, o)
	}
	keep := out[:0]
	for _, v := range out {
		if x, ok := v.(obj); ok && str(x["type"]) == "function_call_output" && !calls[str(x["call_id"])] {
			continue
		}
		keep = append(keep, v)
	}
	return keep, nil
}
func textInput(s string) arr {
	return arr{obj{"type": "message", "role": "user", "content": arr{obj{"type": "input_text", "text": s}}}}
}
func normalizeTools(b obj) error {
	a, _ := b["tools"].(arr)
	dst := arr{}
	names, types := map[string]bool{}, map[string]bool{}
	for _, entry := range a {
		t := fields(entry)
		if t == nil {
			continue
		}
		kind := str(t["type"])
		if hosted[kind] {
			types[kind] = true
			dst = append(dst, t)
			continue
		}
		fn := fields(t["function"])
		if kind != "" && kind != "function" {
			if _, ok := t["name"].(string); !ok {
				continue
			}
		}
		name, err := toolName(pickText(t["name"], fn["name"]))
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		d := pickText(t["description"], fn["description"])
		var params any = t["parameters"]
		if fields(params) == nil {
			params = fn["parameters"]
		}
		if fields(params) == nil {
			params = obj{"type": "object", "properties": obj{}}
		}
		if kind == "custom" {
			params = obj{"type": "object", "properties": obj{"input": obj{"type": "string"}}, "required": arr{"input"}}
		}
		tool := obj{"type": "function", "name": name, "parameters": params}
		if d != "" {
			tool["description"] = d
		}
		names[name] = true
		dst = append(dst, tool)
	}
	if len(dst) == 0 {
		delete(b, "tools")
		delete(b, "tool_choice")
		return nil
	}
	b["tools"] = dst
	choice := fields(b["tool_choice"])
	if choice != nil {
		kind := str(choice["type"])
		if kind == "function" || kind == "custom" {
			k := choice["name"]
			if k == nil {
				k = fields(choice["function"])["name"]
			}
			name, err := toolName(str(k))
			if err != nil {
				return err
			}
			if names[name] {
				b["tool_choice"] = obj{"type": "function", "name": name}
			} else {
				delete(b, "tool_choice")
			}
		} else if !types[kind] {
			delete(b, "tool_choice")
		}
	}
	return nil
}
func toolName(s string) (string, error) {
	s = trim(s)
	n := 0
	for i, r := range s {
		if n == 128 {
			return s[:i], nil
		}
		if r > 0xffff {
			n += 2
		} else {
			n++
		}
		if n > 128 {
			return "", ErrUnsupported
		}
	}
	return s, nil
}
