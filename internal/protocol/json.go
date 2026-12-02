// Package protocol implements the Chat, Responses and Messages wire codecs in
// Go. It has no transport, credentials, environment, or account selection.
package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	Chat      = "chat"
	Responses = "responses"
	Messages  = "messages"
	MaxBody   = 1 << 20
)

var ErrShape = errors.New("invalid protocol message")

type object map[string]any

const orderKey = "\x00go-router-json-order"

// Member order matters when a JSON object becomes a tool-argument string.
func (o object) MarshalJSON() ([]byte, error) {
	keys, _ := o[orderKey].([]string)
	keys = append([]string(nil), keys...)
	seen := map[string]bool{}
	for _, k := range keys {
		seen[k] = true
	}
	extra := []string{}
	for k := range o {
		if k != orderKey && !seen[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	keys = append(keys, extra...)
	// JavaScript enumerates canonical uint32 member names before string keys.
	index := func(s string) (uint64, bool) {
		n, e := strconv.ParseUint(s, 10, 32)
		return n, e == nil && n < 1<<32-1 && strconv.FormatUint(n, 10) == s
	}
	sort.SliceStable(keys, func(i, j int) bool {
		a, ao := index(keys[i])
		b, bo := index(keys[j])
		if ao && bo {
			return a < b
		}
		return ao && !bo
	})
	var out bytes.Buffer
	out.WriteByte('{')
	n := 0
	for _, k := range keys {
		v, ok := o[k]
		if !ok {
			continue
		}
		if n > 0 {
			out.WriteByte(',')
		}
		n++
		out.Write(encode(k))
		out.WriteByte(':')
		out.Write(encode(v))
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}
func obj(v any) object {
	if o, ok := v.(object); ok {
		return o
	}
	o, _ := v.(map[string]any)
	return object(o)
}
func list(v any) []any  { a, _ := v.([]any); return a }
func text(v any) string { s, _ := v.(string); return s }
func first(v ...any) any {
	for _, x := range v {
		if truth(x) {
			return x
		}
	}
	return nil
}
func truth(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		return x != "0"
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	}
	return true
}
func number(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		n, _ := x.Int64()
		return n
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	}
	return 0
}
func encode(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)
	raw := bytes.TrimSuffix(b.Bytes(), []byte{'\n'})
	// JSON.stringify leaves U+2028/U+2029 literal. Respect escaped backslashes
	// so a client's six-character "\\u2028" string is not decoded as Unicode.
	if !bytes.Contains(raw, []byte(`\u202`)) {
		return raw
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) {
			if i+5 < len(raw) && raw[i+1] == 'u' && string(raw[i+2:i+5]) == "202" && (raw[i+5] == '8' || raw[i+5] == '9') {
				out = append(out, 0xe2, 0x80, 0xa8+raw[i+5]-'8')
				i += 5
				continue
			}
			out = append(out, raw[i], raw[i+1])
			i++
			continue
		}
		out = append(out, raw[i])
	}
	return out
}
func stringify(v any) string { return string(encode(v)) }

// Decode rejects duplicate members at every depth before conversion can hide
// them. Number tokens stay exact, and JSON embedded in tool strings stays text.
func Decode(raw []byte) (object, error) {
	if len(raw) > MaxBody || !utf8.Valid(raw) {
		return nil, ErrShape
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, err := decodeValue(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, ErrShape
	}
	o := obj(v)
	if o == nil {
		return nil, ErrShape
	}
	return o, nil
}
func decodeValue(d *json.Decoder, depth int) (any, error) {
	if depth > 64 {
		return nil, ErrShape
	}
	t, e := d.Token()
	if e != nil {
		return nil, ErrShape
	}
	switch t {
	case json.Delim('{'):
		o := object{}
		order := []string{}
		for d.More() {
			k, e := d.Token()
			s, ok := k.(string)
			if e != nil || !ok || s == orderKey {
				return nil, ErrShape
			}
			if _, ok = o[s]; ok {
				return nil, ErrShape
			}
			v, e := decodeValue(d, depth+1)
			if e != nil {
				return nil, e
			}
			o[s] = v
			order = append(order, s)
		}
		o[orderKey] = order
		_, e = d.Token()
		return o, e
	case json.Delim('['):
		a := []any{}
		for d.More() {
			v, e := decodeValue(d, depth+1)
			if e != nil {
				return nil, e
			}
			a = append(a, v)
		}
		_, e = d.Token()
		return a, e
	default:
		return t, nil
	}
}
func copyFields(dst, src object, keys ...string) {
	for _, k := range keys {
		if v, ok := src[k]; ok {
			dst[k] = v
		}
	}
}
func drop(o object, keys ...string) {
	for _, k := range keys {
		delete(o, k)
	}
}
func joinParts(v any, sep string, keys ...string) string {
	if s, ok := v.(string); ok {
		return s
	}
	a := []string{}
	for _, v := range list(v) {
		o := obj(v)
		for _, k := range keys {
			if s := text(o[k]); s != "" {
				a = append(a, s)
				break
			}
		}
	}
	return strings.Join(a, sep)
}
func id(prefix string) string { return prefix + strconv.FormatInt(time.Now().UnixMilli(), 10) }
func callID(v any, i, j int, name string) string {
	s := text(v)
	if s != "" {
		return s
	}
	s = fmt.Sprintf("call_msg%d_tc%d", i, j)
	if name != "" {
		s += "_" + name
	}
	return s
}
func validFormat(s string) bool        { return s == Chat || s == Responses || s == Messages }
func Clone(raw []byte) (object, error) { return Decode(raw) }

// Inspect performs the shared bounded ingress check without choosing a model.
func Inspect(raw []byte) (model string, stream bool, err error) {
	o, e := Decode(raw)
	if e != nil {
		return "", false, e
	}
	model = text(o["model"])
	if model == "" {
		return "", false, ErrShape
	}
	if v, ok := o["stream"]; ok {
		b, ok := v.(bool)
		if !ok {
			return "", false, ErrShape
		}
		stream = b
	}
	return model, stream, nil
}
