package traeflight

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/codeasier/go-router/internal/apierr"
)

const maxEvent = 1 << 20

var errStream = errors.New("incomplete Trae stream")

type completion struct {
	ID      string           `json:"id"`
	Object  string           `json:"object"`
	Created int64            `json:"created"`
	Model   string           `json:"model"`
	Choices []map[string]any `json:"choices"`
	Usage   *map[string]any  `json:"usage,omitempty"`
}

func optionalUsage(u map[string]any) *map[string]any {
	if u == nil {
		return nil
	}
	return &u
}

func serveEvents(ctx context.Context, w http.ResponseWriter, body io.Reader, decode decoder, model, id string, stream bool) bool {
	sent := false
	stamp := time.Now().Unix()
	usage := map[string]any(nil)
	var text, thought strings.Builder
	set := func(c completion) error {
		if !sent {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			sent = true
		}
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	}
	chunk := func(delta map[string]any, finish any, stats map[string]any) error {
		return set(completion{id, "chat.completion.chunk", stamp, model, []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}, optionalUsage(stats)})
	}
	start := func() error {
		if !stream || sent {
			return nil
		}
		return chunk(map[string]any{"role": "assistant"}, nil, nil)
	}
	terminal := false
	status := 502
	err := frames(ctx, body, func(name string, b []byte) error {
		e, err := decode(name, b)
		if err != nil {
			return errStream
		}
		switch e.kind {
		case "error":
			if e.status >= 400 && e.status <= 599 {
				status = e.status
			}
			return errStream
		case "usage":
			usage = e.usage
		case "delta":
			// A text-only route never discards an unexpected tool call as plain text.
			if e.tools {
				return errStream
			}
			if e.text == "" && e.thought == "" {
				return nil
			}
			if stream {
				if err := start(); err != nil {
					return err
				}
				out := map[string]any{}
				if e.text != "" {
					out["content"] = e.text
				}
				if e.thought != "" {
					out["reasoning_content"] = e.thought
				}
				return chunk(out, nil, nil)
			}
			text.WriteString(e.text)
			thought.WriteString(e.thought)
		case "done":
			finish := e.finish
			switch finish {
			case "":
				finish = "stop"
			// network_error is a provider-declared terminal. An actual
			// transport read error or premature EOF still fails below.
			case "stop", "length", "content_filter", "network_error":
			default:
				return errStream
			}
			if stream {
				if err := start(); err != nil {
					return err
				}
				if err := chunk(map[string]any{}, finish, usage); err != nil {
					return err
				}
				if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
					return err
				}
				if err := http.NewResponseController(w).Flush(); err != nil {
					return err
				}
			} else {
				message := map[string]any{"role": "assistant", "content": text.String()}
				if thought.Len() > 0 {
					message["reasoning_content"] = thought.String()
				}
				w.Header().Set("Content-Type", "application/json")
				err := json.NewEncoder(w).Encode(completion{id, "chat.completion", stamp, model, []map[string]any{{"index": 0, "message": message, "finish_reason": finish}}, optionalUsage(usage)})
				if err != nil {
					return err
				}
			}
			terminal = true
			return io.EOF
		}
		return nil
	})
	if terminal && errors.Is(err, io.EOF) {
		return true
	}
	if ctx.Err() != nil && sent {
		return false
	}
	if !sent {
		fail(w, ctx, status)
		return false
	}
	// The HTTP success status cannot be replaced after a streamed chunk. End
	// with a recognizable error, not a successful finish or [DONE].
	_, _ = w.Write(apierr.Data(apierr.Object(ctx, apierr.Pair("type", "api_error"), apierr.Pair("message", "Trae stream not completed"))))
	_ = http.NewResponseController(w).Flush()
	return false
}

func frames(ctx context.Context, r io.Reader, emit func(string, []byte) error) error {
	lr := &io.LimitedReader{R: r, N: maxResponse + 1}
	s := bufio.NewScanner(lr)
	s.Buffer(make([]byte, 4096), maxEvent+2)
	name := ""
	var data bytes.Buffer
	lines := 0
	atStart := true
	for s.Scan() {
		if ctx.Err() != nil || lr.N == 0 {
			return errStream
		}
		line := s.Bytes()
		if len(line) > maxEvent || !utf8.Valid(line) {
			return errStream
		}
		if atStart {
			// Match the pinned UTF-8 TextDecoder: a single initial BOM is
			// an encoding signature, not part of the first SSE field name.
			line = bytes.TrimPrefix(line, []byte("\ufeff"))
			atStart = false
		}
		if len(line) == 0 {
			if lines > 0 {
				b := data.Bytes()
				if !bytes.Equal(b, []byte("[DONE]")) && !json.Valid(b) {
					return errStream
				}
				if err := emit(name, b); err != nil {
					return err
				}
			}
			name = ""
			data.Reset()
			lines = 0
			continue
		}
		k, v, _ := bytes.Cut(line, []byte(":"))
		v = bytes.TrimPrefix(v, []byte(" "))
		switch string(k) {
		case "event":
			if len(v) > 128 {
				return errStream
			}
			name = string(v)
		case "data":
			if data.Len()+len(v)+1 > maxEvent {
				return errStream
			}
			if lines > 0 {
				data.WriteByte('\n')
			}
			lines++
			data.Write(v)
		}
	}
	return errStream // strict explicit framed terminal; EOF is not completion.
}
