package adminapi

import (
	"net/http"
	"time"

	"github.com/codeasier/go-router/internal/store"
)

type usageGroupView struct {
	Key             string   `json:"key"`
	Events          int64    `json:"events"`
	InputTokens     *int64   `json:"input_tokens"`
	OutputTokens    *int64   `json:"output_tokens"`
	TotalTokens     *int64   `json:"total_tokens"`
	UnknownCounters []string `json:"unknown_counters"`
	FirstEventAt    string   `json:"first_event_at"`
	LastEventAt     string   `json:"last_event_at"`
}

type usageSummaryView struct {
	GroupBy              string           `json:"group_by"`
	Since                string           `json:"since"`
	Until                string           `json:"until"`
	Truncated            bool             `json:"truncated"`
	UnparsableTimestamps int64            `json:"unparsable_timestamps"`
	Groups               []usageGroupView `json:"groups"`
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func newUsageGroupView(g store.UsageGroup) usageGroupView {
	unknown := make([]string, 0, 3)
	if g.InputTokens == nil {
		unknown = append(unknown, "input_tokens")
	}
	if g.OutputTokens == nil {
		unknown = append(unknown, "output_tokens")
	}
	if g.TotalTokens == nil {
		unknown = append(unknown, "total_tokens")
	}
	return usageGroupView{
		Key:             g.Key,
		Events:          g.Events,
		InputTokens:     g.InputTokens,
		OutputTokens:    g.OutputTokens,
		TotalTokens:     g.TotalTokens,
		UnknownCounters: unknown,
		FirstEventAt:    formatTime(g.FirstEventAt),
		LastEventAt:     formatTime(g.LastEventAt),
	}
}

// usageSummary aggregates usage_events for one bounded window. A null counter
// means unknown, never a lower bound; the response lists which counters are
// unknown, reports truncation instead of returning a partial total as a
// complete one, and counts rows whose occurred_at could not be parsed.
func (a *API) usageSummary(w http.ResponseWriter, r *http.Request) {
	if !allowParams(w, r, "since", "until", "group_by") {
		return
	}
	query := r.URL.Query()
	rawSince := query.Get("since")
	if rawSince == "" {
		writeError(w, http.StatusBadRequest, "invalid query")
		return
	}
	since, err := time.Parse(time.RFC3339, rawSince)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query")
		return
	}
	until := time.Now().UTC()
	if rawUntil := query.Get("until"); rawUntil != "" {
		until, err = time.Parse(time.RFC3339, rawUntil)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid query")
			return
		}
	}
	by := store.UsageByConnection
	if rawBy := query.Get("group_by"); rawBy != "" {
		by = store.UsageGroupBy(rawBy)
	}
	window := store.UsageWindow{Since: since, Until: until}
	if err := window.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid query")
		return
	}
	if window.Until.Sub(window.Since) > maxUsageWindow {
		writeError(w, http.StatusBadRequest, "window too large")
		return
	}
	summary, err := a.store.Repos().UsageSummary(r.Context(), a.store.Reader(), by, window)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	groups := make([]usageGroupView, 0, len(summary.Groups))
	for _, g := range summary.Groups {
		groups = append(groups, newUsageGroupView(g))
	}
	writeJSON(w, http.StatusOK, usageSummaryView{
		GroupBy:              string(summary.GroupBy),
		Since:                formatTime(summary.Since),
		Until:                formatTime(summary.Until),
		Truncated:            summary.Truncated,
		UnparsableTimestamps: summary.Unparsable,
		Groups:               groups,
	})
}
