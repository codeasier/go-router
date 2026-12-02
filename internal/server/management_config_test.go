package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/nodeconfig"
)

const managementWriteTestKey = "synthetic-only-write-9876543210-abcdef"

func TestManagementConfigExactArtifactAndStatus(t *testing.T) {
	const (
		artifact = " \r\n{ \"revision\": \"next\", \"providers\": [] }\t\n"
		expected = "base.1_2-3"
	)
	type contextKey struct{}
	ctx := context.WithValue(t.Context(), contextKey{}, "request")
	checkArtifact := func(ctx context.Context, body []byte) {
		t.Helper()
		if string(body) != artifact || ctx.Value(contextKey{}) != "request" {
			t.Fatalf("callback received body %q or wrong request context", body)
		}
	}
	statusCalls, validateCalls, applyCalls := 0, 0, 0
	admin := newTestManagementConfig(t, func() (string, string, bool) {
		statusCalls++
		return "other-snapshot", "other-digest", false
	}, ManagementConfig{
		Validate: func(ctx context.Context, body []byte) (ConfigIdentity, error) {
			validateCalls++
			checkArtifact(ctx, body)
			return ConfigIdentity{Revision: "next"}, nil
		},
		Apply: func(ctx context.Context, revision string, body []byte) (ConfigIdentity, error) {
			applyCalls++
			checkArtifact(ctx, body)
			if revision != expected {
				t.Fatalf("expected revision = %q, want %q", revision, expected)
			}
			return ConfigIdentity{Revision: "next", Digest: "applied-digest", Ready: true}, nil
		},
	})
	for _, tc := range []struct {
		method, path, key, response string
	}{
		{http.MethodPost, managementConfigValidatePath, managementWriteTestKey, `{"revision":"next","digest":null}`},
		{http.MethodPut, managementConfigPath, managementWriteTestKey, `{"node_id":"west-1","ready":true,"applied_revision":"next","applied_digest":"applied-digest"}`},
		{http.MethodGet, managementStatusPath, managementTestKey, `{"node_id":"west-1","ready":false,"applied_revision":"other-snapshot","applied_digest":"other-digest"}`},
		{http.MethodGet, managementStatusPath, managementWriteTestKey, `{"node_id":"west-1","ready":false,"applied_revision":"other-snapshot","applied_digest":"other-digest"}`},
	} {
		var body io.Reader
		if tc.method != http.MethodGet {
			body = strings.NewReader(artifact)
		}
		r := httptest.NewRequestWithContext(ctx, tc.method, tc.path, body)
		r.Header.Set("Authorization", "Bearer "+tc.key)
		if body != nil {
			r.Header.Set("Content-Type", "application/json; charset=utf-8")
		}
		if tc.method == http.MethodPut {
			r.Header.Set(managementExpectedRevision, expected)
		}
		w := serveManagementConfigRequest(t, admin, r, http.StatusOK)
		if w.Header().Get("Content-Type") != "application/json" || strings.TrimSpace(w.Body.String()) != tc.response {
			t.Errorf("%s %s: got %s; want %s", tc.method, tc.path, w.Body, tc.response)
		}
	}
	if statusCalls != 2 || validateCalls != 1 || applyCalls != 1 {
		t.Errorf("callback counts: status %d, validate %d, apply %d", statusCalls, validateCalls, applyCalls)
	}
}

func TestManagementConfigRejectsBeforeReading(t *testing.T) {
	admin := newTestManagementConfig(t, nil, rejectingTestManagementOps(t))
	const bearer = "Bearer " + managementWriteTestKey
	for _, tc := range []struct {
		name                              string
		auth, revisions, types, encodings []string
		status                            int
	}{
		{name: "missing bearer takes precedence", status: http.StatusUnauthorized},
		{name: "bad bearer takes precedence", auth: []string{"Bearer no-match"}, status: http.StatusUnauthorized},
		{name: "duplicate bearer", auth: []string{bearer, bearer}, status: http.StatusUnauthorized},
		{name: "read bearer takes precedence", auth: []string{"Bearer " + managementTestKey}, status: http.StatusForbidden},
		{name: "missing revision", auth: []string{bearer}, status: http.StatusBadRequest},
		{name: "invalid revision", auth: []string{bearer}, revisions: []string{"bad/revision"}, status: http.StatusBadRequest},
		{name: "duplicate revision", auth: []string{bearer}, revisions: []string{"old", "old"}, status: http.StatusBadRequest},
		{name: "combined revisions", auth: []string{bearer}, revisions: []string{"old,new"}, status: http.StatusBadRequest},
		{name: "missing media type", auth: []string{bearer}, revisions: []string{"old"}, status: http.StatusUnsupportedMediaType},
		{name: "wrong media type", auth: []string{bearer}, revisions: []string{"old"}, types: []string{"text/plain"}, status: http.StatusUnsupportedMediaType},
		{name: "duplicate media type", auth: []string{bearer}, revisions: []string{"old"}, types: []string{"application/json", "application/json"}, status: http.StatusUnsupportedMediaType},
		{name: "encoded body", auth: []string{bearer}, revisions: []string{"old"}, types: []string{"application/json"}, encodings: []string{"gzip"}, status: http.StatusUnsupportedMediaType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPut, managementConfigPath, unreadManagementBody{t})
			r.Header["Authorization"] = tc.auth
			r.Header[managementExpectedRevision] = tc.revisions
			r.Header["Content-Type"] = tc.types
			r.Header["Content-Encoding"] = tc.encodings
			w := serveManagementConfigRequest(t, admin, r, tc.status)
			if challenge := w.Header().Get("WWW-Authenticate"); (tc.status == http.StatusUnauthorized && challenge != "Bearer") || (tc.status != http.StatusUnauthorized && challenge != "") {
				t.Errorf("unexpected authentication challenge %q", challenge)
			}
		})
	}
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodPut, managementConfigPath},
		{http.MethodPost, managementConfigValidatePath},
	} {
		r := httptest.NewRequest(http.MethodGet, endpoint.path, unreadManagementBody{t})
		r.Header.Set("Authorization", bearer)
		w := serveManagementConfigRequest(t, admin, r, http.StatusMethodNotAllowed)
		if w.Header().Get("Allow") != endpoint.method {
			t.Errorf("Allow for %s = %q, want %s", endpoint.path, w.Header().Get("Allow"), endpoint.method)
		}
	}
}

func TestManagementConfigBodyLimit(t *testing.T) {
	calls := 0
	ops := rejectingTestManagementOps(t)
	ops.Validate = func(_ context.Context, body []byte) (ConfigIdentity, error) {
		calls++
		if len(body) != nodeconfig.MaxConfigBytes {
			t.Errorf("callback body length = %d", len(body))
		}
		return ConfigIdentity{Revision: "valid"}, nil
	}
	admin := newTestManagementConfig(t, nil, ops)
	for _, tc := range []struct {
		size   int
		status int
	}{
		{nodeconfig.MaxConfigBytes, http.StatusOK},
		{nodeconfig.MaxConfigBytes + 1, http.StatusRequestEntityTooLarge},
	} {
		body := io.NopCloser(strings.NewReader(strings.Repeat(" ", tc.size)))
		r := httptest.NewRequest(http.MethodPost, managementConfigValidatePath, body)
		if r.ContentLength != -1 {
			t.Fatal("test must exercise the streaming body bound")
		}
		r.Header.Set("Authorization", "Bearer "+managementWriteTestKey)
		r.Header.Set("Content-Type", "application/json")
		serveManagementConfigRequest(t, admin, r, tc.status)
	}
	r := httptest.NewRequest(http.MethodPost, managementConfigValidatePath, unreadManagementBody{t})
	r.ContentLength = nodeconfig.MaxConfigBytes + 1
	r.Header.Set("Authorization", "Bearer "+managementWriteTestKey)
	r.Header.Set("Content-Type", "application/json")
	serveManagementConfigRequest(t, admin, r, http.StatusRequestEntityTooLarge)
	if calls != 1 {
		t.Errorf("validate called %d times", calls)
	}
}

func TestManagementConfigSafeCallbackErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{ErrConfigInvalid, http.StatusBadRequest},
		{ErrConfigConflict, http.StatusConflict},
		{ErrConfigTooLarge, http.StatusRequestEntityTooLarge},
		{ErrConfigUnavailable, http.StatusServiceUnavailable},
		{errors.New("other private error"), http.StatusInternalServerError},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			const privateDetail = "private candidate or filesystem detail"
			ops := rejectingTestManagementOps(t)
			ops.Apply = func(context.Context, string, []byte) (ConfigIdentity, error) {
				return ConfigIdentity{Revision: privateDetail}, fmt.Errorf("%s: %w", privateDetail, tc.err)
			}
			admin := newTestManagementConfig(t, nil, ops)
			r := httptest.NewRequest(http.MethodPut, managementConfigPath, strings.NewReader("{}"))
			r.Header.Set(managementExpectedRevision, "old")
			r.Header.Set("Authorization", "Bearer "+managementWriteTestKey)
			r.Header.Set("Content-Type", "application/json")
			w := serveManagementConfigRequest(t, admin, r, tc.status)
			if strings.Contains(w.Body.String(), privateDetail) || strings.Contains(w.Body.String(), "other private error") {
				t.Errorf("response leaked a private error or result: %s", w.Body)
			}
		})
	}
}

func TestManagementConfigOptIn(t *testing.T) {
	const addr = "127.0.0.1:12345"
	readOnly, err := NewManagement(addr, managementTestKey, managementTestKey)
	if err != nil {
		t.Fatalf("legacy settings no longer accepted: %v", err)
	}
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodPut, managementConfigPath},
		{http.MethodPost, managementConfigValidatePath},
	} {
		r := httptest.NewRequest(endpoint.method, endpoint.path, unreadManagementBody{t})
		r.Header.Set("Authorization", "Bearer "+managementTestKey)
		w := httptest.NewRecorder()
		readOnly.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("read-only %s: HTTP %d; want 404", endpoint.path, w.Code)
		}
	}
	admin := newTestManagementConfig(t, nil, rejectingTestManagementOps(t))
	for _, path := range []string{managementConfigPath + "/", "/admin//v1/config", "/admin/v1/./config", "/admin/v1/%63onfig"} {
		r := httptest.NewRequest(http.MethodPut, path, unreadManagementBody{t})
		r.Header.Set("Authorization", "Bearer "+managementWriteTestKey)
		w := serveManagementConfigRequest(t, admin, r, http.StatusNotFound)
		if w.Header().Get("Location") != "" {
			t.Errorf("unexpected redirect for %s", path)
		}
	}
	for _, tc := range []struct{ name, node, key string }{
		{"missing write key", "west-1", ""},
		{"malformed write key", "west-1", strings.Repeat("x", 32) + "!"},
		{"same key", "west-1", managementTestKey},
		{"read key in node ID", "node-" + managementTestKey, managementWriteTestKey},
		{"write key in node ID", "node-" + managementWriteTestKey, managementWriteTestKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewManagementWithConfig(addr, tc.node, managementTestKey, tc.key, nil, rejectingTestManagementOps(t))
			if err == nil || strings.Contains(err.Error(), managementTestKey) || (tc.key != "" && strings.Contains(err.Error(), tc.key)) {
				t.Error("invalid settings accepted or a key exposed")
			}
		})
	}
}

func newTestManagementConfig(t *testing.T, identity func() (string, string, bool), ops ManagementConfig) *Server {
	t.Helper()
	admin, err := NewManagementWithConfig("127.0.0.1:12345", "west-1", managementTestKey, managementWriteTestKey, identity, ops)
	if err != nil {
		t.Fatal(err)
	}
	return admin
}

func serveManagementConfigRequest(t *testing.T, admin *Server, r *http.Request, status int) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	admin.Handler().ServeHTTP(w, r)
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s %s: HTTP %d (want %d), headers %v, body %s", r.Method, r.URL, w.Code, status, w.Header(), w.Body)
	}
	return w
}

func rejectingTestManagementOps(t *testing.T) ManagementConfig {
	return ManagementConfig{
		Validate: func(context.Context, []byte) (ConfigIdentity, error) {
			t.Fatal("unexpected validate call")
			return ConfigIdentity{}, nil
		},
		Apply: func(context.Context, string, []byte) (ConfigIdentity, error) {
			t.Fatal("unexpected apply call")
			return ConfigIdentity{}, nil
		},
	}
}

type unreadManagementBody struct{ t *testing.T }

func (b unreadManagementBody) Read([]byte) (int, error) {
	b.t.Helper()
	b.t.Fatal("unexpected body read")
	return 0, nil
}

func (unreadManagementBody) Close() error { return nil }
