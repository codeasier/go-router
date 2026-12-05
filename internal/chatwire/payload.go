// Package chatwire decodes bounded OpenAI-compatible payloads and SSE frames.
// It does not own HTTP responses or issue transport calls.
package chatwire

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

type Usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

// UsageDetails carries the optional upstream detail counters of one usage
// object. A nil pointer means the upstream did not report that counter, or
// reported it in a way this adapter refuses to trust; it is never zero-filled.
type UsageDetails struct {
	CachedPromptTokens        *int64
	ReasoningCompletionTokens *int64
}

type Payload struct {
	Object  string            `json:"object"`
	Choices []json.RawMessage `json:"choices"`
	Usage   json.RawMessage   `json:"usage"`
	Error   json.RawMessage   `json:"error"`

	uniqueUsage bool
}

func ParsePayload(b []byte, kind string) (Payload, bool) {
	return parsePayload(b, kind, false)
}

// ParsePayloadWithDefaultObject also accepts a missing or empty discriminator
// on an otherwise recognizable native Chat response. Other lanes stay strict.
// Do not reserialize the input: duplicate usage fields must remain observable.
func ParsePayloadWithDefaultObject(b []byte, kind string) (Payload, bool) {
	return parsePayload(b, kind, true)
}

func parsePayload(b []byte, kind string, allowDefault bool) (Payload, bool) {
	var p Payload
	if json.Unmarshal(b, &p) != nil || p.Choices == nil || p.Error != nil {
		return Payload{}, false
	}
	var nativeFields map[string]json.RawMessage
	if allowDefault {
		var unique bool
		nativeFields, unique = scanUniqueJSONFields(b, true, "object", "choices")
		if !unique || nativeFields["choices"] == nil {
			return Payload{}, false
		}
	}
	if p.Object != kind {
		if !allowDefault || p.Object != "" ||
			(nativeFields["object"] != nil && !bytes.Equal(nativeFields["object"], []byte(`""`))) {
			return Payload{}, false
		}
		// No salvage of unknown envelopes, null or an error response. JSON
		// needs real messages; SSE needs deltas or an actual usage-only frame.
		part := "message"
		if kind == "chat.completion.chunk" {
			part = "delta"
		} else if kind != "chat.completion" {
			return Payload{}, false
		}
		if len(p.Choices) == 0 && (part != "delta" || len(p.Usage) == 0 || p.Usage[0] != '{') {
			return Payload{}, false
		}
		for _, choice := range p.Choices {
			var c map[string]json.RawMessage
			if json.Unmarshal(choice, &c) != nil || len(c[part]) == 0 || c[part][0] != '{' {
				return Payload{}, false
			}
		}
		// Preserve the original empty Object so the projector knows that this
		// particular envelope passed the stricter fallback validation.
	}
	for _, choice := range p.Choices {
		if len(choice) == 0 || choice[0] != '{' {
			return Payload{}, false
		}
	}
	if p.Usage != nil {
		_, p.uniqueUsage = uniqueJSONFields(b, "usage")
	}
	return p, true
}

// uniqueJSONFields rejects duplicate wanted keys, including escape-equivalent
// keys and aliases folded by encoding/json. Other upstream extension fields
// are not interpreted. The JSON was already bounded by the HTTP relay.
func uniqueJSONFields(raw []byte, wanted ...string) (map[string]json.RawMessage, bool) {
	return scanUniqueJSONFields(raw, false, wanted...)
}

// canonicalKeys is used by the OpenCode Go response adapter. Do not let
// encoding/json's last-wins or key folding make discriminator validation
// depend on member order. The other lane and usage contracts stay unchanged.
func scanUniqueJSONFields(raw []byte, canonicalKeys bool, wanted ...string) (map[string]json.RawMessage, bool) {
	fields := make(map[string]json.RawMessage, len(wanted))
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return nil, false
	}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, false
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, false
		}
		for _, name := range wanted {
			if strings.EqualFold(key, name) {
				if canonicalKeys && key != name {
					return nil, false
				}
				if _, exists := fields[name]; exists {
					return nil, false
				}
				fields[name] = value
				break
			}
		}
	}
	end, err := d.Token()
	if err != nil || end != json.Delim('}') {
		return nil, false
	}
	_, err = d.Token()
	return fields, err == io.EOF
}

// UnestimatedUsage rejects ambiguous or upstream-estimated samples. This
// stricter observation is used by adapters that display synthetic client
// counts; ConfirmedUsage remains unchanged for the other protocol lanes.
func (p Payload) UnestimatedUsage() *Usage {
	fields, ok := uniqueJSONFields(p.Usage, "estimated")
	if !ok || (fields["estimated"] != nil && !bytes.Equal(fields["estimated"], []byte("false"))) {
		return nil
	}
	return p.ConfirmedUsage()
}

func (p Payload) ConfirmedUsage() *Usage {
	if !p.uniqueUsage {
		return nil
	}
	const promptKey, completionKey, totalKey = "prompt_tokens", "completion_tokens", "total_tokens"
	fields, ok := uniqueJSONFields(p.Usage, promptKey, completionKey, totalKey)
	var prompt, completion, total *int64
	if !ok || json.Unmarshal(fields[promptKey], &prompt) != nil ||
		json.Unmarshal(fields[completionKey], &completion) != nil || json.Unmarshal(fields[totalKey], &total) != nil ||
		prompt == nil || completion == nil || total == nil ||
		*prompt < 0 || *completion < 0 || *total < *prompt || *total-*prompt != *completion {
		return nil
	}
	return &Usage{PromptTokens: *prompt, CompletionTokens: *completion, TotalTokens: *total}
}

// ConfirmedUsageDetails reads the optional detail counters of the same usage
// object. It is a companion to ConfirmedUsage, not a replacement: details are
// only reported next to validated core counters, an ambiguous container or an
// untrustworthy member leaves that counter unknown, and nothing here can turn
// an unknown counter into a number. Callers must not record details for a
// payload whose ConfirmedUsage is nil.
func (p Payload) ConfirmedUsageDetails() *UsageDetails {
	if p.ConfirmedUsage() == nil {
		return nil
	}
	containers, ok := uniqueJSONFields(p.Usage, "prompt_tokens_details", "completion_tokens_details")
	if !ok {
		return nil
	}
	cached, _ := detailCounter(containers["prompt_tokens_details"], "cached_tokens")
	reasoning, _ := detailCounter(containers["completion_tokens_details"], "reasoning_tokens")
	if cached == nil && reasoning == nil {
		return nil
	}
	return &UsageDetails{CachedPromptTokens: cached, ReasoningCompletionTokens: reasoning}
}

// detailCounter reads one non-negative integer member of an optional detail
// object. A missing object, a value that is not an object, an ambiguous member
// and a value that is not a non-negative integer all leave the counter unknown.
func detailCounter(raw json.RawMessage, key string) (*int64, bool) {
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	fields, ok := uniqueJSONFields(raw, key)
	if !ok {
		return nil, false
	}
	value, present := fields[key]
	if !present || len(value) == 0 || bytes.Equal(value, []byte("null")) {
		return nil, false
	}
	var n int64
	if json.Unmarshal(value, &n) != nil || n < 0 {
		return nil, false
	}
	return &n, true
}
