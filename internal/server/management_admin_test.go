package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/adminapi"
	"github.com/codeasier/go-router/internal/store"
)

const (
	managementServiceTestKey  = "synthetic-only-service-0123456789-abcdef"
	managementServiceTestKey2 = "synthetic-only-service2-0123456789-abcde"
)

const adminConnectionBody = `{"id":"c1","provider":"volce","auth_type":"none","metadata":{}}`

func newTestAdminAPI(t *testing.T) *adminapi.API {
	t.Helper()
	s, err := store.Open(context.Background(), store.Options{Path: filepath.Join(t.TempDir(), "go-router.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate store: %v", err)
	}
	api, err := adminapi.New(s)
	if err != nil {
		t.Fatalf("new admin api: %v", err)
	}
	return api
}

func newTestAdminListener(t *testing.T, opts ManagementOptions) *Server {
	t.Helper()
	admin, err := NewManagementWithOptions(opts)
	if err != nil {
		t.Fatalf("new management listener: %v", err)
	}
	return admin
}

func adminRequest(t *testing.T, admin *Server, method, target, key, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	w := adminRequestUnchecked(t, admin, method, target, key, body, headers)
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s %s: Cache-Control = %q, want no-store", method, target, w.Header().Get("Cache-Control"))
	}
	return w
}

// adminRequestUnchecked serves one request without asserting response headers.
// The read-only listener answers an unknown path from its mux, which predates
// the no-store convention of the literal dispatcher.
func adminRequestUnchecked(t *testing.T, admin *Server, method, target, key, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	var r *http.Request
	if reader != nil {
		r = httptest.NewRequest(method, target, reader)
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	admin.Handler().ServeHTTP(w, r)
	return w
}

func TestServiceKeysCannotMutateConfiguration(t *testing.T) {
	api := newTestAdminAPI(t)
	applyCalls := 0
	admin := newTestAdminListener(t, ManagementOptions{
		Addr:        "127.0.0.1:12345",
		NodeID:      "west-1",
		Key:         managementTestKey,
		WriteKey:    managementWriteTestKey,
		ServiceKeys: []string{managementServiceTestKey},
		Admin:       api,
		Config: &ManagementConfig{
			Validate: func(context.Context, []byte) (ConfigIdentity, error) {
				t.Error("service key reached configuration validation")
				return ConfigIdentity{}, nil
			},
			Apply: func(context.Context, string, []byte) (ConfigIdentity, error) {
				applyCalls++
				return ConfigIdentity{Revision: "next"}, nil
			},
		},
	})

	for _, tc := range []struct{ method, target, body string }{
		{http.MethodGet, managementStatusPath, ""},
		{http.MethodGet, adminapi.ConnectionsPath, ""},
		{http.MethodPost, adminapi.ConnectionsPath, adminConnectionBody},
		{http.MethodPut, adminapi.ConnectionsPath + "/c1", adminConnectionBody},
		{http.MethodDelete, adminapi.ConnectionsPath + "/c1", ""},
		{http.MethodGet, adminapi.ProvidersPath, ""},
		{http.MethodGet, adminapi.UsageSummaryPath + "?since=2026-12-01T00:00:00Z", ""},
		{http.MethodPost, managementConfigValidatePath, "{}"},
		{http.MethodPut, managementConfigPath, "{}"},
	} {
		w := adminRequest(t, admin, tc.method, tc.target, managementServiceTestKey, tc.body, nil)
		if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != "forbidden" {
			t.Errorf("service key %s %s: HTTP %d %s", tc.method, tc.target, w.Code, w.Body)
		}
	}
	if applyCalls != 0 {
		t.Errorf("service key reached configuration apply %d times", applyCalls)
	}

	// The rejected writes must not have changed anything.
	listed := adminRequest(t, admin, http.MethodGet, adminapi.ConnectionsPath, managementTestKey, "", nil)
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"connections":[]`) {
		t.Fatalf("connections after rejected writes: HTTP %d %s", listed.Code, listed.Body)
	}

	// A read key reads but cannot mutate.
	if w := adminRequest(t, admin, http.MethodGet, adminapi.ConnectionsPath, managementTestKey, "", nil); w.Code != http.StatusOK {
		t.Errorf("read key list: HTTP %d %s", w.Code, w.Body)
	}
	for _, tc := range []struct{ method, target, body string }{
		{http.MethodPost, adminapi.ConnectionsPath, adminConnectionBody},
		{http.MethodPut, adminapi.ConnectionsPath + "/c1", adminConnectionBody},
		{http.MethodDelete, adminapi.ConnectionsPath + "/c1", ""},
		{http.MethodPut, managementConfigPath, "{}"},
	} {
		w := adminRequest(t, admin, tc.method, tc.target, managementTestKey, tc.body, nil)
		if w.Code != http.StatusForbidden {
			t.Errorf("read key %s %s: HTTP %d %s", tc.method, tc.target, w.Code, w.Body)
		}
	}

	// Only the write key mutates.
	created := adminRequest(t, admin, http.MethodPost, adminapi.ConnectionsPath, managementWriteTestKey, adminConnectionBody, nil)
	if created.Code != http.StatusCreated {
		t.Fatalf("write key create: HTTP %d %s", created.Code, created.Body)
	}
	applied := adminRequest(t, admin, http.MethodPut, managementConfigPath, managementWriteTestKey, "{}",
		map[string]string{managementExpectedRevision: "base"})
	if applied.Code != http.StatusOK || applyCalls != 1 {
		t.Errorf("write key apply: HTTP %d %s (calls %d)", applied.Code, applied.Body, applyCalls)
	}

	// An unknown bearer stays unauthorized everywhere.
	for _, target := range []string{managementStatusPath, adminapi.ConnectionsPath, managementConfigPath} {
		w := adminRequest(t, admin, http.MethodGet, target, "unknown-bearer-that-is-long-enough-000", "", nil)
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("unknown bearer %s: HTTP %d %s", target, w.Code, w.Body)
		}
	}

	// No response may echo a configured key.
	for _, key := range []string{managementTestKey, managementWriteTestKey, managementServiceTestKey} {
		for _, tc := range []struct{ method, target, body, bearer string }{
			{http.MethodGet, adminapi.ConnectionsPath, "", key},
			{http.MethodPost, adminapi.ConnectionsPath, adminConnectionBody, key},
			{http.MethodGet, managementStatusPath, "", "unknown-bearer-that-is-long-enough-000"},
		} {
			w := adminRequest(t, admin, tc.method, tc.target, tc.bearer, tc.body, nil)
			if strings.Contains(w.Body.String(), managementTestKey) || strings.Contains(w.Body.String(), managementWriteTestKey) ||
				strings.Contains(w.Body.String(), managementServiceTestKey) {
				t.Errorf("%s %s leaked a key: %s", tc.method, tc.target, w.Body)
			}
		}
	}
}

func TestAdminRoutesMethodsAndPaths(t *testing.T) {
	admin := newTestAdminListener(t, ManagementOptions{
		Addr:     "127.0.0.1:12345",
		NodeID:   "west-1",
		Key:      managementTestKey,
		WriteKey: managementWriteTestKey,
		Admin:    newTestAdminAPI(t),
	})
	for _, tc := range []struct {
		method, target, allow string
	}{
		{http.MethodPatch, adminapi.ConnectionsPath, "GET, POST"},
		{http.MethodPatch, adminapi.ConnectionsPath + "/c1", "DELETE, GET, PUT"},
		{http.MethodPost, adminapi.ProvidersPath, "GET"},
		{http.MethodPut, adminapi.UsageSummaryPath, "GET"},
		{http.MethodHead, adminapi.ConnectionsPath, "GET, POST"},
	} {
		w := adminRequest(t, admin, tc.method, tc.target, managementWriteTestKey, "", nil)
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != tc.allow {
			t.Errorf("%s %s: HTTP %d Allow %q, want 405 and %q", tc.method, tc.target, w.Code, w.Header().Get("Allow"), tc.allow)
		}
	}
	for _, target := range []string{
		adminapi.ProvidersPath + "/",
		"/admin//v1/connections",
		"/admin/v1/./connections",
		"/admin/v1/%63onnections",
		adminapi.ConnectionsPath + "/",
		adminapi.ConnectionsPath + "/a/b",
		adminapi.ConnectionsPath + "/..",
		"/admin/v1/unknown",
		managementConfigPath,
		managementConfigValidatePath,
		"/v1/models",
	} {
		w := adminRequest(t, admin, http.MethodGet, target, managementWriteTestKey, "", nil)
		if w.Code != http.StatusNotFound || w.Header().Get("Location") != "" {
			t.Errorf("%s: HTTP %d Location %q, want 404 without a redirect", target, w.Code, w.Header().Get("Location"))
		}
	}
	if w := adminRequest(t, admin, http.MethodGet, managementStatusPath, managementTestKey, "", nil); w.Code != http.StatusOK {
		t.Errorf("status: HTTP %d %s", w.Code, w.Body)
	}
}

func TestUnknownAdminPathIsRefusedBeforeItIsRevealed(t *testing.T) {
	admin := newTestAdminListener(t, ManagementOptions{
		Addr:        "127.0.0.1:12345",
		NodeID:      "west-1",
		Key:         managementTestKey,
		WriteKey:    managementWriteTestKey,
		ServiceKeys: []string{managementServiceTestKey},
		Admin:       newTestAdminAPI(t),
	})
	for _, target := range []string{"/admin/v1/bogus", adminapi.ConnectionsPath + "/a/b", "/admin/v1/connections/"} {
		// An unknown bearer and a capability-less principal learn nothing about
		// which admin paths exist.
		if w := adminRequest(t, admin, http.MethodGet, target, "unknown-bearer-that-is-long-enough-000", "", nil); w.Code != http.StatusUnauthorized ||
			w.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("unknown bearer %s: HTTP %d %s", target, w.Code, w.Body)
		}
		if w := adminRequest(t, admin, http.MethodGet, target, managementServiceTestKey, "", nil); w.Code != http.StatusForbidden {
			t.Errorf("service key %s: HTTP %d %s", target, w.Code, w.Body)
		}
		// An authorized principal still gets a plain 404.
		for _, key := range []string{managementTestKey, managementWriteTestKey} {
			if w := adminRequest(t, admin, http.MethodGet, target, key, "", nil); w.Code != http.StatusNotFound {
				t.Errorf("authorized %s: HTTP %d %s", target, w.Code, w.Body)
			}
		}
	}
}

func TestAdminIsOptIn(t *testing.T) {
	// A listener without the admin API must not expose any admin path, even to
	// the write key.
	ops := rejectingTestManagementOps(t)
	admin := newTestAdminListener(t, ManagementOptions{
		Addr:     "127.0.0.1:12345",
		NodeID:   "west-1",
		Key:      managementTestKey,
		WriteKey: managementWriteTestKey,
		Config:   &ops,
	})
	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, adminapi.ConnectionsPath},
		{http.MethodGet, adminapi.ConnectionsPath + "/c1"},
		{http.MethodPost, adminapi.ConnectionsPath},
		{http.MethodDelete, adminapi.ConnectionsPath + "/c1"},
		{http.MethodGet, adminapi.ProvidersPath},
		{http.MethodGet, adminapi.UsageSummaryPath},
	} {
		w := adminRequest(t, admin, tc.method, tc.target, managementWriteTestKey, adminConnectionBody, nil)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s %s without opt-in: HTTP %d %s", tc.method, tc.target, w.Code, w.Body)
		}
	}
}

func TestServiceKeyValidation(t *testing.T) {
	ops := &ManagementConfig{Validate: rejectingTestManagementOps(t).Validate, Apply: rejectingTestManagementOps(t).Apply}
	base := ManagementOptions{
		Addr:     "127.0.0.1:12345",
		NodeID:   "west-1",
		Key:      managementTestKey,
		WriteKey: managementWriteTestKey,
		Config:   ops,
	}
	many := make([]string, 0, maxServiceKeys+1)
	for i := 0; i <= maxServiceKeys; i++ {
		many = append(many, fmt.Sprintf("service-key-%03d-%s", i, strings.Repeat("x", 32)))
	}
	for name, keys := range map[string][]string{
		"invalid token":     {"short"},
		"whitespace token":  {strings.Repeat("a", 32) + " secret"},
		"equals read key":   {managementTestKey},
		"equals write key":  {managementWriteTestKey},
		"duplicate":         {managementServiceTestKey, managementServiceTestKey},
		"too many":          many,
		"empty entry":       {""},
		"service key in id": nil,
	} {
		opts := base
		opts.ServiceKeys = keys
		if name == "service key in id" {
			opts.NodeID = "node-" + managementServiceTestKey
			opts.ServiceKeys = []string{managementServiceTestKey}
		}
		if _, err := NewManagementWithOptions(opts); err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), managementTestKey) || strings.Contains(err.Error(), managementWriteTestKey) ||
			strings.Contains(err.Error(), managementServiceTestKey) {
			t.Errorf("%s echoed a key: %v", name, err)
		}
		// Validation must refuse the same configuration without building a
		// listener, so a caller can check before it opens a database.
		if err := ValidateManagementOptions(opts); err == nil {
			t.Errorf("%s accepted by validation", name)
		}
	}

	opts := base
	opts.ServiceKeys = []string{managementServiceTestKey, managementServiceTestKey2}
	if _, err := NewManagementWithOptions(opts); err != nil {
		t.Errorf("distinct service keys rejected: %v", err)
	}
	if err := ValidateManagementOptions(opts); err != nil {
		t.Errorf("distinct service keys rejected by validation: %v", err)
	}

	// A write key without a write surface is accepted but grants nothing.
	noSurface := newTestAdminListener(t, ManagementOptions{
		Addr: "127.0.0.1:12345", NodeID: "west-1", Key: managementTestKey, WriteKey: managementWriteTestKey,
	})
	for _, target := range []string{managementConfigPath, managementConfigValidatePath, adminapi.ConnectionsPath} {
		if w := adminRequestUnchecked(t, noSurface, http.MethodGet, target, managementWriteTestKey, "", nil); w.Code != http.StatusNotFound {
			t.Errorf("write key without a surface reached %s: HTTP %d %s", target, w.Code, w.Body)
		}
	}
	if w := adminRequest(t, noSurface, http.MethodGet, managementStatusPath, managementWriteTestKey, "", nil); w.Code != http.StatusOK {
		t.Errorf("status with a write key: HTTP %d %s", w.Code, w.Body)
	}
	readOnlyAdmin := newTestAdminListener(t, ManagementOptions{
		Addr: "127.0.0.1:12345", NodeID: "west-1", Key: managementTestKey, Admin: newTestAdminAPI(t),
	})
	if w := adminRequest(t, readOnlyAdmin, http.MethodGet, adminapi.ConnectionsPath, managementTestKey, "", nil); w.Code != http.StatusOK {
		t.Errorf("read-only admin list: HTTP %d %s", w.Code, w.Body)
	}
	if w := adminRequest(t, readOnlyAdmin, http.MethodPost, adminapi.ConnectionsPath, managementTestKey, adminConnectionBody, nil); w.Code != http.StatusForbidden {
		t.Errorf("read-only admin create: HTTP %d %s", w.Code, w.Body)
	}
}

func TestAdminStoreResponsesStaySecretFree(t *testing.T) {
	api := newTestAdminAPI(t)
	admin := newTestAdminListener(t, ManagementOptions{
		Addr:     "127.0.0.1:12345",
		NodeID:   "west-1",
		Key:      managementTestKey,
		WriteKey: managementWriteTestKey,
		Admin:    api,
	})
	created := adminRequest(t, admin, http.MethodPost, adminapi.ConnectionsPath, managementWriteTestKey,
		`{"id":"c1","provider":"volce","auth_type":"api_key","credential_ref":"9router:providerConnections:c1","metadata":{}}`, nil)
	if created.Code != http.StatusCreated {
		t.Fatalf("create: HTTP %d %s", created.Code, created.Body)
	}
	var view map[string]any
	if err := json.Unmarshal(created.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, field := range []string{"secret", "secret_alg", "secret_key_id", "secret_ciphertext", "ciphertext", "key_id"} {
		if _, ok := view[field]; ok {
			t.Errorf("response carries %q: %s", field, created.Body)
		}
	}
	if view["sealed_secret_present"] != false {
		t.Errorf("sealed_secret_present = %v, want false", view["sealed_secret_present"])
	}
}
