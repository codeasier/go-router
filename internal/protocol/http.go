package protocol

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/codeasier/go-router/internal/apierr"
)

func FormatForPath(p string) string {
	switch p {
	case "/v1/chat/completions":
		return Chat
	case "/v1/responses":
		return Responses
	case "/v1/messages":
		return Messages
	}
	return ""
}
func Path(format string) string {
	switch format {
	case Chat:
		return "/v1/chat/completions"
	case Responses:
		return "/v1/responses"
	case Messages:
		return "/v1/messages"
	}
	return ""
}

// Wrap adds the other two client formats to an existing immutable provider
// route. Native validation, credential binding, executor, journal and one-shot
// dispatch stay inside next. It never sends a network request of its own.
func Wrap(provider, model, target string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		source := FormatForPath(r.URL.EscapedPath())
		if source == "" || source == target || r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || len(r.Header.Values("Content-Type")) != 1 || media != "application/json" || r.URL.RawQuery != "" || r.URL.ForceQuery {
			conversionFailure(w, r.Context(), 400)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
		if err != nil {
			conversionFailure(w, r.Context(), 400)
			return
		}
		b, err := Decode(raw)
		if err != nil {
			conversionFailure(w, r.Context(), 400)
			return
		}
		if err = checkRouting(b); err != nil {
			conversionFailure(w, r.Context(), 400)
			return
		}
		id := text(b["model"])
		if id != model && id != provider+"/"+model {
			conversionFailure(w, r.Context(), 404)
			return
		}
		stream := b["stream"] == true
		codec, body, err := Prepare(r.Context(), Options{Provider: provider, Model: model, Source: source, Target: target, Stream: stream, TranslateOnly: true}, raw)
		if err != nil {
			conversionFailure(w, r.Context(), 400)
			return
		}
		if provider == "trae" || provider == "trae-enterprise" || provider == "antigravity" {
			body, err = ProjectText(body)
			if err != nil {
				conversionFailure(w, r.Context(), 400)
				return
			}
		}
		clone := r.Clone(r.Context())
		url := *r.URL
		clone.URL = &url
		clone.URL.Path = Path(target)
		clone.URL.RawPath = ""
		clone.Body = io.NopCloser(bytes.NewReader(body))
		clone.ContentLength = int64(len(body))
		clone.GetBody = nil
		writer := &convertWriter{parent: w, header: make(http.Header), codec: codec, ctx: r.Context(), target: target, streaming: stream}
		next.ServeHTTP(writer, clone)
		writer.finish()
	})
}
func checkRouting(b object) error {
	for _, k := range []string{"provider", "account", "connection", "endpoint", "baseURL", "url", "headers", "credentials", "api_key", "access_token", "providerSpecificData"} {
		if _, ok := b[k]; ok {
			return ErrShape
		}
	}
	return nil
}
func conversionFailure(w http.ResponseWriter, ctx context.Context, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(apierr.Object(ctx, apierr.Pair("type", "invalid_request_error"), apierr.Pair("message", "protocol conversion failed")))
}

type convertWriter struct {
	parent                       http.ResponseWriter
	header                       http.Header
	codec                        *Converter
	ctx                          context.Context
	target                       string
	status                       int
	streaming, started, terminal bool
	buffer                       bytes.Buffer
	err                          error
	total                        int
}

func (w *convertWriter) Header() http.Header         { return w.header }
func (w *convertWriter) Unwrap() http.ResponseWriter { return w.parent }
func (w *convertWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
		if code >= 400 {
			for k, v := range w.header {
				w.parent.Header()[k] = v
			}
			w.parent.WriteHeader(code)
			w.started = true
		}
	}
}
func (w *convertWriter) send(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if !w.started {
		for k, v := range w.header {
			w.parent.Header()[k] = v
		}
		w.parent.Header().Del("Content-Length")
		w.parent.Header().Set("Content-Type", "text/event-stream")
		w.parent.WriteHeader(200)
		w.started = true
	}
	_, err := w.parent.Write(data)
	return err
}
func (w *convertWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if w.status == 0 {
		w.status = 200
	}
	if w.status >= 400 {
		return w.parent.Write(p)
	}
	w.total += len(p)
	if w.total > 16<<20 {
		w.err = ErrShape
		return 0, w.err
	}
	w.buffer.Write(p)
	if !w.streaming || !strings.HasPrefix(w.header.Get("Content-Type"), "text/event-stream") {
		return len(p), nil
	}
	for {
		data := w.buffer.Bytes()
		index := bytes.Index(data, []byte("\n\n"))
		width := 2
		if crlf := bytes.Index(data, []byte("\r\n\r\n")); crlf >= 0 && (index < 0 || crlf < index) {
			index, width = crlf, 4
		}
		if index < 0 {
			if len(data) > 128<<10 {
				w.err = ErrShape
				return 0, w.err
			}
			break
		}
		frame := append([]byte(nil), data[:index+width]...)
		w.buffer.Next(index + width)
		terminal := terminalFrame(frame, w.target)
		if w.terminal && bytes.Contains(frame, []byte("data: [DONE]")) {
			continue
		}
		out, err := w.codec.Event(w.ctx, frame, terminal)
		if err == nil {
			err = w.send(out)
		}
		if err != nil {
			w.err = err
			return 0, err
		}
		if terminal {
			w.terminal = true
		}
	}
	return len(p), nil
}
func (w *convertWriter) Flush() { _ = w.FlushError() }
func (w *convertWriter) FlushError() error {
	if w.err != nil {
		return w.err
	}
	if !w.started {
		return nil
	}
	return http.NewResponseController(w.parent).Flush()
}
func (w *convertWriter) finish() {
	if w.status >= 400 {
		if !w.started && w.buffer.Len() > 0 {
			w.parent.WriteHeader(w.status)
			_, _ = w.parent.Write(w.buffer.Bytes())
		}
		return
	}
	if w.err != nil || w.ctx.Err() != nil {
		if !w.started {
			conversionFailure(w.parent, w.ctx, 502)
		} else {
			panic(http.ErrAbortHandler)
		}
		return
	}
	if w.streaming {
		if !w.terminal {
			if !w.started {
				conversionFailure(w.parent, w.ctx, 502)
			} else {
				panic(http.ErrAbortHandler)
			}
		}
		return
	}
	raw, err := w.codec.JSON(w.ctx, w.buffer.Bytes(), strings.HasPrefix(w.header.Get("Content-Type"), "text/event-stream"))
	if err != nil {
		conversionFailure(w.parent, w.ctx, 502)
		return
	}
	for k, v := range w.header {
		w.parent.Header()[k] = v
	}
	w.parent.Header().Set("Content-Type", "application/json")
	w.parent.Header().Del("Content-Length")
	_, _ = w.parent.Write(raw)
}
func terminalFrame(frame []byte, target string) bool {
	if target == Chat {
		return bytes.Contains(frame, []byte("data: [DONE]"))
	}
	for _, line := range strings.Split(string(frame), "\n") {
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		b, err := Decode([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))))
		if err != nil {
			continue
		}
		kind := text(b["type"])
		return target == Messages && kind == "message_stop" || target == Responses && (kind == "response.completed" || kind == "response.done" || kind == "response.incomplete")
	}
	return false
}
