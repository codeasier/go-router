// Package adminapi serves the M3.3 minimal admin API over a verified store.
//
// Authentication, capability checks and method checks live in the management
// listener (internal/server), which mounts these routes; every handler here
// assumes the request was already authorized. The handlers never accept or
// return secret material: a connection carries an opaque credential reference
// or a sealed secret, and only the presence of a sealed secret is reported.
// Responses use fixed error text so no internal detail, identifier or database
// error string reaches an operator.
package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/codeasier/go-router/internal/store"
)

const (
	// ProvidersPath lists provider nodes.
	ProvidersPath = "/admin/v1/providers"
	// ConnectionsPath lists and creates connections.
	ConnectionsPath = "/admin/v1/connections"
	// UsageSummaryPath aggregates usage events for one window.
	UsageSummaryPath = "/admin/v1/usage/summary"

	connectionsPrefix = ConnectionsPath + "/"

	// maxRequestBytes bounds one connection document. A legal document can hold
	// 64 KiB of metadata plus 1,024 models with 128-byte identifiers and 512-byte
	// upstream names, so the envelope matches the 1 MiB limit of the
	// configuration endpoints rather than cutting off a valid document.
	maxRequestBytes = 1 << 20

	// maxUsageWindow bounds one usage summary. The summary parses every event
	// in the window, so an unbounded range would turn one operator request into
	// an unbounded scan of the telemetry table.
	maxUsageWindow = 31 * 24 * time.Hour
)

// Route is one method on one admin path. Write marks the mutations that the
// management listener may only serve to a write-authorized principal.
type Route struct {
	Method string
	Write  bool
	Handle http.HandlerFunc
}

// API serves the admin routes of one store.
type API struct {
	store *store.Store
}

// New builds the admin API for a verified store.
func New(s *store.Store) (*API, error) {
	if s == nil {
		return nil, errors.New("adminapi: store is required")
	}
	return &API{store: s}, nil
}

// Match resolves one literal escaped request path to its routes. It never
// cleans, redirects or aliases a path, so a caller that relies on exact
// matching keeps that guarantee: an unknown spelling is simply not a route.
func (a *API) Match(escapedPath string) ([]Route, bool) {
	switch {
	case escapedPath == ProvidersPath:
		return []Route{{Method: http.MethodGet, Handle: a.listProviders}}, true
	case escapedPath == UsageSummaryPath:
		return []Route{{Method: http.MethodGet, Handle: a.usageSummary}}, true
	case escapedPath == ConnectionsPath:
		return []Route{
			{Method: http.MethodGet, Handle: a.listConnections},
			{Method: http.MethodPost, Write: true, Handle: a.createConnection},
		}, true
	case strings.HasPrefix(escapedPath, connectionsPrefix):
		id, ok := pathID(strings.TrimPrefix(escapedPath, connectionsPrefix))
		if !ok {
			return nil, false
		}
		return []Route{
			{Method: http.MethodGet, Handle: func(w http.ResponseWriter, r *http.Request) { a.getConnection(w, r, id) }},
			{Method: http.MethodPut, Write: true, Handle: func(w http.ResponseWriter, r *http.Request) { a.replaceConnection(w, r, id) }},
			{Method: http.MethodDelete, Write: true, Handle: func(w http.ResponseWriter, r *http.Request) { a.deleteConnection(w, r, id) }},
		}, true
	default:
		return nil, false
	}
}

// pathID accepts exactly one percent-encoded path segment and returns the
// decoded identifier. An identifier that contains "/" must be sent encoded;
// an empty, dotted, multi-segment or control-character remainder is not a
// route.
func pathID(escaped string) (string, bool) {
	if escaped == "" || strings.Contains(escaped, "/") {
		return "", false
	}
	id, err := url.PathUnescape(escaped)
	if err != nil || id == "" || id == "." || id == ".." {
		return "", false
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return id, true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, message, status)
}

// writeStoreError maps a repository or driver error to a fixed response. The
// error text itself is never echoed: it can name identifiers, paths or driver
// internals that an operator response has no reason to publish.
func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid request")
	case errors.Is(err, store.ErrExists):
		writeError(w, http.StatusConflict, "conflict")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrReadOnly):
		writeError(w, http.StatusServiceUnavailable, "store is read-only")
	case errors.Is(err, store.ErrClosed):
		writeError(w, http.StatusServiceUnavailable, "store is unavailable")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		writeError(w, http.StatusServiceUnavailable, "request interrupted")
	default:
		writeError(w, http.StatusInternalServerError, "internal server error")
	}
}

// readJSONBody enforces the same request shape as the configuration endpoints:
// exactly one application/json media type, no content encoding and a bounded
// body. Header violations are refused before the body is read.
func readJSONBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	types := r.Header.Values("Content-Type")
	if len(types) != 1 {
		writeError(w, http.StatusUnsupportedMediaType, "expected application/json")
		return nil, false
	}
	mediaType, _, err := mime.ParseMediaType(types[0])
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "expected application/json")
		return nil, false
	}
	if encodings := r.Header.Values("Content-Encoding"); len(encodings) != 0 &&
		(len(encodings) != 1 || !strings.EqualFold(encodings[0], "identity")) {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported content encoding")
		return nil, false
	}
	if r.ContentLength > maxRequestBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request too large")
		return nil, false
	}
	src, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request too large")
		} else {
			writeError(w, http.StatusBadRequest, "invalid request")
		}
		return nil, false
	}
	return src, true
}

// decodeStrict rejects unknown fields and trailing content. An unknown field is
// how a caller would try to smuggle a credential ("secret", "api_key",
// "token") into a document that has no such field.
func decodeStrict(raw []byte, value any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("adminapi: trailing JSON content")
	}
	return nil
}

// allowParams refuses any query parameter outside the allowed set, and any
// parameter sent more than once, so one request has exactly one meaning.
func allowParams(w http.ResponseWriter, r *http.Request, allowed ...string) bool {
	for key, values := range r.URL.Query() {
		if !slices.Contains(allowed, key) || len(values) != 1 {
			writeError(w, http.StatusBadRequest, "invalid query")
			return false
		}
	}
	return true
}

// safeMetadata returns metadata only while it still passes the secret-free
// check. Repositories validate on write, but a row can also arrive from an
// import or a direct edit; a document that fails the check is reported as
// redacted instead of being echoed.
func safeMetadata(raw string) (json.RawMessage, bool) {
	if raw == "" || !json.Valid([]byte(raw)) || store.ValidateSecretFreeJSON([]byte(raw)) != nil {
		return json.RawMessage("null"), true
	}
	return json.RawMessage(raw), false
}
