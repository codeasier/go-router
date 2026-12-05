package antigravityflight

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/codeasier/go-router/internal/apierr"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/chatwire"
	"github.com/codeasier/go-router/internal/dispatcher"
	"github.com/codeasier/go-router/internal/protocol"
)

// Exchange opens one authorized streaming response. Its trusted implementation
// must honor ctx during setup; Close must unblock reads. No URL, authorization,
// transport headers, redirects, accounts, project/IDE identity or retry policy
// can be supplied by the HTTP caller. No production implementation is provided.
type Exchange func(ctx context.Context, model string, contentsJSON []byte) (io.ReadCloser, error)

// New constructs an unregistered, single-model handler for a trusted, local
// listener. journal must be an already opened operator-owned durable journal.
func New(model, connection string, journal *attemptlog.Journal, exchange Exchange) (http.Handler, error) {
	if model != "gemini-pro-agent" || journal == nil || exchange == nil || !attemptlog.ValidRouteIDs("antigravity", model, connection) {
		return nil, errors.New("unavailable Antigravity flight")
	}
	return protocol.Wrap("antigravity", model, protocol.Chat, handlerWithLog(model, connection, journal, exchange)), nil
}

func handlerWithLog(model, connection string, log dispatcher.Log, exchange Exchange) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			fail(w, r.Context(), 405)
			return
		}
		media, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if e != nil || len(r.Header.Values("Content-Type")) != 1 || media != "application/json" || r.URL.RawQuery != "" || r.URL.ForceQuery || len(r.Header.Values("Content-Encoding")) != 0 {
			fail(w, r.Context(), 400)
			return
		}
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
		if e != nil {
			fail(w, r.Context(), 400)
			return
		}
		body, stream, e := prepare(raw, model)
		if e != nil {
			fail(w, r.Context(), 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if r.Context().Err() != nil {
			return
		}
		if ctx.Err() != nil {
			fail(w, r.Context(), http.StatusServiceUnavailable)
			return
		}
		var nonce [16]byte
		rand.Read(nonce[:])
		id := hex.EncodeToString(nonce[:])
		attempt, err := dispatcher.Begin(ctx, log, attemptlog.Intent{RequestID: id, AttemptID: id, Provider: "antigravity", Model: model, ConnectionID: connection, Operation: "chat", BodyDigest: sha256.Sum256(body)})
		if err != nil {
			fail(w, r.Context(), http.StatusServiceUnavailable)
			return
		}
		defer attempt.EndHTTP()
		// The blocking durable write can outlive the local deadline. Do not
		// dispatch or let a live caller receive net/http's implicit 200.
		if r.Context().Err() != nil {
			return
		}
		if err != nil || ctx.Err() != nil {
			fail(w, r.Context(), http.StatusServiceUnavailable)
			return
		}
		rc, e := attempt.Exchange(func(ctx context.Context) (io.ReadCloser, error) { return exchange(ctx, model, body) })
		if e != nil || rc == nil {
			if rc != nil {
				_ = rc.Close()
			}
			if r.Context().Err() == nil {
				code := http.StatusBadGateway
				// Only a directly returned, pre-stream observation may
				// classify the failure. Do not walk wrappers or infer
				// a status from a stream, arbitrary error, or timeout.
				if rejection, ok := e.(exchangeFailure); ok && rc == nil && ctx.Err() == nil {
					code = rejection.code
				}
				fail(w, r.Context(), code)
			}
			return
		}
		closeBody := sync.OnceFunc(func() { _ = rc.Close() })
		stop := context.AfterFunc(ctx, closeBody)
		defer func() { stop(); closeBody() }()
		meta := map[string]any{"id": "chatcmpl-" + id, "model": model, "created": time.Now().Unix(), "object": "chat.completion.chunk"}
		event := func(delta map[string]string, finish any, n *counts) bool {
			meta["choices"] = []any{map[string]any{"delta": delta, "index": 0, "finish_reason": finish}}
			if finish != nil {
				meta["usage"] = n
			}
			b, e := json.Marshal(meta)
			if e != nil {
				return false
			}
			if _, e = fmt.Fprintf(w, "data: %s\n\n", b); e != nil {
				return false
			}
			return http.NewResponseController(w).Flush() == nil
		}
		remaining := 4 << 20
		reader := bufio.NewReaderSize(rc, chatwire.MaxEvent)
		budget := 4096
		started := false
		var text strings.Builder
		var last *counts
		for ctx.Err() == nil {
			ev, ok := chatwire.NextEvent(reader, &remaining)
			if !ok || ev.Error {
				break
			}
			budget--
			if budget < 0 {
				break
			}
			if !ev.HasData {
				continue
			}
			f, e := readFrame(ev.Data)
			if e != nil || ctx.Err() != nil {
				break
			}
			budget -= len(f.text)
			if budget < 0 {
				break
			}
			if f.observed {
				last = f.usage
			}
			if stream && !started {
				w.Header().Set("Content-Type", "text/event-stream")
				started = true
				if !event(map[string]string{"role": "assistant"}, nil, nil) {
					return
				}
			}
			for _, s := range f.text {
				if stream {
					if !event(map[string]string{"content": s}, nil, nil) {
						return
					}
				} else {
					text.WriteString(s)
				}
			}
			if f.finish != "" {
				// This is provider terminal evidence, independently of delivery.
				var observed *attemptlog.Usage
				if last != nil {
					observed = &attemptlog.Usage{InputTokens: &last.Prompt, OutputTokens: &last.Completion, TotalTokens: &last.Total}
				}
				attempt.Completed(observed)
				if stream {
					if event(map[string]string{}, f.finish, last) {
						_, _ = io.WriteString(w, "data: [DONE]\n\n")
					}
				} else {
					w.Header().Set("Content-Type", "application/json")
					meta["object"] = "chat.completion"
					meta["choices"] = []any{map[string]any{"message": map[string]string{"role": "assistant", "content": text.String()}, "index": 0, "finish_reason": f.finish}}
					meta["usage"] = last
					_ = json.NewEncoder(w).Encode(meta)
				}
				return
			}
		}
		if r.Context().Err() != nil {
			return
		}
		if !started {
			fail(w, r.Context(), 502)
		} else {
			_, _ = w.Write(apierr.Frame("error", apierr.Object(r.Context(), apierr.Pair("message", "upstream response interrupted"))))
		}
	})
}
func fail(w http.ResponseWriter, ctx context.Context, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(apierr.Object(ctx, apierr.Pair("message", "request could not be completed")))
}
