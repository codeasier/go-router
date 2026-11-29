package antigravityimage

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"strings"
	"unicode/utf8"
)

var malformed = errors.New("unsupported image payload")

type object map[string]json.RawMessage

// Read each object once. Exact keys only; ambiguity never changes dispatch or
// selects another image. Field count, container sizes and outer bytes bounded.
func members(b []byte) (object, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	t, e := d.Token()
	if e != nil || t != json.Delim('{') {
		return nil, malformed
	}
	m := object{}
	for d.More() {
		k, e := d.Token()
		s, ok := k.(string)
		if e != nil || !ok || len(m) >= 32 {
			return nil, malformed
		}
		if _, dup := m[s]; dup {
			return nil, malformed
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			return nil, malformed
		}
		m[s] = raw
	}
	if _, e = d.Token(); e != nil {
		return nil, malformed
	}
	if _, e = d.Token(); e != io.EOF {
		return nil, malformed
	}
	return m, nil
}
func str(b []byte) (string, bool) {
	var s string
	if len(b) == 0 || b[0] != '"' || json.Unmarshal(b, &s) != nil {
		return "", false
	}
	return s, true
}
func each(b []byte, limit int) ([]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	t, e := d.Token()
	if e != nil || t != json.Delim('[') {
		return nil, malformed
	}
	var v []json.RawMessage
	for d.More() {
		if len(v) >= limit {
			return nil, malformed
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			return nil, malformed
		}
		v = append(v, raw)
	}
	if _, e = d.Token(); e != nil {
		return nil, malformed
	}
	return v, nil
}

func prepare(raw []byte) (string, []byte, error) {
	if !utf8.Valid(raw) {
		return "", nil, malformed
	}
	m, e := members(raw)
	if e != nil {
		return "", nil, e
	}
	for k := range m {
		switch k {
		case "model", "prompt", "size", "aspect_ratio", "negative_prompt", "n", "response_format":
		default:
			return "", nil, malformed
		}
	}
	model, _ := str(m["model"])
	prompt, ok := str(m["prompt"])
	if model != PublicModel || !ok || strings.TrimSpace(prompt) == "" || len(prompt) > 8192 {
		return "", nil, malformed
	}
	if v, ok := m["negative_prompt"]; ok {
		s, ok := str(v)
		if !ok || len(s) > 4096 {
			return "", nil, malformed
		}
		if s != "" {
			prompt += "\n\nNegative prompt: " + s
		}
	}
	if v, ok := m["n"]; ok && string(v) != "1" {
		return "", nil, malformed
	}
	if v, ok := m["response_format"]; ok {
		s, _ := str(v)
		if s != "b64_json" {
			return "", nil, malformed
		}
	}
	ratio := ""
	if v, ok := m["size"]; ok {
		s, _ := str(v)
		ratio = map[string]string{"1024x1024": "1:1", "1024x1792": "9:16", "1792x1024": "16:9", "1024x1536": "2:3", "1536x1024": "3:2"}[s]
		if ratio == "" {
			return "", nil, malformed
		}
	}
	if v, ok := m["aspect_ratio"]; ok {
		s, _ := str(v)
		switch s {
		case "1:1", "9:16", "16:9", "2:3", "3:2":
			ratio = s
		default:
			return "", nil, malformed
		}
	}
	target := nativeModel
	if ratio != "" {
		target += "-" + strings.ReplaceAll(ratio, ":", "x")
	}
	body, _ := json.Marshal(map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]string{"text": prompt}}}}})
	return target, body, nil
}

// A candidate part may carry known Gemini metadata but still has exactly
// one content kind. Metadata is never returned, journaled or sent back to
// the exchange. A thought cannot turn an image into a deliverable image.
const maxThoughtSignature = 64 << 10

func inlineImagePart(part object) (json.RawMessage, bool, error) {
	text, image := part["text"], part["inlineData"]
	if (text == nil) == (image == nil) {
		return nil, false, malformed
	}
	var thought bool
	for k, v := range part {
		switch k {
		case "text", "inlineData":
		case "thought":
			switch string(v) {
			case "true":
				thought = true
			case "false":
			default:
				return nil, false, malformed
			}
		case "thoughtSignature":
			// The signature is an opaque continuation token, not another payload
			// or a value we need to reproduce. Bound the decoded string.
			sig, ok := str(v)
			if !ok || len(sig) == 0 || len(sig) > maxThoughtSignature {
				return nil, false, malformed
			}
		default:
			return nil, false, malformed
		}
	}
	if text != nil {
		if _, ok := str(text); !ok {
			return nil, false, malformed
		}
	}
	return image, thought, nil
}

func project(raw []byte) ([][]byte, error) {
	if !utf8.Valid(raw) {
		return nil, malformed
	}
	top, e := members(raw)
	if e != nil || top["error"] != nil {
		return nil, malformed
	}
	if wrap := top["response"]; wrap != nil {
		if top["candidates"] != nil {
			return nil, malformed
		}
		top, e = members(wrap)
		if e != nil || top["error"] != nil {
			return nil, malformed
		}
	}
	c, e := each(top["candidates"], 1)
	if e != nil || len(c) != 1 {
		return nil, malformed
	}
	cand, e := members(c[0])
	if e != nil {
		return nil, e
	}
	if f := cand["finishReason"]; f != nil {
		s, _ := str(f)
		if s != "STOP" {
			return nil, malformed
		}
	}
	cont, e := members(cand["content"])
	if e != nil {
		return nil, e
	}
	parts, e := each(cont["parts"], 16)
	if e != nil {
		return nil, e
	}
	var out [][]byte
	inlineCount := 0
	for _, p := range parts {
		part, e := members(p)
		if e != nil {
			return nil, e
		}
		image, thought, e := inlineImagePart(part)
		if e != nil {
			return nil, e
		}
		if image == nil {
			continue
		}
		// Thought images share the same aggregate decode and size caps as
		// final images. A hidden marker must not increase that budget.
		inlineCount++
		if inlineCount > 4 {
			return nil, malformed
		}
		in, e := members(image)
		if e != nil || len(in) != 2 {
			return nil, malformed
		}
		mt, _ := str(in["mimeType"])
		s, ok := str(in["data"])
		if mt != "image/png" || !ok || len(s) == 0 || len(s) > 3<<20 || strings.ContainsAny(s, "\r\n") {
			return nil, malformed
		}
		b, e := base64.StdEncoding.Strict().DecodeString(s)
		if e != nil {
			return nil, malformed
		}
		cfg, e := png.DecodeConfig(bytes.NewReader(b))
		if e != nil || cfg.Width > 4096 || cfg.Height > 4096 || int64(cfg.Width)*int64(cfg.Height) > 4<<20 {
			return nil, malformed
		}
		reader := bytes.NewReader(b)
		if _, e := png.Decode(reader); e != nil || reader.Len() != 0 {
			return nil, malformed
		}
		if !thought {
			out = append(out, b)
		}
	}
	if len(out) == 0 {
		return nil, malformed
	}
	return out, nil
}
