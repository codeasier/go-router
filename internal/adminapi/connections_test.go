package adminapi

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/store"
)

const createBody = `{
	"id": "c2",
	"provider": "volce",
	"auth_type": "api_key",
	"display_name": "second",
	"account_identity": "acct-2",
	"priority": 5,
	"enabled": true,
	"credential_ref": "9router:providerConnections:c2",
	"metadata": {"region": "cn"},
	"models": [{"model": "doubao-pro", "upstream_model": "doubao-pro-32k", "enabled": true}]
}`

func TestConnectionCreateReadReplaceDelete(t *testing.T) {
	api := newTestAPI(t, newTestStore(t, store.Options{}))

	created := handleJSON(t, api, http.MethodPost, ConnectionsPath, createBody)
	if created.Code != http.StatusCreated {
		t.Fatalf("create: HTTP %d %s", created.Code, created.Body)
	}
	var view connectionView
	decode(t, created, &view)
	if view.ID != "c2" || view.Provider != "volce" || view.AuthType != "api_key" || view.Priority != 5 ||
		!view.Enabled || view.NodeID != "" || view.SealedSecretPresent ||
		view.CredentialRef != "9router:providerConnections:c2" || view.MetadataRedacted {
		t.Fatalf("created view = %+v", view)
	}
	if len(view.Models) != 1 || view.Models[0].Model != "doubao-pro" || view.Models[0].UpstreamModel != "doubao-pro-32k" || !view.Models[0].Enabled {
		t.Fatalf("created models = %+v", view.Models)
	}
	if string(view.Metadata) != `{"region":"cn"}` {
		t.Fatalf("created metadata = %s", view.Metadata)
	}
	if view.CreatedAt == "" || view.UpdatedAt == "" {
		t.Fatalf("created timestamps = %q %q", view.CreatedAt, view.UpdatedAt)
	}

	read := handle(t, api, http.MethodGet, ConnectionsPath+"/c2", nil)
	if read.Code != http.StatusOK {
		t.Fatalf("read: HTTP %d %s", read.Code, read.Body)
	}
	var readView connectionView
	decode(t, read, &readView)
	if readView.ID != "c2" || len(readView.Models) != 1 {
		t.Fatalf("read view = %+v", readView)
	}

	listed := handle(t, api, http.MethodGet, ConnectionsPath, nil)
	if listed.Code != http.StatusOK {
		t.Fatalf("list: HTTP %d %s", listed.Code, listed.Body)
	}
	var list struct {
		Connections []connectionView `json:"connections"`
	}
	decode(t, listed, &list)
	if len(list.Connections) != 1 || list.Connections[0].ID != "c2" {
		t.Fatalf("list = %+v", list.Connections)
	}

	replaced := handleJSON(t, api, http.MethodPut, ConnectionsPath+"/c2", `{
		"provider": "volce",
		"auth_type": "api_key",
		"display_name": "renamed",
		"priority": 1,
		"enabled": false,
		"credential_ref": "9router:providerConnections:c2",
		"metadata": {"region": "sgp"},
		"models": []
	}`)
	if replaced.Code != http.StatusOK {
		t.Fatalf("replace: HTTP %d %s", replaced.Code, replaced.Body)
	}
	var replacedView connectionView
	decode(t, replaced, &replacedView)
	if replacedView.DisplayName != "renamed" || replacedView.Priority != 1 || replacedView.Enabled ||
		replacedView.AccountIdentity != "" || replacedView.NodeID != "" || len(replacedView.Models) != 0 ||
		string(replacedView.Metadata) != `{"region":"sgp"}` {
		t.Fatalf("replaced view = %+v", replacedView)
	}

	deleted := handle(t, api, http.MethodDelete, ConnectionsPath+"/c2", nil)
	if deleted.Code != http.StatusNoContent || deleted.Body.Len() != 0 {
		t.Fatalf("delete: HTTP %d %s", deleted.Code, deleted.Body)
	}
	if gone := handle(t, api, http.MethodGet, ConnectionsPath+"/c2", nil); gone.Code != http.StatusNotFound {
		t.Fatalf("read after delete: HTTP %d %s", gone.Code, gone.Body)
	}
}

func TestConnectionConflictAndNotFound(t *testing.T) {
	s := newTestStore(t, store.Options{})
	seedConnection(t, s, testConnection("c1"))
	api := newTestAPI(t, s)

	duplicate := handleJSON(t, api, http.MethodPost, ConnectionsPath, createBody)
	if duplicate.Code != http.StatusCreated {
		t.Fatalf("seed create: HTTP %d %s", duplicate.Code, duplicate.Body)
	}
	again := handleJSON(t, api, http.MethodPost, ConnectionsPath, createBody)
	if again.Code != http.StatusConflict || strings.TrimSpace(again.Body.String()) != "conflict" {
		t.Errorf("duplicate create: HTTP %d %s", again.Code, again.Body)
	}
	if w := handleJSON(t, api, http.MethodPut, ConnectionsPath+"/nope",
		`{"id":"nope","provider":"volce","auth_type":"none","metadata":{}}`); w.Code != http.StatusNotFound ||
		strings.TrimSpace(w.Body.String()) != "not found" {
		t.Errorf("replace unknown: HTTP %d %s", w.Code, w.Body)
	}
	if w := handle(t, api, http.MethodDelete, ConnectionsPath+"/nope", nil); w.Code != http.StatusNotFound ||
		strings.TrimSpace(w.Body.String()) != "not found" {
		t.Errorf("delete unknown: HTTP %d %s", w.Code, w.Body)
	}
}

func TestConnectionCreateRejectsInvalidDocuments(t *testing.T) {
	api := newTestAPI(t, newTestStore(t, store.Options{}))
	for name, body := range map[string]string{
		"missing metadata":       `{"id":"c2","provider":"volce","auth_type":"none"}`,
		"metadata not an object": `{"id":"c2","provider":"volce","auth_type":"none","metadata":[1,2]}`,
		"metadata carries a key": `{"id":"c2","provider":"volce","auth_type":"none","metadata":{"api_key":"leaked"}}`,
		"unknown auth type":      `{"id":"c2","provider":"volce","auth_type":"basic","metadata":{}}`,
		"credential needs ref":   `{"id":"c2","provider":"volce","auth_type":"api_key","metadata":{}}`,
		"literal credential ref": `{"id":"c2","provider":"volce","auth_type":"api_key","credential_ref":"sk-live-abcdef","metadata":{}}`,
		"unknown field":          `{"id":"c2","provider":"volce","auth_type":"none","metadata":{},"secret":"leaked"}`,
		"unknown credential key": `{"id":"c2","provider":"volce","auth_type":"none","metadata":{},"api_key":"leaked"}`,
		"trailing content":       `{"id":"c2","provider":"volce","auth_type":"none","metadata":{}}{}`,
		"not an object":          `["c2"]`,
		"empty body":             ``,
		"missing id":             `{"provider":"volce","auth_type":"none","metadata":{}}`,
		"negative priority":      `{"id":"c2","provider":"volce","auth_type":"none","priority":-1,"metadata":{}}`,
		"duplicate model":        `{"id":"c2","provider":"volce","auth_type":"none","metadata":{},"models":[{"model":"m"},{"model":"m"}]}`,
	} {
		w := handleJSON(t, api, http.MethodPost, ConnectionsPath, body)
		if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != "invalid request" {
			t.Errorf("%s: HTTP %d %s", name, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "leaked") || strings.Contains(w.Body.String(), "sk-live") {
			t.Errorf("%s echoed request material: %s", name, w.Body)
		}
	}
	if w := handle(t, api, http.MethodGet, ConnectionsPath, nil); !strings.Contains(w.Body.String(), `"connections":[]`) {
		t.Errorf("rejected documents were stored: %s", w.Body)
	}
}

func TestConnectionReplacePreservesSealedSecret(t *testing.T) {
	s := newTestStore(t, store.Options{Keyring: testKeyring()})
	sealed, err := s.SealSecret(testKeyID, []byte(testSecret))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	connection := testConnection("c1")
	connection.Secret = sealed
	seedConnection(t, s, connection)
	api := newTestAPI(t, s)

	replaced := handleJSON(t, api, http.MethodPut, ConnectionsPath+"/c1", `{
		"provider": "volce",
		"auth_type": "api_key",
		"display_name": "renamed",
		"metadata": {"region": "cn"}
	}`)
	if replaced.Code != http.StatusOK {
		t.Fatalf("replace: HTTP %d %s", replaced.Code, replaced.Body)
	}
	var view connectionView
	decode(t, replaced, &view)
	if !view.SealedSecretPresent || view.DisplayName != "renamed" || view.CredentialRef != "" {
		t.Fatalf("replaced view = %+v", view)
	}
	stored, err := s.Repos().GetConnection(t.Context(), s.Reader(), "c1")
	if err != nil {
		t.Fatalf("read stored connection: %v", err)
	}
	if !stored.Secret.Equal(sealed) {
		t.Error("replacement cleared or changed the sealed secret")
	}
}

func TestConnectionNodeMustReferenceProviderNode(t *testing.T) {
	s := newTestStore(t, store.Options{})
	api := newTestAPI(t, s)
	const body = `{"id":"c2","provider":"volce","auth_type":"none","node_id":"west-1","metadata":{}}`

	if w := handleJSON(t, api, http.MethodPost, ConnectionsPath, body); w.Code != http.StatusBadRequest ||
		strings.TrimSpace(w.Body.String()) != "invalid request" {
		t.Fatalf("unknown node: HTTP %d %s", w.Code, w.Body)
	}
	seedProvider(t, s, store.ProviderNode{ID: "west-1", Kind: "openai", Name: "primary", Metadata: testMetadata})
	created := handleJSON(t, api, http.MethodPost, ConnectionsPath, body)
	if created.Code != http.StatusCreated {
		t.Fatalf("known node: HTTP %d %s", created.Code, created.Body)
	}
	var view connectionView
	decode(t, created, &view)
	if view.NodeID != "west-1" {
		t.Fatalf("view = %+v", view)
	}
	if w := handleJSON(t, api, http.MethodPut, ConnectionsPath+"/c2",
		`{"provider":"volce","auth_type":"none","node_id":"east-1","metadata":{}}`); w.Code != http.StatusBadRequest {
		t.Errorf("replace with unknown node: HTTP %d %s", w.Code, w.Body)
	}
}

func TestConnectionReplaceRejectsBodyIdentifier(t *testing.T) {
	api := newTestAPI(t, newTestStore(t, store.Options{}))
	w := handleJSON(t, api, http.MethodPut, ConnectionsPath+"/c1",
		`{"id":"c2","provider":"volce","auth_type":"none","metadata":{}}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("mismatched body id: HTTP %d %s", w.Code, w.Body)
	}
}

func TestConnectionRoutesRejectQueryParameters(t *testing.T) {
	s := newTestStore(t, store.Options{})
	seedConnection(t, s, testConnection("c1"))
	api := newTestAPI(t, s)
	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, ConnectionsPath + "?id=c1"},
		{http.MethodGet, ConnectionsPath + "/c1?access_token=leaked"},
		{http.MethodGet, ConnectionsPath + "?id=c1&id=c2"},
		{http.MethodGet, ProvidersPath + "?id=p1"},
		{http.MethodDelete, ConnectionsPath + "/c1?force=1"},
	} {
		w := handle(t, api, tc.method, tc.target, nil)
		if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != "invalid query" {
			t.Errorf("%s %s: HTTP %d %s", tc.method, tc.target, w.Code, w.Body)
		}
	}
}

func TestConnectionIdentifierWithSlashIsAddressable(t *testing.T) {
	s := newTestStore(t, store.Options{})
	connection := testConnection("tenant/c1")
	seedConnection(t, s, connection)
	api := newTestAPI(t, s)

	w := handle(t, api, http.MethodGet, ConnectionsPath+"/tenant%2Fc1", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("encoded identifier: HTTP %d %s", w.Code, w.Body)
	}
	var view connectionView
	decode(t, w, &view)
	if view.ID != "tenant/c1" {
		t.Fatalf("view = %+v", view)
	}
	if _, ok := api.Match(ConnectionsPath + "/tenant/c1"); ok {
		t.Error("an unencoded slash in the identifier must not be a route")
	}
}

func TestMetadataRedactionDefendsAgainstDirectRows(t *testing.T) {
	s := newTestStore(t, store.Options{})
	seedConnection(t, s, testConnection("c1"))
	err := s.Write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			`UPDATE connections SET metadata = ? WHERE id = ?`,
			`{"api_key":"leaked-marker"}`, "c1")
		return err
	})
	if err != nil {
		t.Fatalf("write unsafe metadata: %v", err)
	}
	api := newTestAPI(t, s)
	w := handle(t, api, http.MethodGet, ConnectionsPath+"/c1", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("read: HTTP %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "leaked-marker") {
		t.Errorf("response leaked metadata: %s", w.Body)
	}
	var view connectionView
	decode(t, w, &view)
	if !view.MetadataRedacted || string(view.Metadata) != "null" {
		t.Errorf("metadata = %s redacted = %v", view.Metadata, view.MetadataRedacted)
	}
}

func TestCredentialReferenceRedactionDefendsAgainstDirectRows(t *testing.T) {
	s := newTestStore(t, store.Options{})
	seedConnection(t, s, testConnection("c1"))
	err := s.Write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			`UPDATE connections SET credential_ref = ? WHERE id = ?`,
			"sk-live-leaked-marker", "c1")
		return err
	})
	if err != nil {
		t.Fatalf("write unsafe credential reference: %v", err)
	}
	api := newTestAPI(t, s)
	for _, target := range []string{ConnectionsPath, ConnectionsPath + "/c1"} {
		w := handle(t, api, http.MethodGet, target, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d %s", target, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "leaked-marker") {
			t.Errorf("%s echoed a literal credential: %s", target, w.Body)
		}
		var view connectionView
		if target == ConnectionsPath {
			var list struct {
				Connections []connectionView `json:"connections"`
			}
			decode(t, w, &list)
			if len(list.Connections) != 1 {
				t.Fatalf("connections = %+v", list.Connections)
			}
			view = list.Connections[0]
		} else {
			decode(t, w, &view)
		}
		if view.CredentialRef != "" || !view.CredentialRefRedacted {
			t.Errorf("%s: credential_ref = %q redacted = %v", target, view.CredentialRef, view.CredentialRefRedacted)
		}
	}
}

func TestProvidersList(t *testing.T) {
	s := newTestStore(t, store.Options{})
	seedProvider(t, s, store.ProviderNode{ID: "p1", Kind: "openai", Name: "primary", BaseURL: "https://example.test/v1", Metadata: testMetadata})
	api := newTestAPI(t, s)

	w := handle(t, api, http.MethodGet, ProvidersPath, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list: HTTP %d %s", w.Code, w.Body)
	}
	var list struct {
		Providers []providerView `json:"providers"`
	}
	decode(t, w, &list)
	if len(list.Providers) != 1 {
		t.Fatalf("providers = %+v", list.Providers)
	}
	got := list.Providers[0]
	if got.ID != "p1" || got.Kind != "openai" || got.Name != "primary" || got.BaseURL != "https://example.test/v1" ||
		got.MetadataRedacted || string(got.Metadata) != testMetadata {
		t.Fatalf("provider view = %+v", got)
	}
}

func TestProvidersListRedactsUnsafeMetadata(t *testing.T) {
	s := newTestStore(t, store.Options{})
	seedProvider(t, s, store.ProviderNode{ID: "p1", Kind: "openai", Name: "primary", Metadata: testMetadata})
	err := s.Write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			`UPDATE provider_nodes SET metadata = ? WHERE id = ?`,
			`{"authorization":"leaked-marker"}`, "p1")
		return err
	})
	if err != nil {
		t.Fatalf("write unsafe metadata: %v", err)
	}
	api := newTestAPI(t, s)
	w := handle(t, api, http.MethodGet, ProvidersPath, nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "leaked-marker") {
		t.Fatalf("provider response = HTTP %d %s", w.Code, w.Body)
	}
	var list struct {
		Providers []providerView `json:"providers"`
	}
	decode(t, w, &list)
	if len(list.Providers) != 1 || !list.Providers[0].MetadataRedacted || string(list.Providers[0].Metadata) != "null" {
		t.Fatalf("providers = %+v", list.Providers)
	}
}

func TestProvidersListRedactsUnsafeBaseURL(t *testing.T) {
	s := newTestStore(t, store.Options{})
	seedProvider(t, s, store.ProviderNode{ID: "p1", Kind: "openai", Name: "primary", BaseURL: "https://example.test/v1", Metadata: testMetadata})
	err := s.Write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			`UPDATE provider_nodes SET base_url = ? WHERE id = ?`,
			"https://operator:leaked-marker@example.test/v1", "p1")
		return err
	})
	if err != nil {
		t.Fatalf("write unsafe base url: %v", err)
	}
	api := newTestAPI(t, s)
	w := handle(t, api, http.MethodGet, ProvidersPath, nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "leaked-marker") {
		t.Fatalf("provider response = HTTP %d %s", w.Code, w.Body)
	}
	var list struct {
		Providers []providerView `json:"providers"`
	}
	decode(t, w, &list)
	if len(list.Providers) != 1 || list.Providers[0].BaseURL != "" || !list.Providers[0].BaseURLRedacted {
		t.Fatalf("providers = %+v", list.Providers)
	}
}

func TestUsageSummaryReportsUnparsableTimestamps(t *testing.T) {
	s := newTestStore(t, store.Options{})
	seedUsage(t, s, "e1", "2026-12-02T10:00:00Z", "c1", "p1", "m1", int64Ptr(1), int64Ptr(1), int64Ptr(2))
	seedUsage(t, s, "e2", "not-a-timestamp", "c1", "p1", "m1", int64Ptr(1), int64Ptr(1), int64Ptr(2))
	api := newTestAPI(t, s)

	w := handle(t, api, http.MethodGet, UsageSummaryPath+"?since=2026-12-01T00%3A00%3A00Z", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("summary: HTTP %d %s", w.Code, w.Body)
	}
	var view usageSummaryView
	decode(t, w, &view)
	if view.UnparsableTimestamps != 1 || len(view.Groups) != 1 || view.Groups[0].Events != 1 {
		t.Fatalf("summary = %+v", view)
	}
}

func TestUsageSummaryAggregates(t *testing.T) {
	s := newTestStore(t, store.Options{})
	seedUsage(t, s, "e1", "2026-12-04T10:00:00Z", "c1", "p1", "m1", int64Ptr(3), int64Ptr(4), int64Ptr(7))
	seedUsage(t, s, "e2", "2026-12-04T10:00:30Z", "c1", "p1", "m2", int64Ptr(1), int64Ptr(2), int64Ptr(3))
	seedUsage(t, s, "e3", "2026-12-04T10:01:00Z", "c2", "p2", "m1", nil, int64Ptr(20), int64Ptr(20))
	seedUsage(t, s, "e4", "2026-12-04T09:00:00Z", "c3", "p3", "m3", int64Ptr(100), int64Ptr(100), int64Ptr(200))
	api := newTestAPI(t, s)

	w := handle(t, api, http.MethodGet,
		UsageSummaryPath+"?since=2026-12-04T09%3A30%3A00Z&until=2026-12-04T10%3A30%3A00Z&group_by=connection", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("summary: HTTP %d %s", w.Code, w.Body)
	}
	var view usageSummaryView
	decode(t, w, &view)
	if view.GroupBy != "connection" || view.Truncated || len(view.Groups) != 2 {
		t.Fatalf("summary = %+v", view)
	}
	if view.Since != "2026-12-04T09:30:00Z" || view.Until != "2026-12-04T10:30:00Z" {
		t.Errorf("window = %s..%s", view.Since, view.Until)
	}
	first, second := view.Groups[0], view.Groups[1]
	if first.Key != "c1" || first.Events != 2 || *first.InputTokens != 4 || *first.OutputTokens != 6 || *first.TotalTokens != 10 ||
		len(first.UnknownCounters) != 0 || first.FirstEventAt != "2026-12-04T10:00:00Z" || first.LastEventAt != "2026-12-04T10:00:30Z" {
		t.Errorf("c1 group = %+v", first)
	}
	if second.Key != "c2" || second.Events != 1 || second.InputTokens != nil ||
		len(second.UnknownCounters) != 1 || second.UnknownCounters[0] != "input_tokens" {
		t.Errorf("c2 group = %+v", second)
	}
}

func TestUsageSummaryDefaultsToConnectionAndNow(t *testing.T) {
	s := newTestStore(t, store.Options{})
	seedUsage(t, s, "e1", "2026-12-02T10:00:00Z", "c1", "p1", "m1", int64Ptr(1), int64Ptr(1), int64Ptr(2))
	api := newTestAPI(t, s)

	w := handle(t, api, http.MethodGet, UsageSummaryPath+"?since=2026-12-01T00%3A00%3A00Z", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("summary: HTTP %d %s", w.Code, w.Body)
	}
	var view usageSummaryView
	decode(t, w, &view)
	if view.GroupBy != "connection" || len(view.Groups) != 1 || view.Groups[0].Key != "c1" {
		t.Fatalf("summary = %+v", view)
	}
	if view.Until == "" {
		t.Error("default until is empty")
	}
}

func TestUsageSummaryRejectsInvalidQueries(t *testing.T) {
	api := newTestAPI(t, newTestStore(t, store.Options{}))
	for name, target := range map[string]string{
		"missing since":     UsageSummaryPath,
		"empty since":       UsageSummaryPath + "?since=",
		"bad since":         UsageSummaryPath + "?since=yesterday",
		"bad until":         UsageSummaryPath + "?since=2026-12-04T09%3A00%3A00Z&until=soon",
		"until before":      UsageSummaryPath + "?since=2026-12-04T09%3A00%3A00Z&until=2026-12-04T08%3A00%3A00Z",
		"window too large":  UsageSummaryPath + "?since=2026-01-01T00%3A00%3A00Z&until=2026-12-04T00%3A00%3A00Z",
		"unknown parameter": UsageSummaryPath + "?since=2026-12-04T09%3A00%3A00Z&limit=10",
		"duplicate since":   UsageSummaryPath + "?since=2026-12-04T09%3A00%3A00Z&since=2026-12-04T10%3A00%3A00Z",
	} {
		w := handle(t, api, http.MethodGet, target, nil)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: HTTP %d %s", name, w.Code, w.Body)
		}
	}
	if w := handle(t, api, http.MethodGet, UsageSummaryPath+"?since=2026-12-04T09%3A00%3A00Z&group_by=tenant", nil); w.Code != http.StatusBadRequest {
		t.Errorf("unknown group_by: HTTP %d %s", w.Code, w.Body)
	}
}

func TestUsageSummaryReportsTruncation(t *testing.T) {
	s := newTestStore(t, store.Options{})
	rows := make([]usageRow, 0, store.MaxUsageGroups+1)
	for i := 0; i <= store.MaxUsageGroups; i++ {
		rows = append(rows, usageRow{
			id: fmt.Sprintf("e%05d", i), occurredAt: "2026-12-02T10:00:00Z",
			connection: fmt.Sprintf("c%05d", i), provider: "p1", model: "m1",
			input: int64Ptr(1), output: int64Ptr(1), total: int64Ptr(2),
		})
	}
	seedUsageRows(t, s, rows...)
	api := newTestAPI(t, s)
	w := handle(t, api, http.MethodGet, UsageSummaryPath+"?since=2026-12-01T00%3A00%3A00Z", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("summary: HTTP %d %s", w.Code, w.Body)
	}
	var view usageSummaryView
	decode(t, w, &view)
	if !view.Truncated || len(view.Groups) != store.MaxUsageGroups {
		t.Fatalf("truncated = %v with %d groups", view.Truncated, len(view.Groups))
	}
}

func int64Ptr(value int64) *int64 { return &value }
