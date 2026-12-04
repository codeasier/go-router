package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/codeasier/go-router/internal/store"
)

type modelView struct {
	Model         string `json:"model"`
	UpstreamModel string `json:"upstream_model"`
	Enabled       bool   `json:"enabled"`
}

// connectionView is the only connection shape this API returns. It carries no
// secret material: the sealed algorithm, key ID and ciphertext stay in the
// database, and only the presence of a sealed secret is reported.
type connectionView struct {
	ID                    string          `json:"id"`
	Provider              string          `json:"provider"`
	AuthType              string          `json:"auth_type"`
	DisplayName           string          `json:"display_name"`
	AccountIdentity       string          `json:"account_identity"`
	Priority              int             `json:"priority"`
	Enabled               bool            `json:"enabled"`
	NodeID                string          `json:"node_id"`
	CredentialRef         string          `json:"credential_ref"`
	CredentialRefRedacted bool            `json:"credential_ref_redacted,omitempty"`
	SealedSecretPresent   bool            `json:"sealed_secret_present"`
	Metadata              json.RawMessage `json:"metadata"`
	MetadataRedacted      bool            `json:"metadata_redacted,omitempty"`
	Models                []modelView     `json:"models"`
	CreatedAt             string          `json:"created_at"`
	UpdatedAt             string          `json:"updated_at"`
}

func newConnectionView(c store.Connection) connectionView {
	view := connectionView{
		ID:                  c.ID,
		Provider:            c.Provider,
		AuthType:            c.AuthType,
		DisplayName:         c.DisplayName,
		AccountIdentity:     c.AccountIdentity,
		Priority:            c.Priority,
		Enabled:             c.Enabled,
		NodeID:              c.NodeID,
		CredentialRef:       c.CredentialRef,
		SealedSecretPresent: len(c.Secret.Ciphertext) > 0,
		Models:              make([]modelView, 0, len(c.Models)),
		CreatedAt:           c.CreatedAt,
		UpdatedAt:           c.UpdatedAt,
	}
	for _, m := range c.Models {
		view.Models = append(view.Models, modelView{Model: m.Model, UpstreamModel: m.UpstreamModel, Enabled: m.Enabled})
	}
	view.Metadata, view.MetadataRedacted = safeMetadata(c.Metadata)
	// A reference that no longer passes the repository check is not echoed: a
	// row written outside the repositories can hold a literal key here.
	if c.CredentialRef != "" && store.ValidateCredentialRef(c.CredentialRef) != nil {
		view.CredentialRef, view.CredentialRefRedacted = "", true
	}
	return view
}

type modelRequest struct {
	Model         string `json:"model"`
	UpstreamModel string `json:"upstream_model"`
	Enabled       bool   `json:"enabled"`
}

// connectionRequest is a full connection document. It has no field for secret
// material, so an unknown-field decode refuses any attempt to send one. Omitted
// fields take their zero value: a replacement is a full replacement.
type connectionRequest struct {
	ID              string          `json:"id"`
	Provider        string          `json:"provider"`
	AuthType        string          `json:"auth_type"`
	DisplayName     string          `json:"display_name"`
	AccountIdentity string          `json:"account_identity"`
	Priority        int             `json:"priority"`
	Enabled         bool            `json:"enabled"`
	NodeID          string          `json:"node_id"`
	CredentialRef   string          `json:"credential_ref"`
	Metadata        json.RawMessage `json:"metadata"`
	Models          []modelRequest  `json:"models"`
}

func (req connectionRequest) record(id string) store.Connection {
	record := store.Connection{
		ID:              id,
		Provider:        req.Provider,
		AuthType:        req.AuthType,
		DisplayName:     req.DisplayName,
		AccountIdentity: req.AccountIdentity,
		Priority:        req.Priority,
		Enabled:         req.Enabled,
		NodeID:          req.NodeID,
		CredentialRef:   req.CredentialRef,
		Metadata:        string(req.Metadata),
		Models:          make([]store.ConnectionModel, 0, len(req.Models)),
	}
	for _, m := range req.Models {
		record.Models = append(record.Models, store.ConnectionModel{Model: m.Model, UpstreamModel: m.UpstreamModel, Enabled: m.Enabled})
	}
	return record
}

// requireKnownNode refuses a connection that points at a provider node this
// store does not have. The schema would reject it as a foreign-key failure,
// which is a client mistake rather than a server fault.
func (a *API) requireKnownNode(ctx context.Context, q store.Queryer, nodeID string) error {
	if nodeID == "" {
		return nil
	}
	if _, err := a.store.Repos().GetProviderNode(ctx, q, nodeID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%w: unknown provider node", store.ErrInvalid)
		}
		return err
	}
	return nil
}

func (a *API) listConnections(w http.ResponseWriter, r *http.Request) {
	if !allowParams(w, r) {
		return
	}
	list, err := a.store.Repos().ListConnections(r.Context(), a.store.Reader())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	views := make([]connectionView, 0, len(list))
	for _, c := range list {
		views = append(views, newConnectionView(c))
	}
	writeJSON(w, http.StatusOK, struct {
		Connections []connectionView `json:"connections"`
	}{Connections: views})
}

func (a *API) getConnection(w http.ResponseWriter, r *http.Request, id string) {
	if !allowParams(w, r) {
		return
	}
	c, err := a.store.Repos().GetConnection(r.Context(), a.store.Reader(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newConnectionView(c))
}

func (a *API) createConnection(w http.ResponseWriter, r *http.Request) {
	if !allowParams(w, r) {
		return
	}
	raw, ok := readJSONBody(w, r)
	if !ok {
		return
	}
	var req connectionRequest
	if err := decodeStrict(raw, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	record := req.record(req.ID)
	var view connectionView
	err := a.store.Write(r.Context(), func(tx *sql.Tx) error {
		if err := a.requireKnownNode(r.Context(), tx, record.NodeID); err != nil {
			return err
		}
		if err := a.store.Repos().CreateConnection(r.Context(), tx, record); err != nil {
			return err
		}
		saved, err := a.store.Repos().GetConnection(r.Context(), tx, record.ID)
		if err != nil {
			return err
		}
		view = newConnectionView(saved)
		return nil
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, view)
}

func (a *API) replaceConnection(w http.ResponseWriter, r *http.Request, id string) {
	if !allowParams(w, r) {
		return
	}
	raw, ok := readJSONBody(w, r)
	if !ok {
		return
	}
	var req connectionRequest
	if err := decodeStrict(raw, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if req.ID != "" && req.ID != id {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	record := req.record(id)
	var view connectionView
	err := a.store.Write(r.Context(), func(tx *sql.Tx) error {
		existing, err := a.store.Repos().GetConnection(r.Context(), tx, id)
		if err != nil {
			return err
		}
		if err := a.requireKnownNode(r.Context(), tx, record.NodeID); err != nil {
			return err
		}
		// No document carries secret material, so a replacement preserves the
		// sealed secret already stored instead of clearing it.
		record.Secret = existing.Secret
		if err := a.store.Repos().UpdateConnection(r.Context(), tx, record); err != nil {
			return err
		}
		saved, err := a.store.Repos().GetConnection(r.Context(), tx, id)
		if err != nil {
			return err
		}
		view = newConnectionView(saved)
		return nil
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (a *API) deleteConnection(w http.ResponseWriter, r *http.Request, id string) {
	if !allowParams(w, r) {
		return
	}
	err := a.store.Write(r.Context(), func(tx *sql.Tx) error {
		return a.store.Repos().DeleteConnection(r.Context(), tx, id)
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
