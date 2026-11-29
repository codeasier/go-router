// Package antigravityflight binds a text-only Chat request to one injected
// generate-content stream. It supplies no provider identity or network client.
package antigravityflight

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"unicode/utf8"
)

var errShape = errors.New("unsupported message shape")

type fields = map[string]json.RawMessage

// Select only unambiguous, canonical members. There is no silent fallthrough
// from a tool/image/reasoning request to a lower-fidelity text-only request.
func object(raw []byte, keys ...string) (fields, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	start, e := d.Token()
	if e != nil || start != json.Delim('{') || !utf8.Valid(raw) {
		return nil, errShape
	}
	out := fields{}
	for d.More() {
		t, e := d.Token()
		k, ok := t.(string)
		if e != nil || !ok {
			return nil, errShape
		}
		allowed := false
		for _, wanted := range keys {
			if k == wanted {
				allowed = true
				break
			}
		}
		if !allowed || out[k] != nil {
			return nil, errShape
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, errShape
		}
		out[k] = v
	}
	if t, e := d.Token(); e != nil || t != json.Delim('}') {
		return nil, errShape
	}
	if _, e := d.Token(); e != io.EOF {
		return nil, errShape
	}
	return out, nil
}
func str(raw []byte) (string, bool) {
	var v *string
	if json.Unmarshal(raw, &v) != nil || v == nil {
		return "", false
	}
	return *v, true
}

type part struct {
	Text string `json:"text"`
}
type content struct {
	Role  string `json:"role"`
	Parts []part `json:"parts"`
}

func prepare(raw []byte, model string) ([]byte, bool, error) {
	f, e := object(raw, "model", "messages", "stream")
	if e != nil {
		return nil, false, e
	}
	m, ok := str(f["model"])
	if !ok || m != model {
		return nil, false, errShape
	}
	stream := false
	if b := f["stream"]; b != nil {
		switch string(b) {
		case "true":
			stream = true
		case "false":
		default:
			return nil, false, errShape
		}
	}
	var msgs []json.RawMessage
	if json.Unmarshal(f["messages"], &msgs) != nil || len(msgs) == 0 || len(msgs) > 256 {
		return nil, false, errShape
	}
	out := make([]content, 0, len(msgs))
	for _, raw := range msgs {
		msg, e := object(raw, "role", "content")
		if e != nil {
			return nil, false, e
		}
		role, ok := str(msg["role"])
		if !ok {
			return nil, false, errShape
		}
		switch role {
		case "assistant":
			role = "model"
		case "user":
		default:
			return nil, false, errShape
		}
		text, ok := str(msg["content"])
		if !ok || text == "" {
			return nil, false, errShape
		}
		if len(out) == 0 && role == "model" {
			out = append(out, content{"user", []part{{"..."}}})
		}
		if len(out) > 0 && out[len(out)-1].Role == role {
			out[len(out)-1].Parts = append(out[len(out)-1].Parts, part{text})
		} else {
			out = append(out, content{role, []part{{text}}})
		}
	}
	if out[len(out)-1].Role == "model" {
		out = append(out, content{"user", []part{{"Continue."}}})
	}
	b, e := json.Marshal(struct {
		Contents []content `json:"contents"`
	}{out})
	return b, stream, e
}

type counts struct {
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Total      int64 `json:"total_tokens"`
}

func usage(raw []byte) (*counts, error) {
	if raw == nil {
		return nil, nil
	}
	f, e := object(raw, "promptTokenCount", "candidatesTokenCount", "totalTokenCount")
	if e != nil {
		return nil, e
	}
	var n counts
	complete := true
	for _, field := range []struct {
		k string
		p *int64
	}{{"promptTokenCount", &n.Prompt}, {"candidatesTokenCount", &n.Completion}, {"totalTokenCount", &n.Total}} {
		v := f[field.k]
		if v == nil {
			complete = false
			continue
		}
		if string(v) == "null" || json.Unmarshal(v, field.p) != nil || *field.p < 0 {
			return nil, errShape
		}
	}
	// Missing counts stay unknown. Present counts still impose a lower
	// bound on a reported total, and the sum must be representable.
	if n.Prompt > math.MaxInt64-n.Completion {
		return nil, errShape
	}
	known := n.Prompt + n.Completion
	if f["totalTokenCount"] != nil && n.Total < known {
		return nil, errShape
	}
	if !complete {
		return nil, nil
	}
	if n.Total != known {
		return nil, errShape
	}
	return &n, nil
}

type frame struct {
	observed bool
	text     []string
	finish   string
	usage    *counts
}

func readFrame(raw []byte) (frame, error) {
	var out frame
	root, e := object(raw, "response")
	if e != nil {
		return out, e
	}
	r, e := object(root["response"], "candidates", "usageMetadata", "modelVersion", "responseId")
	if e != nil {
		return out, e
	}
	var cs []json.RawMessage
	if json.Unmarshal(r["candidates"], &cs) != nil || len(cs) != 1 {
		return out, errShape
	}
	c, e := object(cs[0], "index", "content", "finishReason")
	if e != nil {
		return out, e
	}
	if i := c["index"]; i != nil && string(i) != "0" {
		return out, errShape
	}
	if v := c["content"]; v != nil {
		b, e := object(v, "role", "parts")
		if e != nil {
			return out, e
		}
		if role := b["role"]; role != nil {
			s, ok := str(role)
			if !ok || s != "model" {
				return out, errShape
			}
		}
		var ps []json.RawMessage
		if json.Unmarshal(b["parts"], &ps) != nil || ps == nil {
			return out, errShape
		}
		for _, raw := range ps {
			p, e := object(raw, "text")
			if e != nil {
				return out, e
			}
			s, ok := str(p["text"])
			if !ok {
				return out, errShape
			}
			if s != "" {
				out.text = append(out.text, s)
			}
		}
	}
	if v := c["finishReason"]; v != nil {
		s, _ := str(v)
		switch s {
		case "STOP":
			out.finish = "stop"
		case "MAX_TOKENS":
			out.finish = "length"
		case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT":
			out.finish = "content_filter"
		default:
			return out, errShape
		}
	}
	out.observed = r["usageMetadata"] != nil
	out.usage, e = usage(r["usageMetadata"])
	if e != nil {
		return out, e
	}
	if len(out.text) == 0 && out.finish == "" && out.usage == nil {
		return out, errShape
	}
	return out, nil
}
