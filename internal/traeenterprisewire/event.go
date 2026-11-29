package traeenterprisewire

import (
	"encoding/json"
	"errors"
)

// Event is the typed result for one already framed SOLO SSE event. The
// caller owns SSE framing, terminal state and cancellation of its reader.
// No raw upstream error text is propagated as it may contain account data.
type Event struct {
	Type      string         `json:"type"`
	Code      *float64       `json:"code,omitempty"`
	Status    int            `json:"status,omitempty"`
	Usage     map[string]any `json:"usage,omitempty"`
	Finish    string         `json:"finishReason,omitempty"`
	Text      string         `json:"text,omitempty"`
	Reasoning string         `json:"reasoning,omitempty"`
	Tools     []ToolDelta    `json:"toolCalls,omitempty"`
}
type ToolDelta struct {
	Index     float64 `json:"index"`
	ID        *string `json:"id,omitempty"`
	Name      *string `json:"name,omitempty"`
	Arguments *string `json:"arguments,omitempty"`
}

func stringValue(v any) string { s, _ := v.(string); return s }
func strPtr(v any) *string {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	return &s
}

const MaxEventBytes = 1 << 20

func DecodeEvent(name string, data []byte) (Event, error) {
	if len(data) > MaxEventBytes {
		return Event{}, errors.New("enterprise stream event exceeds bound")
	}
	if string(data) == "[DONE]" {
		return Event{Type: "done", Finish: "stop"}, nil
	}
	var value any
	if json.Unmarshal(data, &value) != nil {
		return Event{Type: "ignore"}, nil
	}
	obj, _ := value.(map[string]any)
	code, hasCode := obj["code"].(float64)
	_, text := obj["response"]
	_, calls := obj["tool_calls"]
	_, reasoning := obj["reasoning_content"]
	// Test key presence, not truthiness; null response/tool_calls suppress
	// the inferred error exactly like the pinned upstream evaluator.
	if name == "error" || hasCode && code >= 1000 && !text && !calls && name != "output" && name != "done" && name != "token_usage" {
		e := Event{Type: "error", Status: failureStatus(code)}
		if hasCode {
			e.Code = &code
		}
		return e, nil
	}
	if name == "token_usage" {
		usage := map[string]any{}
		for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens"} {
			if n, ok := obj[k].(float64); ok {
				usage[k] = n
			}
		}
		if n, ok := obj["reasoning_tokens"].(float64); ok {
			usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": n}
		}
		n, ok := obj["cache_read_input_tokens"].(float64)
		if !ok {
			nested, _ := obj["prompt_tokens_details"].(map[string]any)
			n, ok = nested["cached_tokens"].(float64)
		}
		if ok {
			usage["prompt_tokens_details"] = map[string]any{"cached_tokens": n}
		}
		return Event{Type: "usage", Usage: usage}, nil
	}
	finish, hasFinish := obj["finish_reason"].(string)
	if name == "done" || hasFinish && !text && !calls {
		if !hasFinish {
			finish = "stop"
		}
		return Event{Type: "done", Finish: finish}, nil
	}
	if name == "output" || text || reasoning || calls {
		e := Event{Type: "delta", Text: stringValue(obj["response"]), Reasoning: stringValue(obj["reasoning_content"])}
		list, _ := obj["tool_calls"].([]any)
		for _, raw := range list {
			r, ok := objectProperties(raw)
			if !ok {
				continue
			}
			fn, ok := objectProperties(r["function_call"])
			if !ok {
				fn, _ = objectProperties(r["function"])
			}
			i, ok := r["index"].(float64)
			if !ok {
				i = float64(len(e.Tools))
			}
			e.Tools = append(e.Tools, ToolDelta{i, strPtr(r["id"]), strPtr(fn["name"]), strPtr(fn["arguments"])})
		}
		return e, nil
	}
	return Event{Type: "ignore"}, nil
}

// JSON arrays are objects in JavaScript. They have none of the named
// properties we read, but an array-valued tool still contributes a slot,
// and an array-valued function_call still wins over the function alias.
func objectProperties(v any) (map[string]any, bool) {
	switch obj := v.(type) {
	case map[string]any:
		return obj, true
	case []any:
		return nil, true
	default:
		return nil, false
	}
}

func failureStatus(code float64) int {
	switch code {
	case 4222, 4008:
		return 402
	case 4011, 4017, 3004:
		return 429
	case 1005, 4001, 4023, 4027:
		return 400
	case 2001:
		return 503
	default:
		return 502
	}
}
