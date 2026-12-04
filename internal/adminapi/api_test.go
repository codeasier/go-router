package adminapi

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/store"
)

const (
	testKeyID    = "test-key-id-marker"
	testSecret   = "super-secret-plaintext-marker"
	testMetadata = `{"region":"cn"}`
)

func testKeyring() map[string][]byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return map[string][]byte{testKeyID: key}
}

func newTestStore(t *testing.T, opts store.Options) *store.Store {
	t.Helper()
	if opts.Path == "" {
		opts.Path = filepath.Join(t.TempDir(), "go-router.db")
	}
	s, err := store.Open(context.Background(), opts)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := s.Migrate(context.Background()); err != nil {
		s.Close()
		t.Fatalf("migrate store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newTestAPI(t *testing.T, s *store.Store) *API {
	t.Helper()
	api, err := New(s)
	if err != nil {
		t.Fatalf("new admin api: %v", err)
	}
	return api
}

func seedConnection(t *testing.T, s *store.Store, c store.Connection) {
	t.Helper()
	err := s.Write(context.Background(), func(tx *sql.Tx) error {
		return s.Repos().CreateConnection(context.Background(), tx, c)
	})
	if err != nil {
		t.Fatalf("seed connection %s: %v", c.ID, err)
	}
}

func seedProvider(t *testing.T, s *store.Store, n store.ProviderNode) {
	t.Helper()
	err := s.Write(context.Background(), func(tx *sql.Tx) error {
		return s.Repos().CreateProviderNode(context.Background(), tx, n)
	})
	if err != nil {
		t.Fatalf("seed provider node %s: %v", n.ID, err)
	}
}

type usageRow struct {
	id         string
	occurredAt string
	connection string
	provider   string
	model      string
	input      *int64
	output     *int64
	total      *int64
}

func seedUsageRows(t *testing.T, s *store.Store, rows ...usageRow) {
	t.Helper()
	err := s.Write(context.Background(), func(tx *sql.Tx) error {
		for _, row := range rows {
			var in, out, tot any
			if row.input != nil {
				in = *row.input
			}
			if row.output != nil {
				out = *row.output
			}
			if row.total != nil {
				tot = *row.total
			}
			if _, err := tx.ExecContext(context.Background(),
				`INSERT INTO usage_events (id, occurred_at, request_id, attempt_id, connection_id, provider, model,
				 input_tokens, output_tokens, total_tokens, usage_source, created_at)
				 VALUES (?, ?, 'req', 'attempt', ?, ?, ?, ?, ?, ?, 'observed', ?)`,
				row.id, row.occurredAt, row.connection, row.provider, row.model, in, out, tot, row.occurredAt); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed usage events: %v", err)
	}
}

func seedUsage(t *testing.T, s *store.Store, id, occurred, connection, provider, model string, input, output, total *int64) {
	t.Helper()
	seedUsageRows(t, s, usageRow{
		id: id, occurredAt: occurred, connection: connection, provider: provider, model: model,
		input: input, output: output, total: total,
	})
}

func testConnection(id string) store.Connection {
	return store.Connection{
		ID:            id,
		Provider:      "volce",
		AuthType:      "api_key",
		DisplayName:   "primary",
		Priority:      10,
		Enabled:       true,
		CredentialRef: "9router:providerConnections:" + id,
		Metadata:      testMetadata,
		Models: []store.ConnectionModel{
			{Model: "doubao-pro", UpstreamModel: "doubao-pro-32k", Enabled: true},
		},
	}
}

func routeFor(t *testing.T, api *API, method, target string) Route {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	routes, ok := api.Match(r.URL.EscapedPath())
	if !ok {
		t.Fatalf("no routes for %s", r.URL.EscapedPath())
	}
	for _, route := range routes {
		if route.Method == method {
			return route
		}
	}
	t.Fatalf("no %s route for %s", method, r.URL.EscapedPath())
	return Route{}
}

func handle(t *testing.T, api *API, method, target string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	route := routeFor(t, api, method, target)
	r := httptest.NewRequest(method, target, body)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	route.Handle(w, r)
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s %s: Cache-Control = %q, want no-store", method, target, w.Header().Get("Cache-Control"))
	}
	return w
}

func handleJSON(t *testing.T, api *API, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	return handle(t, api, method, target, strings.NewReader(body))
}

func decode(t *testing.T, w *httptest.ResponseRecorder, value any) {
	t.Helper()
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if err := json.Unmarshal(w.Body.Bytes(), value); err != nil {
		t.Fatalf("decode %s: %v", w.Body, err)
	}
}

func TestNewRequiresStore(t *testing.T) {
	if _, err := New(nil); err == nil {
		t.Fatal("nil store accepted")
	}
}

func TestMatchRoutesAndMethods(t *testing.T) {
	api := newTestAPI(t, newTestStore(t, store.Options{}))
	for _, tc := range []struct {
		path    string
		methods map[string]bool
	}{
		{ProvidersPath, map[string]bool{http.MethodGet: false}},
		{UsageSummaryPath, map[string]bool{http.MethodGet: false}},
		{ConnectionsPath, map[string]bool{http.MethodGet: false, http.MethodPost: true}},
		{ConnectionsPath + "/c1", map[string]bool{http.MethodGet: false, http.MethodPut: true, http.MethodDelete: true}},
		{ConnectionsPath + "/a%2Fb", map[string]bool{http.MethodGet: false, http.MethodPut: true, http.MethodDelete: true}},
	} {
		routes, ok := api.Match(tc.path)
		if !ok {
			t.Errorf("%s: no routes", tc.path)
			continue
		}
		if len(routes) != len(tc.methods) {
			t.Errorf("%s: %d routes, want %d", tc.path, len(routes), len(tc.methods))
		}
		for _, route := range routes {
			write, known := tc.methods[route.Method]
			if !known {
				t.Errorf("%s: unexpected method %s", tc.path, route.Method)
				continue
			}
			if route.Write != write {
				t.Errorf("%s %s: write = %v, want %v", tc.path, route.Method, route.Write, write)
			}
		}
	}
}

func TestMatchRejectsPathVariants(t *testing.T) {
	api := newTestAPI(t, newTestStore(t, store.Options{}))
	for _, path := range []string{
		"/admin/v1/providers/",
		"/admin//v1/providers",
		"/admin/v1/./providers",
		"/admin/v1/%70roviders",
		"/admin/v1/connections/",
		"/admin/v1/connections/a/b",
		"/admin/v1/connections/.",
		"/admin/v1/connections/..",
		"/admin/v1/connections/%2E%2E",
		"/admin/v1/connections/a%2Fb/c",
		"/admin/v1/connections/a%00b",
		"/admin/v1/usage",
		"/admin/v1/usage/summary/",
		"/admin/v1/status",
		"/v1/models",
	} {
		if routes, ok := api.Match(path); ok {
			t.Errorf("%s matched %d routes, want no route", path, len(routes))
		}
	}
}

func TestReadOnlyStoreRefusesWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go-router.db")
	writable := newTestStore(t, store.Options{Path: path})
	seedConnection(t, writable, testConnection("c1"))
	if err := writable.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	readOnly, err := store.Open(context.Background(), store.Options{Path: path, ReadOnly: true})
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	t.Cleanup(func() { readOnly.Close() })
	api := newTestAPI(t, readOnly)

	w := handleJSON(t, api, http.MethodPost, ConnectionsPath,
		`{"id":"c2","provider":"volce","auth_type":"none","metadata":{}}`)
	if w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != "store is read-only" {
		t.Errorf("create on read-only store: HTTP %d %s", w.Code, w.Body)
	}
	if w := handle(t, api, http.MethodGet, ConnectionsPath, nil); w.Code != http.StatusOK {
		t.Errorf("read on read-only store: HTTP %d %s", w.Code, w.Body)
	}
}

func TestResponsesNeverEchoInternalErrors(t *testing.T) {
	api := newTestAPI(t, newTestStore(t, store.Options{}))
	// The database path and driver detail must never reach a response body.
	w := handle(t, api, http.MethodGet, ConnectionsPath+"/missing-id", nil)
	if w.Code != http.StatusNotFound || strings.TrimSpace(w.Body.String()) != "not found" {
		t.Fatalf("unknown connection: HTTP %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "missing-id") {
		t.Errorf("response echoed the identifier: %s", w.Body)
	}
}

func TestSecretMaterialNeverAppearsInResponses(t *testing.T) {
	s := newTestStore(t, store.Options{Keyring: testKeyring()})
	sealed, err := s.SealSecret(testKeyID, []byte(testSecret))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	connection := testConnection("c1")
	connection.Secret = sealed
	seedConnection(t, s, connection)
	api := newTestAPI(t, s)

	forbidden := []string{
		testKeyID,
		testSecret,
		store.SecretAlgAESGCM,
		base64.StdEncoding.EncodeToString(sealed.Ciphertext),
		hex.EncodeToString(sealed.Ciphertext),
	}
	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, ConnectionsPath},
		{http.MethodGet, ConnectionsPath + "/c1"},
	} {
		w := handle(t, api, tc.method, tc.target, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: HTTP %d %s", tc.method, tc.target, w.Code, w.Body)
		}
		body := w.Body.String()
		for _, needle := range forbidden {
			if strings.Contains(body, needle) {
				t.Errorf("%s %s leaked %q: %s", tc.method, tc.target, needle, body)
			}
		}
		if !strings.Contains(body, `"sealed_secret_present":true`) {
			t.Errorf("%s %s did not report the sealed secret presence: %s", tc.method, tc.target, body)
		}
		if !strings.Contains(body, `"credential_ref":"9router:providerConnections:c1"`) {
			t.Errorf("%s %s lost the opaque credential reference: %s", tc.method, tc.target, body)
		}
	}
}

type unreadBody struct{ t *testing.T }

func (b unreadBody) Read([]byte) (int, error) {
	b.t.Helper()
	b.t.Fatal("unexpected body read")
	return 0, nil
}

func (unreadBody) Close() error { return nil }

func TestRequestShapeIsRefusedBeforeReading(t *testing.T) {
	api := newTestAPI(t, newTestStore(t, store.Options{}))
	for _, tc := range []struct {
		name    string
		headers map[string][]string
		status  int
	}{
		{"missing media type", nil, http.StatusUnsupportedMediaType},
		{"wrong media type", map[string][]string{"Content-Type": {"text/plain"}}, http.StatusUnsupportedMediaType},
		{"duplicate media type", map[string][]string{"Content-Type": {"application/json", "application/json"}}, http.StatusUnsupportedMediaType},
		{"encoded body", map[string][]string{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}, http.StatusUnsupportedMediaType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := routeFor(t, api, http.MethodPost, ConnectionsPath)
			r := httptest.NewRequest(http.MethodPost, ConnectionsPath, unreadBody{t})
			for key, values := range tc.headers {
				r.Header[key] = values
			}
			w := httptest.NewRecorder()
			route.Handle(w, r)
			if w.Code != tc.status {
				t.Errorf("HTTP %d, want %d", w.Code, tc.status)
			}
		})
	}
}

func TestBodyLimit(t *testing.T) {
	api := newTestAPI(t, newTestStore(t, store.Options{}))
	declared := handleJSON(t, api, http.MethodPost, ConnectionsPath, strings.Repeat(" ", maxRequestBytes+1))
	if declared.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("declared oversize: HTTP %d", declared.Code)
	}
	streaming := handle(t, api, http.MethodPost, ConnectionsPath, io.NopCloser(strings.NewReader(strings.Repeat(" ", maxRequestBytes+1))))
	if streaming.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("streaming oversize: HTTP %d", streaming.Code)
	}
}
