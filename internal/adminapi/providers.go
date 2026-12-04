package adminapi

import (
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/codeasier/go-router/internal/store"
)

// providerView is the only provider node shape this API returns.
type providerView struct {
	ID               string          `json:"id"`
	Kind             string          `json:"kind"`
	Name             string          `json:"name"`
	BaseURL          string          `json:"base_url"`
	BaseURLRedacted  bool            `json:"base_url_redacted,omitempty"`
	Metadata         json.RawMessage `json:"metadata"`
	MetadataRedacted bool            `json:"metadata_redacted,omitempty"`
	CreatedAt        string          `json:"created_at"`
	UpdatedAt        string          `json:"updated_at"`
}

func newProviderView(n store.ProviderNode) providerView {
	view := providerView{
		ID:        n.ID,
		Kind:      n.Kind,
		Name:      n.Name,
		BaseURL:   n.BaseURL,
		CreatedAt: n.CreatedAt,
		UpdatedAt: n.UpdatedAt,
	}
	view.Metadata, view.MetadataRedacted = safeMetadata(n.Metadata)
	view.BaseURL, view.BaseURLRedacted = safeBaseURL(n.BaseURL)
	return view
}

// safeBaseURL returns a base URL only while it still satisfies the repository
// rule: http or https, a host, and no embedded credentials. A row written
// outside the repositories can carry a userinfo credential, which must not be
// echoed.
func safeBaseURL(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return "", true
	}
	return raw, false
}

// listProviders is read-only. Provider node writes stay out of this issue: the
// mutation surface of the admin API is deliberately limited to connections.
func (a *API) listProviders(w http.ResponseWriter, r *http.Request) {
	if !allowParams(w, r) {
		return
	}
	nodes, err := a.store.Repos().ListProviderNodes(r.Context(), a.store.Reader())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	views := make([]providerView, 0, len(nodes))
	for _, n := range nodes {
		views = append(views, newProviderView(n))
	}
	writeJSON(w, http.StatusOK, struct {
		Providers []providerView `json:"providers"`
	}{Providers: views})
}
