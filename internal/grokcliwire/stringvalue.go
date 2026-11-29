package grokcliwire

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
)

// A JSON-escaped unpaired surrogate is accepted by encoding/json with silent
// replacement. Reject it instead of silently changing a tool argument.
func validEscapes(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if i >= len(raw) {
			return false
		}
		if raw[i] != 'u' {
			continue
		}
		if i+4 >= len(raw) {
			return false
		}
		v, e := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		if e != nil {
			return false
		}
		i += 4
		if v >= 0xdc00 && v <= 0xdfff {
			return false
		}
		if v >= 0xd800 && v <= 0xdbff {
			if i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return false
			}
			lo, e := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if e != nil || lo < 0xdc00 || lo > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}
func jsQuote(s string) string { var b strings.Builder; writeQuoted(&b, s); return b.String() }
func writeQuoted(b *strings.Builder, s string) {
	const hex = "0123456789abcdef"
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 32 {
				b.WriteString(`\u00`)
				b.WriteByte(hex[r>>4])
				b.WriteByte(hex[r&15])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
func stringValue(v any, exists bool) string {
	if !exists {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return jsJSON(v)
}
func jsJSON(v any) string { var b strings.Builder; writeValue(&b, v); return b.String() }
func arrayIndex(s string) (uint32, bool) {
	if len(s) == 0 || (s[0] == '0' && len(s) != 1) {
		return 0, false
	}
	v, e := strconv.ParseUint(s, 10, 32)
	if e != nil || v == 1<<32-1 || s[0] == '+' {
		return 0, false
	}
	return uint32(v), true
}
func writeValue(b *strings.Builder, v any) {
	switch t := v.(type) {
	case *object:
		// ECMAScript emits array-index properties first (numeric order), then
		// ordinary properties in insertion order. This matters inside string fields.
		keys := append([]string(nil), t.keys...)
		sort.SliceStable(keys, func(i, j int) bool {
			a, ai := arrayIndex(keys[i])
			c, ci := arrayIndex(keys[j])
			return ai && (!ci || a < c)
		})
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeQuoted(b, k)
			b.WriteByte(':')
			writeValue(b, t.fields[k])
		}
		b.WriteByte('}')
	case arr:
		b.WriteByte('[')
		for i, v := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeValue(b, v)
		}
		b.WriteByte(']')
	case string:
		writeQuoted(b, t)
	default:
		raw, _ := json.Marshal(t)
		b.Write(raw)
	}
}
