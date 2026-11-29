// Package cursorrequest runs one explicitly selected, text-only Cursor turn on
// a caller-supplied session. It has no built-in transport or authentication.
package cursorrequest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/codeasier/go-router/internal/cursorwire"
)

var (
	ErrRequest = errors.New("unsupported cursor text request")
	ErrSession = errors.New("cursor text session failed")
	ErrReply   = errors.New("unsupported or incomplete cursor text reply")
)

// Selection must come from the resolver, never directly from the request body.
type Selection struct{ Provider, ConnectionProvider, Model string }

// Open sends exactly one run frame and returns the successful response stream.
// The caller must bind the destination, authorize the session and check status
// before returning. Open must honor ctx and Close must unblock a concurrent Read.
type Open func(ctx context.Context, frame []byte) (io.ReadCloser, error)

const maxBody = 1 << 20
const maxMessages = 256

func object(raw []byte, keys ...string) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	t, e := d.Token()
	if e != nil || t != json.Delim('{') {
		return nil, false
	}
	m := make(map[string]json.RawMessage, len(keys))
	for d.More() {
		t, e = d.Token()
		k, ok := t.(string)
		if e != nil || !ok {
			return nil, false
		}
		valid := false
		for _, s := range keys {
			if k == s {
				valid = true
				break
			}
		}
		if !valid || m[k] != nil {
			return nil, false
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, false
		}
		m[k] = v
	}
	t, e = d.Token()
	if e != nil || t != json.Delim('}') {
		return nil, false
	}
	if _, e = d.Token(); e != io.EOF {
		return nil, false
	}
	return m, true
}

type message struct{ role, text string }

func text(raw []byte) (string, bool) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func project(s Selection, body []byte) ([]message, error) {
	if s.Provider != "cursor" || s.ConnectionProvider != "cursor" || s.Model == "" || len(s.Model) > 256 || s.Model == "default" || s.Model == "auto" || strings.IndexFunc(s.Model, func(r rune) bool { return r < '!' || r > '~' }) != -1 || len(body) > maxBody || !utf8.Valid(body) {
		return nil, ErrRequest
	}
	obj, ok := object(body, "messages", "model", "stream")
	if !ok {
		return nil, ErrRequest
	}
	model, ok := text(obj["model"])
	if !ok || model != s.Model {
		return nil, ErrRequest
	}
	if b := obj["stream"]; b != nil && string(b) != "false" && string(b) != "true" {
		return nil, ErrRequest
	}
	d := json.NewDecoder(bytes.NewReader(obj["messages"]))
	t, err := d.Token()
	if err != nil || t != json.Delim('[') {
		return nil, ErrRequest
	}
	var v []message
	for d.More() {
		if len(v) >= maxMessages {
			return nil, ErrRequest
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			return nil, ErrRequest
		}
		o, ok := object(raw, "role", "content")
		if !ok {
			return nil, ErrRequest
		}
		role, ok := text(o["role"])
		if !ok {
			return nil, ErrRequest
		}
		content, ok := text(o["content"])
		if !ok || content == "" {
			return nil, ErrRequest
		}
		switch role {
		case "system":
			role = "user"
			content = "[System Instructions]\n" + content
		case "user", "assistant":
		default:
			return nil, ErrRequest
		}
		v = append(v, message{role, content})
	}
	t, err = d.Token()
	if err != nil || t != json.Delim(']') || len(v) == 0 || v[len(v)-1].role != "user" {
		return nil, ErrRequest
	}
	return v, nil
}

func field(n byte, data []byte) []byte {
	p := binary.AppendUvarint([]byte{n<<3 | 2}, uint64(len(data)))
	return append(p, data...)
}

// The per-turn UUID identifies a message, not a user, machine or credential.
func randomID() string {
	var raw [16]byte
	rand.Read(raw[:])
	raw[6] = raw[6]&15 | 64
	raw[8] = raw[8]&63 | 128
	b := hex.EncodeToString(raw[:])
	return b[:8] + "-" + b[8:12] + "-" + b[12:16] + "-" + b[16:20] + "-" + b[20:]
}

func runFrame(v []message, model, id string) ([]byte, error) {
	m := v[len(v)-1]
	current := bytes.Join([][]byte{field(1, []byte(m.text)), field(2, []byte(id)), field(3, nil), {4 << 3, 1}}, nil)
	action := field(1, current)
	var history []byte
	for _, item := range v[:len(v)-1] {
		role := byte(1)
		if item.role == "assistant" {
			role = 2
		}
		history = append(history, field(1, field(role, field(1, field(1, field(1, []byte(item.text))))))...)
	}
	if len(history) > 0 {
		action = append(action, field(7, history)...)
	}
	modelID := []byte(model)
	details := bytes.Join([][]byte{field(1, modelID), field(3, modelID), field(4, modelID)}, nil)
	run := bytes.Join([][]byte{field(1, nil), field(2, field(1, action)), field(3, details), field(9, field(1, modelID))}, nil)
	return cursorwire.EncodeData(field(1, run))
}

// RunText invokes a bound session once. emit receives only visible text and
// should return promptly or observe ctx. A nil result means an explicit end of
// a nonempty turn, not merely EOF. Its caller chooses SSE or aggregation.
func RunText(ctx context.Context, s Selection, body []byte, open Open, emit func(string) error) error {
	if ctx == nil || open == nil || emit == nil {
		return ErrRequest
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	v, err := project(s, body)
	if err != nil {
		return err
	}
	frame, err := runFrame(v, s.Model, randomID())
	if err != nil {
		return ErrRequest
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	stream, err := open(ctx, frame)
	if stream != nil {
		closed := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { _ = stream.Close(); close(closed) })
		defer func() {
			if stop() {
				_ = stream.Close()
			} else {
				<-closed
			}
		}()
	}
	if e := ctx.Err(); e != nil {
		return e
	}
	if err != nil || stream == nil {
		return ErrSession
	}
	return consume(ctx, stream, emit)
}
