// Package antigravityimage implements an isolated single-flight synchronous
// PNG generation handler. It does not register a provider or authenticate one.
package antigravityimage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/codeasier/go-router/internal/apierr"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/dispatcher"
)

const (
	nativeModel = "gemini-3.1-flash-image"
	PublicModel = "antigravity/" + nativeModel
	maxRequest  = 32 << 10 // Preserve the original bound for text-only calls.
	maxReply    = 4 << 20
)

// Exchange is an operator-injected synchronous executor boundary. It receives
// the aspect-suffixed native model and image-adapter request body, but no
// client headers, URL or credentials. It must perform at most one authorized
// exchange, honor ctx and return a body whose Close unblocks Read. No default
// executor/HTTP transport, redirects, identity, retry or provider URL exist.
type Exchange func(ctx context.Context, model string, body []byte) (io.ReadCloser, error)

// Receipt counts validated output images and complete images written to the
// HTTP writer, not acknowledgement by a remote client or billable units.
// Binary mode intentionally writes only the first output. No inferred tokens.
type Receipt struct {
	AttemptID         string
	Observed, Written int
}

// New requires a durable journal. The listener, authentication and any trusted
// exchange are the caller's responsibility. observe is optional; if supplied
// it must be nonblocking, concurrency-safe, and must not treat counts as usage.
func New(connection string, journal *attemptlog.Journal, exchange Exchange, observe func(Receipt)) (http.Handler, error) {
	if journal == nil || exchange == nil || !attemptlog.ValidRouteIDs("antigravity", PublicModel, connection) {
		return nil, errors.New("invalid image flight configuration")
	}
	return flightWithLog(connection, journal, exchange, observe, 45*time.Second), nil
}

func flightWithLog(connection string, log dispatcher.Log, exchange Exchange, observe func(Receipt), timeout time.Duration) http.Handler {
	slots := make(chan struct{}, 2)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/generations" || r.URL.EscapedPath() != r.URL.Path {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			reject(w, r.Context(), 405)
			return
		}
		binary := r.URL.RawQuery == "response_format=binary"
		ct, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if (!binary && (r.URL.RawQuery != "" || r.URL.ForceQuery)) || strings.Contains(strings.ToLower(strings.Join(r.Header.Values("Accept"), ",")), "text/event-stream") || len(r.Header.Values("Content-Type")) != 1 || ct != "application/json" || e != nil || len(r.Header.Values("Content-Encoding")) != 0 {
			reject(w, r.Context(), 400)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			reject(w, r.Context(), 503)
			return
		}
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, maxReferenceRequest))
		if e != nil {
			reject(w, r.Context(), 400)
			return
		}
		model, body, e := prepare(raw)
		if e != nil {
			reject(w, r.Context(), 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		if ctx.Err() != nil {
			reject(w, r.Context(), 503)
			return
		}
		var nonce [16]byte
		rand.Read(nonce[:])
		id := hex.EncodeToString(nonce[:])
		digest := sha256.New()
		io.WriteString(digest, model+"\x00")
		digest.Write(body)
		var sum [32]byte
		copy(sum[:], digest.Sum(nil))
		attempt, err := dispatcher.Begin(ctx, log, attemptlog.Intent{RequestID: id, AttemptID: id, Provider: "antigravity", Model: PublicModel, ConnectionID: connection, Operation: "image.generate", BodyDigest: sum})
		if err != nil {
			reject(w, r.Context(), 503)
			return
		}
		defer attempt.EndHTTP()
		if ctx.Err() != nil {
			reject(w, r.Context(), 503)
			return
		}
		rc, e := attempt.Exchange(func(ctx context.Context) (io.ReadCloser, error) { return exchange(ctx, model, body) })
		if e != nil || rc == nil {
			if rc != nil {
				_ = rc.Close()
			}
			reject(w, r.Context(), 502)
			return
		}
		closeBody := sync.OnceFunc(func() { _ = rc.Close() })
		stop := context.AfterFunc(ctx, closeBody)
		defer func() { stop(); closeBody() }()
		raw, e = io.ReadAll(io.LimitReader(rc, maxReply+1))
		closeBody()
		if e != nil || len(raw) > maxReply || ctx.Err() != nil {
			reject(w, r.Context(), 502)
			return
		}
		images, e := project(raw)
		if e != nil || ctx.Err() != nil {
			reject(w, r.Context(), 502)
			return
		}
		attempt.Completed(nil)
		var output []byte
		written := len(images)
		if binary {
			output = images[0]
			written = 1
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Disposition", `inline; filename="image.png"`)
		} else {
			type row struct {
				Data []byte `json:"b64_json"`
			}
			rows := make([]row, 0, len(images))
			for _, image := range images {
				rows = append(rows, row{image})
			}
			output, _ = json.Marshal(struct {
				Created int64 `json:"created"`
				Data    []row `json:"data"`
			}{time.Now().Unix(), rows})
			w.Header().Set("Content-Type", "application/json")
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		n, e := w.Write(output)
		if e != nil || n != len(output) {
			written = 0
		}
		if observe != nil {
			observe(Receipt{id, len(images), written})
		}
	})
}
func reject(w http.ResponseWriter, ctx context.Context, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(apierr.Object(ctx, apierr.Pair("message", "image request could not be completed")))
}
