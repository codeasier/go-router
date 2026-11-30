package grokcliwire

import "encoding/json"

// UserTurns reads the final native input from a prepared (not inbound) body.
// Only user messages count, with missing/non-string type treated like the
// reference. A turn number never starts below one.
func UserTurns(prepared []byte) (uint64, error) {
	if len(prepared) > MaxBody {
		return 0, ErrLimit
	}
	var body struct {
		Input []json.RawMessage
	}
	if json.Unmarshal(prepared, &body) != nil {
		return 0, ErrInvalid
	}
	var n uint64
	for _, raw := range body.Input {
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil {
			return 0, ErrInvalid
		}
		var role, typ string
		_ = json.Unmarshal(item["role"], &role)
		_ = json.Unmarshal(item["type"], &typ)
		if role == "user" && (typ == "" || typ == "message") {
			n++
		}
	}
	return max(1, n), nil
}
