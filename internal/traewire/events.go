package traewire

import "encoding/json"

type Call struct {
	Index     float64 `json:"index"`
	ID        *string `json:"id,omitempty"`
	Name      *string `json:"name,omitempty"`
	Arguments *string `json:"arguments,omitempty"`
}

// Event is the normalized meaning of one already-framed SOLO event. Text
// and reasoning remain separate. Missing counts and call fields stay absent.
// Error messages intentionally never contain raw upstream text.
type Event struct {
	Type      string
	Text      string
	Reasoning string
	Calls     []Call
	Usage     map[string]any
	Finish    string
	Code      *float64
	Status    int
}

// DecodeEvent accepts the name and joined data from a single SSE frame. It
// neither marks the whole stream complete nor retries, invokes tools, or logs.
func (p Personal) DecodeEvent(name string, data []byte) (Event, error) {
	if !p.bound {
		return Event{}, ErrBinding
	}
	if len(data) > maxDocument {
		return Event{}, ErrSize
	}
	if string(data) == "[DONE]" {
		return Event{Type: "done", Finish: "stop"}, nil
	}
	var payload any
	if json.Unmarshal(data, &payload) != nil {
		return Event{Type: "ignore"}, nil
	}
	r, _ := payload.(map[string]any)
	_, response := r["response"]
	_, calls := r["tool_calls"]
	_, reasoning := r["reasoning_content"]
	code, hasCode := r["code"].(float64)
	if name == "error" || (hasCode && code >= 1000 && !response && !calls && name != "token_usage" && name != "done" && name != "output") {
		ev := Event{Type: "error", Status: 502}
		if hasCode {
			ev.Code = &code
			ev.Status = errorStatus(code)
		}
		return ev, nil
	}
	if name == "token_usage" {
		u := map[string]any{}
		for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens"} {
			if n, ok := r[k].(float64); ok {
				u[k] = n
			}
		}
		if n, ok := r["reasoning_tokens"].(float64); ok {
			u["completion_tokens_details"] = map[string]any{"reasoning_tokens": n}
		}
		n, ok := r["cache_read_input_tokens"].(float64)
		if !ok {
			details, _ := r["prompt_tokens_details"].(map[string]any)
			n, ok = details["cached_tokens"].(float64)
		}
		if ok {
			u["prompt_tokens_details"] = map[string]any{"cached_tokens": n}
		}
		return Event{Type: "usage", Usage: u}, nil
	}
	finish, hasFinish := r["finish_reason"].(string)
	if name == "done" || (hasFinish && !response && !calls) {
		if !hasFinish {
			finish = "stop"
		}
		return Event{Type: "done", Finish: finish}, nil
	}
	if name == "output" || response || calls || reasoning {
		text, _ := r["response"].(string)
		thought, _ := r["reasoning_content"].(string)
		out := make([]Call, 0)
		a, _ := r["tool_calls"].([]any)
		for _, v := range a {
			m, isObject := v.(map[string]any)
			// JS treats an array row as an object without any named fields.
			if _, isArray := v.([]any); !isObject && !isArray {
				continue
			}
			i, ok := m["index"].(float64)
			if !ok {
				i = float64(len(out))
			}
			fn, ok := object(m["function_call"])
			if !ok {
				fn, _ = object(m["function"])
			}
			out = append(out, Call{i, stringPtr(m["id"]), stringPtr(fn["name"]), stringPtr(fn["arguments"])})
		}
		return Event{Type: "delta", Text: text, Reasoning: thought, Calls: out}, nil
	}
	return Event{Type: "ignore"}, nil
}

func object(value any) (map[string]any, bool) {
	if m, ok := value.(map[string]any); ok {
		return m, true
	}
	_, ok := value.([]any)
	return nil, ok
}
func stringPtr(x any) *string {
	if s, ok := x.(string); ok {
		return &s
	}
	return nil
}
func errorStatus(code float64) int {
	switch code {
	case 4008, 4222:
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
