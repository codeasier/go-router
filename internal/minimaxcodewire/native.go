// Package minimaxcodewire provides offline wire primitives for the minimax-code
// (CN) Messages lane. It is not a transport, credential source, or public route.
// The shared translator must supply a native Anthropic Messages body; this
// package does not translate arbitrary OpenAI requests or acquire credentials.
package minimaxcodewire

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"
)

const maxBody = 1 << 20

var errWire = errors.New("invalid MiniMax Code wire data")

// object bounds work, rejects trailing values and duplicate (including
// escape-equivalent) keys at this level; nested owned objects are parsed again.
func object(raw []byte) (map[string]json.RawMessage, error) {
	if len(raw) > maxBody || !utf8.Valid(raw) {
		return nil, errWire
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errWire
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		k, e := d.Token()
		key, ok := k.(string)
		if !ok || e != nil || len(fields) >= 1024 {
			return nil, errWire
		}
		if _, ok = fields[key]; ok {
			return nil, errWire
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, errWire
		}
		fields[key] = v
	}
	tok, err = d.Token()
	if tok != json.Delim('}') || err != nil {
		return nil, errWire
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, errWire
	}
	return fields, nil
}

func text(raw []byte) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func known(model string) bool {
	switch model {
	case "MiniMax-M3.1-Flash-Preview", "MiniMax-M3", "MiniMax-M2.7", "MiniMax-M2.7-highspeed":
		return true
	}
	return false
}

// PrepareNative takes an already validated, translated Messages body and
// explicitly resolved effort intent. Empty intent preserves native thinking.
// No provider/session secret or public route is part of this transformation.
func PrepareNative(raw []byte, model, effort string) ([]byte, error) {
	if !known(model) {
		return nil, errWire
	}
	o, e := object(raw)
	if e != nil {
		return nil, e
	}
	if text(o["model"]) != model {
		return nil, errWire
	}
	m := o["messages"]
	if len(m) == 0 || m[0] != '[' {
		return nil, errWire
	}
	if effort == "" {
		return bytes.Clone(raw), nil
	}
	switch effort {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "auto":
	default:
		return nil, errWire
	}
	// Native-only path: reject untranslated representations, don't silently
	// accept conflicting client reasoning inputs in addition to the intent.
	for _, field := range []string{"reasoning", "reasoning_effort", "thinkingConfig", "enable_thinking", "thinking_budget"} {
		if _, ok := o[field]; ok {
			return nil, errWire
		}
	}
	var display string
	if b := o["thinking"]; b != nil && len(b) > 0 && b[0] == '{' {
		t, e := object(b)
		if e != nil {
			return nil, e
		}
		display = text(t["display"])
	}
	delete(o, "thinking")
	delete(o, "output_config")
	switch {
	case model == "MiniMax-M3" && effort == "none":
		o["thinking"] = json.RawMessage(`{"type":"disabled"}`)
	default:
		if model == "MiniMax-M3" {
			t := map[string]string{"type": "adaptive"}
			if display != "" {
				t["display"] = display
			}
			o["thinking"], _ = json.Marshal(t)
		}
		switch {
		case effort == "auto" || effort == "xhigh" && model == "MiniMax-M3":
			effort = "high"
		case effort == "minimal" || effort == "none":
			effort = "low"
		}
		o["output_config"], _ = json.Marshal(map[string]string{"effort": effort})
	}
	out, e := json.Marshal(o)
	if e != nil || len(out) > maxBody {
		return nil, errWire
	}
	return out, nil
}

// RequestMetadata generates a fresh session for each call. This non-secret
// subset deliberately takes no inbound headers, account IDs, tokens, or client
// identity override. The caller owns authentication, routing and dispatch.
func RequestMetadata(at time.Time) (http.Header, error) { return metadata(at, rand.Reader) }
func metadata(at time.Time, entropy io.Reader) (http.Header, error) {
	var id [16]byte
	if _, err := io.ReadFull(entropy, id[:]); err != nil {
		return nil, errors.New("MiniMax Code session generation failed")
	}
	id[6] = id[6]&15 | 64
	id[8] = id[8]&63 | 128
	_, offset := at.Zone()
	if offset < -24*3600 || offset > 24*3600 {
		return nil, errWire
	}
	h := make(http.Header)
	h.Set("X-Mavis-Session-Id", fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]))
	h.Set("X-Mavis-Timezone-Offset", strconv.Itoa(offset/60*60))
	return h, nil
}
