// Package-level snapshot binding is a local construction API, not discovery.
package traeflight

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	enterprise "github.com/codeasier/go-router/internal/traeenterprisewire"
	personal "github.com/codeasier/go-router/internal/traewire"
)

const (
	catalogTTL      = 10 * time.Minute // pinned SOLO TRAE_CATALOG_TTL_MS
	maxCatalogRows  = 1024
	maxCatalogField = 512      // UTF-8 bytes
	maxCatalogBytes = 64 << 10 // total projected field bytes, across all channels
)

var errCatalog = errors.New("invalid or stale Trae directory snapshot")

// CatalogPage is a projection from an operator-approved local source. Owner
// must come from the snapshot's provenance, not from the receiving route.
// Each channel may occur once. Missing channels are not fetched or inferred.
type CatalogPage struct {
	Owner   Owner
	Channel string
	Rows    []enterprise.Row
}

// boundCatalog is created once for the registered local model. No input page
// buffers, mutable row pointers, client-supplied routing or credentials survive.
type boundCatalog struct {
	owner      Owner
	observed   time.Time
	personal   personal.Target
	enterprise enterprise.Catalog
}

func (c *boundCatalog) valid(owner Owner, now time.Time) bool {
	return c != nil && c.owner == owner && !now.Before(c.observed) && now.Before(c.observed.Add(catalogTTL))
}

func validCatalogText(s string) bool {
	if len(s) > maxCatalogField || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func enterpriseOwner(o Owner) enterprise.Owner {
	return enterprise.Owner{Provider: o.Provider, ConnectionID: o.Connection, Generation: o.Generation}
}

// WithCatalog returns a new handler. A caller with an approved local snapshot
// supplies its original observation time (not injection time); reinstalling a
// snapshot cannot extend its ten-minute life. Inputs must not be modified
// during construction. Replacing a snapshot never mutates a serving handler.
// Call New without this step to retain the original empty-directory behavior.
func (h *Handler) WithCatalog(observed time.Time, pages []CatalogPage) (*Handler, error) {
	if h == nil || h.journal == nil || len(pages) == 0 || len(pages) > len(personal.Channels()) {
		return nil, errCatalog
	}
	snapshot := &boundCatalog{owner: h.owner, observed: observed}
	if !snapshot.valid(h.owner, time.Now()) {
		return nil, errCatalog
	}
	var seen [5]bool
	var docs [5]json.RawMessage
	var ep []enterprise.Page
	count, total := 0, 0
	for _, p := range pages {
		i := -1
		for j, ch := range personal.Channels() {
			if p.Channel == ch {
				i = j
				break
			}
		}
		if p.Owner != h.owner || i < 0 || seen[i] || len(p.Rows) > maxCatalogRows-count {
			return nil, errCatalog
		}
		seen[i] = true
		count += len(p.Rows)
		for _, r := range p.Rows {
			if !validCatalogText(r.ID) || !validCatalogText(r.Name) || !validCatalogText(r.Usage) {
				return nil, errCatalog
			}
			total += len(r.ID) + len(r.Name) + len(r.Usage)
			if total > maxCatalogBytes {
				return nil, errCatalog
			}
		}
		if h.owner.Provider == enterprise.Provider {
			ep = append(ep, enterprise.Page{Owner: enterpriseOwner(p.Owner), Channel: p.Channel, Rows: copyRows(p.Rows)})
		} else {
			b, err := encodePersonalPage(p.Rows)
			if err != nil {
				return nil, errCatalog
			}
			docs[i] = b
		}
	}
	if h.owner.Provider == enterprise.Provider {
		binding, err := enterprise.Bind(enterpriseOwner(h.owner), enterpriseOwner(snapshot.owner))
		if err != nil {
			return nil, errCatalog
		}
		snapshot.enterprise, err = binding.Catalog(ep)
		if err != nil {
			return nil, errCatalog
		}
	} else {
		binding, err := personal.Bind(h.owner.Provider, snapshot.owner.Provider)
		if err != nil {
			return nil, errCatalog
		}
		snapshot.personal, err = binding.Resolve(docs, h.model)
		if err != nil {
			return nil, errCatalog
		}
	}
	clone := *h
	clone.catalog = snapshot
	return &clone, nil
}

// The enterprise codec retains model/name strings. Copy their bounded contents
// so substrings of a large operator buffer do not keep that buffer alive.
func copyRows(src []enterprise.Row) []enterprise.Row {
	dst := make([]enterprise.Row, len(src))
	for i, r := range src {
		r.ID = strings.Clone(r.ID)
		r.Name = strings.Clone(r.Name)
		dst[i] = r
	}
	return dst
}

// Feed the personal codec's existing directory contract once, at construction;
// do not run a parallel implementation of its source-specific filtering.
func encodePersonalPage(rs []enterprise.Row) ([]byte, error) {
	type display struct {
		Name string `json:"display_name"`
	}
	type row struct {
		ID      string  `json:"config_name"`
		Display display `json:"display_config"`
		Usage   string  `json:"usage"`
		Remote  *bool   `json:"use_remote_service,omitempty"`
	}
	rows := make([]row, 0, len(rs))
	for _, v := range rs {
		rows = append(rows, row{v.ID, display{v.Name}, v.Usage, v.Remote})
	}
	return json.Marshal(struct {
		Rows []row `json:"config_info_list"`
	}{rows})
}
