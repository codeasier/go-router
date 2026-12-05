// Package apierr renders gateway error envelopes that carry the request
// identifier allocated by internal/observability.
//
// Every writer keeps the byte shape it already had: an envelope is unchanged
// when the context carries no identifier, and gains exactly one "request_id"
// member — last inside the error object — when it does. Values are always
// JSON-escaped, so a code or message can never break the document.
package apierr

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/codeasier/go-router/internal/observability"
)

// Field is one member of a rendered object. Fields are written in the given
// order, so a body that clients already parse keeps its shape.
type Field struct {
	Key   string
	Value string
}

// Pair builds one member of a rendered object.
func Pair(key, value string) Field { return Field{Key: key, Value: value} }

// requestIDKey is the member every envelope gains when an identifier exists.
const requestIDKey = "request_id"

// Detail returns detail with request_id added when ctx carries an identifier.
// It serves writers that already build a map: encoding/json sorts map keys, so
// an absent identifier leaves the body byte-identical. The input map is never
// modified.
func Detail(ctx context.Context, detail map[string]string) map[string]string {
	id := observability.RequestID(ctx)
	if id == "" {
		return detail
	}
	out := make(map[string]string, len(detail)+1)
	for k, v := range detail {
		out[k] = v
	}
	out[requestIDKey] = id
	return out
}

// Object renders {"error":{...}} with request_id appended inside the error
// object when ctx carries an identifier.
func Object(ctx context.Context, fields ...Field) []byte {
	var b bytes.Buffer
	b.WriteString(`{"error":`)
	writeObject(&b, observability.RequestID(ctx), fields)
	b.WriteByte('}')
	return b.Bytes()
}

// Flat renders {"k":"v",...} for a frame that has no error object, with
// request_id appended when ctx carries an identifier.
func Flat(ctx context.Context, fields ...Field) []byte {
	var b bytes.Buffer
	writeObject(&b, observability.RequestID(ctx), fields)
	return b.Bytes()
}

// Frame renders one server-sent event frame: "event: <event>\ndata: <data>\n\n".
func Frame(event string, data []byte) []byte {
	var b bytes.Buffer
	b.WriteString("event: ")
	b.WriteString(event)
	b.WriteString("\ndata: ")
	b.Write(data)
	b.WriteString("\n\n")
	return b.Bytes()
}

// Data renders one server-sent data frame without an event name:
// "data: <data>\n\n".
func Data(data []byte) []byte {
	var b bytes.Buffer
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	return b.Bytes()
}

func writeObject(b *bytes.Buffer, id string, fields []Field) {
	b.WriteByte('{')
	explicit := false
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		writeString(b, f.Key)
		b.WriteByte(':')
		writeString(b, f.Value)
		if f.Key == requestIDKey {
			explicit = true
		}
	}
	if id != "" && !explicit {
		if len(fields) > 0 {
			b.WriteByte(',')
		}
		writeString(b, requestIDKey)
		b.WriteByte(':')
		writeString(b, id)
	}
	b.WriteByte('}')
}

func writeString(b *bytes.Buffer, s string) {
	quoted, err := json.Marshal(s)
	if err != nil {
		// A Go string always marshals; keep a valid document if that changes.
		quoted = []byte(`""`)
	}
	b.Write(quoted)
}
