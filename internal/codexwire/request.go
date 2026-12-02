// Package codexwire normalizes native Responses payloads without network access,
// credentials, shared mutable executor state, or authority to select an account.
package codexwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

const maxBody = 1 << 20

// MaxOutboundBody bounds JSON after expansion of a remotely prefetched image.
const MaxOutboundBody = 16 << 20

var ErrShape = errors.New("invalid or unsupported Codex Responses input")

type obj = map[string]any

// Scope is selected by the trusted router, not by a client-supplied account ID.
// SessionHint is the result of the router's session resolver; no secrets here.
type Scope struct{ Provider, Connection, SessionHint string }
type Model struct {
	Upstream                         string // resolved catalog model, not a URL or an untrusted body override
	Lite, SupportsMax, SupportsUltra bool
	DefaultInstructions              string // operator/catalog supplied; never synthesized
}
type Request struct {
	Body                []byte
	SessionID           string
	ClientStreams, Lite bool
	Compact             bool
}

// RouteModel reads the model from the original, duplicate-free ingress JSON.
func RouteModel(raw []byte) (string, error) {
	b, err := parseObject(raw)
	if err != nil {
		return "", err
	}
	id := text(b["model"])
	if id == "" || len(id) > 128 {
		return "", ErrShape
	}
	return id, nil
}

// Validated JSON uses exact number tokens and rejects duplicate keys at every
// level. Silent last-member-wins would make ingress and egress disagree.
func parseObject(p []byte) (obj, error) {
	if len(p) == 0 || len(p) > maxBody || !utf8.Valid(p) {
		return nil, ErrShape
	}
	d := json.NewDecoder(bytes.NewReader(p))
	d.UseNumber()
	var val func(int) (any, error)
	val = func(depth int) (any, error) {
		if depth > 64 {
			return nil, ErrShape
		}
		t, e := d.Token()
		if e != nil {
			return nil, ErrShape
		}
		delim, ok := t.(json.Delim)
		if !ok {
			return t, nil
		}
		switch delim {
		case '{':
			out := obj{}
			for d.More() {
				k, e := d.Token()
				if e != nil {
					return nil, ErrShape
				}
				s, ok := k.(string)
				if !ok {
					return nil, ErrShape
				}
				if _, dup := out[s]; dup {
					return nil, ErrShape
				}
				v, e := val(depth + 1)
				if e != nil {
					return nil, e
				}
				out[s] = v
			}
			end, e := d.Token()
			if e != nil || end != json.Delim('}') {
				return nil, ErrShape
			}
			return out, nil
		case '[':
			a := []any{}
			for d.More() {
				v, e := val(depth + 1)
				if e != nil {
					return nil, e
				}
				a = append(a, v)
			}
			end, e := d.Token()
			if e != nil || end != json.Delim(']') {
				return nil, ErrShape
			}
			return a, nil
		}
		return nil, ErrShape
	}
	v, e := val(0)
	if e != nil {
		return nil, e
	}
	o, ok := v.(map[string]any)
	if !ok {
		return nil, ErrShape
	}
	if _, e = d.Token(); e != io.EOF {
		return nil, ErrShape
	}
	return o, nil
}

func text(v any) string { s, _ := v.(string); return s }
func object(v any) obj  { o, _ := v.(map[string]any); return o }
func arr(v any) []any   { a, _ := v.([]any); return a }
func oneOf(s string, choices ...string) bool {
	for _, v := range choices {
		if s == v {
			return true
		}
	}
	return false
}
func scopedID(s Scope, hint string) (string, error) {
	if !oneOf(s.Provider, "codex", "codex-backup") || s.Connection == "" || len(s.Connection) > 256 || len(hint) > 4096 || !utf8.ValidString(hint) || !utf8.ValidString(s.Connection) {
		return "", ErrShape
	}
	// A JSON tuple is unambiguous even with separators inside opaque IDs.
	b, _ := json.Marshal([4]string{"codexwire:v1", s.Provider, s.Connection, hint})
	h := sha256.Sum256(b)
	return "ses_" + hex.EncodeToString(h[:16]), nil
}
func msg(role, t string) obj {
	return obj{"role": role, "type": "message", "content": []any{obj{"type": "input_text", "text": t}}}
}

// Match ECMAScript String.trim, including BOM but not NEL. This is only
// used where the reference actually trims; nonempty prompt content is opaque.
func trimReferenceSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case ' ', 0x00a0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
			return true
		default:
			return r >= 0x0009 && r <= 0x000d || r >= 0x2000 && r <= 0x200a
		}
	})
}
func serverID(s string) bool {
	for _, prefix := range []string{"rs_", "msg_", "fc_", "resp_"} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}
func searchIn(a []any) bool {
	for _, t := range a {
		if text(object(t)["type"]) == "web_search" {
			return true
		}
	}
	return false
}
func signature(v any) string {
	t := object(v)
	n := text(t["name"])
	if n == "" {
		n = text(object(t["function"])["name"])
	}
	return text(t["type"]) + "\x00" + n
}

// Prepare prepares a single selected account/model. It does not choose a lane,
// refresh or look up secrets, send a request, or retry it.
func Prepare(raw []byte, scope Scope, model Model) (Request, error) {
	b, e := parseObject(raw)
	if e != nil {
		return Request{}, e
	}
	return prepare(b, scope, model, nil)
}

func prepare(b obj, scope Scope, model Model, wire *upstreamPolicy) (Request, error) {
	invalid := func() (Request, error) { return Request{}, ErrShape }
	if model.Upstream == "" || len(model.Upstream) > 256 || len(model.DefaultInstructions) > maxBody {
		return invalid()
	}
	streams := false
	if v, ok := b["stream"]; ok {
		var yes bool
		streams, yes = v.(bool)
		if !yes {
			return invalid()
		}
	}
	cacheHint := text(b["prompt_cache_key"])
	if _, ok := b["prompt_cache_key"]; ok && b["prompt_cache_key"] != nil {
		if _, ok := b["prompt_cache_key"].(string); !ok {
			return invalid()
		}
	}
	var sid string
	if wire == nil {
		hint := scope.SessionHint
		if hint == "" {
			hint = cacheHint
		}
		var err error
		sid, err = scopedID(scope, hint)
		if err != nil {
			return invalid()
		}
	} else {
		sid = wire.sessionID
	}
	ck := sid
	if cacheHint != "" {
		var err error
		ck, err = scopedID(scope, cacheHint)
		if err != nil {
			return invalid()
		}
	}
	b["prompt_cache_key"] = ck
	var input []any
	switch v := b["input"].(type) {
	case nil:
		input = []any{}
	case string:
		if trimReferenceSpace(v) == "" {
			v = "..."
		}
		input = []any{msg("user", v)}
	case []any:
		input = v
	default:
		return invalid()
	}
	if len(input) == 0 {
		input = []any{msg("user", "...")}
	}
	tools := arr(b["tools"])
	if b["tools"] != nil && tools == nil {
		return invalid()
	}
	if wire != nil && wire.autoWebSearch && !searchIn(tools) {
		tools = append(tools, obj{"type": "web_search"})
	}
	lite := model.Lite && !searchIn(tools)
	for _, x := range input {
		m := object(x)
		if text(m["type"]) == "additional_tools" && searchIn(arr(m["tools"])) {
			lite = false
		}
	}
	lifted := 0
	kept := []any{}
	seen := map[string]bool{}
	for _, x := range tools {
		seen[signature(x)] = true
	}
	hasPrefix := false
	for _, x := range input {
		if serverID(text(x)) {
			continue
		}
		m := object(x)
		t := text(m["type"])
		if t == "item_reference" {
			continue
		}
		if t == "additional_tools" {
			hasPrefix = true
			if !lite {
				lifted++
				for _, z := range arr(m["tools"]) {
					k := signature(z)
					if !seen[k] {
						seen[k] = true
						tools = append(tools, z)
					}
				}
				continue
			}
		}
		if m != nil {
			if (t == "" || t == "message") && text(m["role"]) == "system" {
				m["role"] = "developer"
			}
			id := text(m["id"])
			if serverID(id) && !(lite && text(m["role"]) == "developer" && strings.HasPrefix(id, "msg_")) {
				delete(m, "id")
			}
			if t == "reasoning" && len(arr(m["content"])) > 0 {
				if m["summary"] == nil || arr(m["summary"]) != nil && len(arr(m["summary"])) == 0 {
					out := []any{}
					for _, v := range arr(m["content"]) {
						o := object(v)
						if s, ok := o["text"].(string); ok && text(o["type"]) == "reasoning_text" {
							out = append(out, obj{"type": "summary_text", "text": s})
						}
					}
					if len(out) > 0 {
						m["summary"] = out
					}
				}
				m["content"] = []any{}
			}
		}
		kept = append(kept, x)
	}
	// The reference adds placeholder input after promoting the Lite prefix,
	// but before stripping stored history references.
	if lifted == len(input) {
		kept = append(kept, msg("user", "..."))
	}
	if tools != nil || lifted > 0 {
		names := map[string]bool{}
		nt := []any{}
		for _, x := range tools {
			if norm := normalizeTool(object(x), names); norm != nil {
				nt = append(nt, norm)
			}
		}
		tools = nt
		b["tools"] = nt
		if c := object(b["tool_choice"]); text(c["type"]) == "function" && !names[trimReferenceSpace(text(c["name"]))] {
			delete(b, "tool_choice")
		}
	}
	ins := text(b["instructions"])
	if b["instructions"] != nil {
		if _, ok := b["instructions"].(string); !ok {
			return invalid()
		}
	}
	if lite {
		if !hasPrefix {
			if trimReferenceSpace(ins) == "" {
				ins = model.DefaultInstructions
			}
			if ins == "" {
				return invalid()
			}
			if tools == nil {
				tools = []any{}
			}
			kept = append([]any{obj{"type": "additional_tools", "role": "developer", "tools": tools}, msg("developer", ins)}, kept...)
		}
		b["instructions"] = ""
		b["tools"] = nil
		if b["tool_choice"] == nil || text(b["tool_choice"]) == "" && object(b["tool_choice"]) == nil {
			b["tool_choice"] = "auto"
		}
		b["parallel_tool_calls"] = false
	} else if lifted == 0 && trimReferenceSpace(ins) == "" {
		if model.DefaultInstructions == "" {
			return invalid()
		}
		b["instructions"] = model.DefaultInstructions
	}
	upstream := model.Upstream
	suffix := ""
	if wire != nil {
		suffix = wire.legacyEffort
	}
	for _, k := range []string{"none", "minimal", "low", "medium", "high", "xhigh"} {
		if strings.HasSuffix(upstream, "-"+k) {
			upstream = strings.TrimSuffix(upstream, "-"+k)
			suffix = k
			break
		}
	}
	r := object(b["reasoning"])
	if b["reasoning"] != nil && r == nil {
		return invalid()
	}
	if r == nil {
		eff := text(b["reasoning_effort"])
		if eff == "" {
			eff = suffix
		}
		if eff == "" {
			eff = "low"
			if lite {
				eff = "medium"
			}
		}
		r = obj{"effort": eff}
	}
	if eff := text(r["effort"]); eff != "" {
		eff = normalizeEffort(eff, model, wire)
		r["effort"] = eff
		if eff != "none" {
			b["include"] = []any{"reasoning.encrypted_content"}
		}
	}
	if lite {
		r["context"] = "all_turns"
	} else {
		delete(r, "context")
		if text(r["summary"]) == "" {
			r["summary"] = "auto"
		}
	}
	b["model"] = upstream
	b["input"] = kept
	b["reasoning"] = r
	b["stream"] = true
	b["store"] = false
	if s := text(b["service_tier"]); s == "fast" {
		b["service_tier"] = "priority"
	} else if s != "" && s != "priority" {
		delete(b, "service_tier")
	}
	for k := range b {
		if !oneOf(k, "model", "input", "instructions", "tools", "tool_choice", "stream", "store", "reasoning", "service_tier", "include", "prompt_cache_key", "client_metadata", "text", "parallel_tool_calls") {
			delete(b, k)
		}
	}
	encoded, e := json.Marshal(b)
	limit := 2 * maxBody
	if wire != nil && wire.allowImageExpansion {
		limit = MaxOutboundBody
	}
	if e != nil || len(encoded) > limit {
		return invalid()
	}
	return Request{Body: encoded, SessionID: sid, ClientStreams: streams, Lite: lite}, nil
}

func normalizeEffort(eff string, model Model, wire *upstreamPolicy) string {
	baseLite, max, ultra := model.Lite, model.SupportsMax, model.SupportsUltra
	if wire != nil {
		baseLite = baseLite || wire.baseModelLite
		if wire.reasoningLevels != nil {
			if oneOf(eff, wire.reasoningLevels...) {
				return eff
			}
			max, ultra = oneOf("max", wire.reasoningLevels...), false
		}
	}
	switch {
	case baseLite && oneOf(eff, "none", "minimal"):
		return "low"
	case eff == "ultra" && ultra:
		return "ultra"
	case oneOf(eff, "max", "ultra") && max:
		return "max"
	case oneOf(eff, "max", "ultra"):
		return "xhigh"
	default:
		return eff
	}
}
