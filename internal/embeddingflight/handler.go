// Package embeddingflight provides an isolated, unregistered HTTP handler for
// one operator-approved custom embedding node. It has no default destination.
package embeddingflight

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/codeasier/go-router/internal/apierr"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/catalog"
	"github.com/codeasier/go-router/internal/chatwire"
	"github.com/codeasier/go-router/internal/dispatcher"
	"github.com/codeasier/go-router/internal/embeddingwire"
	"github.com/codeasier/go-router/internal/netpolicy"
	"github.com/codeasier/go-router/internal/observability"
)

// Route describes one exact public model and one upstream mapping, not a
// directory of destinations exposed to callers. No auth material in its IDs.
type Route struct {
	Provider, Model, ConnectionID string
	UpstreamModel, BaseURL        string
	// AllowPrivateUpstream permits a loopback, private, link-local, shared,
	// reserved or multicast upstream. It exists for local development and
	// tests; the default refuses every non-public destination.
	AllowPrivateUpstream bool
}

type flight struct {
	provider, model, connection, upstream, endpoint, bearer string
	deadline                                                time.Duration
	transport                                               http.RoundTripper
	record                                                  func(attemptlog.Intent) error
	settle                                                  func(string, attemptlog.Outcome) error
	usage                                                   func(string, chatwire.Usage)
	slots                                                   chan struct{}
}

func (*flight) String() string     { return "isolated embedding flight (redacted)" }
func (f *flight) GoString() string { return f.String() }

var (
	dnsLabel  = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	segment   = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
	keySyntax = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
	errConfig = errors.New("invalid isolated embedding configuration")
)

// New binds one operator-provided HTTP transport. Callers must configure TLS
// and any egress policy up front and leave them immutable. The caller owns and closes
// the journal/transport. No HTTP client, proxy, credentials or URL are sourced
// from the environment. Authorization of the target/its network is external.
// observe, if set, receives only exact provider usage and a local attempt ID;
// it must be concurrency-safe and nonblocking. It is not durable settlement.
func New(r Route, bearer string, transport *http.Transport, log *attemptlog.Journal, deadline time.Duration, observe func(string, chatwire.Usage)) (http.Handler, error) {
	if log == nil || transport == nil || transport.Proxy != nil ||
		(transport.TLSClientConfig != nil && transport.TLSClientConfig.InsecureSkipVerify) || deadline <= 0 || len(bearer) == 0 || len(bearer) > 8192 || !keySyntax.MatchString(bearer) {
		return nil, errConfig
	}
	custom := false
	for _, p := range []string{"custom-embedding-", "openai-compatible-"} {
		if strings.HasPrefix(r.Provider, p) && len(r.Provider) > len(p) {
			custom = true
		}
	}
	if !custom {
		return nil, errConfig
	}
	models := []catalog.ModelSpec{{ID: r.Model}}
	if r.UpstreamModel != r.Model {
		models = append(models, catalog.ModelSpec{ID: r.UpstreamModel})
	}
	_, err := catalog.New([]catalog.ProviderSpec{{ID: r.Provider, Transport: "embedding", Models: models}})
	model := r.Provider + "/" + r.Model
	if err != nil || !attemptlog.ValidRouteIDs(r.Provider, model, r.ConnectionID) ||
		!attemptlog.ValidRouteIDs(r.Provider, r.UpstreamModel, r.ConnectionID) ||
		strings.Contains(model, bearer) || strings.Contains(r.ConnectionID, bearer) || strings.Contains(r.UpstreamModel, bearer) {
		return nil, errConfig
	}
	ep, ok := endpoint(r.BaseURL)
	if !ok {
		return nil, errConfig
	}
	// The endpoint is operator-supplied, so its destination must be permitted.
	// A transport injected by the caller still owns dial-time enforcement.
	if err := (netpolicy.Policy{AllowPrivate: r.AllowPrivateUpstream}).CheckBaseURL(ep); err != nil {
		return nil, err
	}
	return &flight{
		provider: r.Provider, model: model, connection: r.ConnectionID, upstream: r.UpstreamModel,
		endpoint: ep, bearer: bearer, transport: transport, record: log.RecordIntent, settle: log.RecordOutcome,
		deadline: deadline, usage: observe, slots: make(chan struct{}, 16),
	}, nil
}

func (f *flight) RecordIntent(in attemptlog.Intent) error               { return f.record(in) }
func (f *flight) RecordOutcome(id string, out attemptlog.Outcome) error { return f.settle(id, out) }

// Use the pinned custom adapter's trailing slash / embeddings normalization,
// only on explicit unambiguous HTTPS operator URLs. Never infer a provider.
func endpoint(raw string) (string, bool) {
	if len(raw) > 2048 || !strings.HasPrefix(raw, "https://") || strings.ContainsAny(raw, "%?#\\") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawPath != "" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	h := u.Hostname()
	if ip, err := netip.ParseAddr(h); err == nil {
		if ip.Zone() != "" || strings.HasPrefix(u.Host, "[") != ip.Is6() {
			return "", false
		}
	} else {
		if strings.HasPrefix(u.Host, "[") || len(h) > 253 {
			return "", false
		}
		for _, v := range strings.Split(h, ".") {
			if !dnsLabel.MatchString(v) {
				return "", false
			}
		}
	}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return "", false
		}
	}
	path := strings.TrimSuffix(u.Path, "/")
	if path != "" {
		for _, v := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
			if !segment.MatchString(v) || v == "." || v == ".." {
				return "", false
			}
		}
	}
	u.Path = strings.TrimSuffix(path, "/embeddings") + "/embeddings"
	return u.String(), true
}

func jsonMedia(h http.Header) bool {
	values := h.Values("Content-Type")
	if len(values) != 1 {
		return false
	}
	mt, _, err := mime.ParseMediaType(values[0])
	return err == nil && mt == "application/json"
}

func failure(w http.ResponseWriter, ctx context.Context, status int, message string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": apierr.Detail(ctx, map[string]string{"message": message})})
}

func (f *flight) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if stop(w, r.Context()) {
		return
	}
	if r.URL.EscapedPath() != "/v1/embeddings" {
		failure(w, r.Context(), 404, "unknown route")
		return
	}
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		failure(w, r.Context(), 405, "method not allowed")
		return
	}
	if r.URL.ForceQuery || r.URL.RawQuery != "" || !jsonMedia(r.Header) || len(r.Header.Values("Content-Encoding")) != 0 || r.Body == nil {
		failure(w, r.Context(), 400, "invalid embedding request")
		return
	}
	select {
	case f.slots <- struct{}{}:
		defer func() { <-f.slots }()
	default:
		failure(w, r.Context(), 503, "embedding capacity reached")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, embeddingwire.MaxRequest))
	if err != nil {
		var size *http.MaxBytesError
		if errors.As(err, &size) {
			failure(w, r.Context(), 413, "embedding request too large")
		} else {
			failure(w, r.Context(), 400, "invalid embedding request")
		}
		return
	}
	// Project before using model for routing: ProjectRequest rejects duplicate
	// exact model fields. RawMessage map lookup is case-sensitive like JS.
	body, err := embeddingwire.ProjectRequest(f.upstream, bytes.NewReader(raw))
	if err != nil {
		if errors.Is(err, embeddingwire.ErrLimit) {
			failure(w, r.Context(), 413, "embedding request too large")
		} else {
			failure(w, r.Context(), 400, "invalid embedding request")
		}
		return
	}
	var fields map[string]json.RawMessage
	var model string
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(fields["model"], &model) != nil || model == "" {
		failure(w, r.Context(), 400, "invalid embedding model")
		return
	}
	if model != f.model {
		failure(w, r.Context(), 404, "unknown embedding model")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), f.deadline)
	defer cancel()
	if stop(w, ctx) {
		return
	}
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, bytes.NewReader(body))
	if err != nil {
		failure(w, r.Context(), 503, "embedding configuration unavailable")
		return
	}
	// Disable replay and never copy caller headers (including idempotency keys).
	out.GetBody = nil
	out.Header.Set("Authorization", "Bearer "+f.bearer)
	out.Header.Set("Content-Type", "application/json")
	out.Header.Set("Accept-Encoding", "identity")
	idbuf := [16]byte{}
	rand.Read(idbuf[:])
	id := hex.EncodeToString(idbuf[:])
	// Correlate with the node's request identifier when the listener provides
	// one; a handler built outside it keeps the previous single identifier.
	requestID := observability.RequestID(ctx)
	if requestID == "" {
		requestID = id
	}
	attempt, err := dispatcher.Begin(ctx, f, attemptlog.Intent{RequestID: requestID, AttemptID: id, Provider: f.provider, Model: f.model, ConnectionID: f.connection, Operation: "embeddings", BodyDigest: sha256.Sum256(body)})
	if err != nil {
		failure(w, r.Context(), 503, "embedding journal unavailable")
		return
	}
	defer attempt.EndHTTP()
	if stop(w, ctx) {
		return
	}
	resp, err := attempt.RoundTrip(f.transport, out)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if stop(w, ctx) {
		return
	}
	if err != nil || resp == nil || resp.Body == nil {
		failure(w, r.Context(), 502, "embedding transport failed")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		status := resp.StatusCode
		if status < 400 || status > 599 {
			status = 502
		}
		failure(w, r.Context(), status, "embedding upstream rejected request")
		return
	}
	enc := resp.Header.Values("Content-Encoding")
	if (len(enc) != 0 && !(len(enc) == 1 && strings.EqualFold(enc[0], "identity"))) || resp.Uncompressed || !jsonMedia(resp.Header) || resp.ContentLength > embeddingwire.MaxResponse {
		failure(w, r.Context(), 502, "invalid embedding response")
		return
	}
	result, err := embeddingwire.ReadResponse(resp.Body)
	if stop(w, ctx) {
		return
	}
	if err != nil {
		failure(w, r.Context(), 502, "invalid embedding response")
		return
	}
	attempt.Completed(dispatcher.ChatUsage(result.Usage, nil))
	if f.usage != nil && result.Usage != nil {
		f.usage(id, *result.Usage)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(result.Body)
}

// A downstream cancellation is not an upstream error, nor permission to retry.
func stop(w http.ResponseWriter, ctx context.Context) bool {
	if ctx.Err() == nil {
		return false
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		failure(w, ctx, 504, "embedding deadline exceeded")
	}
	return true
}
