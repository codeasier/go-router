package server

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/codeasier/go-router/internal/nodeconfig"
)

const (
	managementConfigPath         = "/admin/v1/config"
	managementConfigValidatePath = "/admin/v1/config/validate"
	managementExpectedRevision   = "X-Go-Router-Expected-Revision"
)

// ConfigIdentity is the metadata safe to return to an authorized operator.
type ConfigIdentity struct {
	Revision string
	Digest   string
	Ready    bool
}

// ManagementConfig operates on the exact artifact bytes received over HTTP.
// Validate must not activate a candidate. Apply must enforce the expected
// revision and return the resulting identity for this operation.
type ManagementConfig struct {
	Validate func(context.Context, []byte) (ConfigIdentity, error)
	Apply    func(context.Context, string, []byte) (ConfigIdentity, error)
}

// Callback errors may wrap these sentinels; the HTTP response never includes
// callback error details.
var (
	ErrConfigInvalid     = errors.New("invalid configuration")
	ErrConfigConflict    = errors.New("configuration conflict")
	ErrConfigTooLarge    = errors.New("configuration too large")
	ErrConfigUnavailable = errors.New("configuration unavailable")
)

// NewManagementWithConfig opts in to validation and application on the
// loopback management listener. Both operations require a distinct write key.
func NewManagementWithConfig(addr, nodeID, key, writeKey string, identity func() (string, string, bool), ops ManagementConfig) (*Server, error) {
	return newManagement(addr, nodeID, key, writeKey, identity, &ops)
}

func (ops ManagementConfig) handler(nodeID string, auth managementAuth, status http.HandlerFunc) http.HandlerFunc {
	validate := auth.require(http.MethodPost, true, func(w http.ResponseWriter, r *http.Request) {
		src, ok := readConfigArtifact(w, r)
		if !ok {
			return
		}
		identity, err := ops.Validate(r.Context(), src)
		if err != nil {
			writeConfigError(w, err)
			return
		}
		result := struct {
			Revision string  `json:"revision"`
			Digest   *string `json:"digest"`
		}{Revision: identity.Revision}
		if identity.Digest != "" {
			result.Digest = &identity.Digest
		}
		writeJSON(w, http.StatusOK, result)
	})
	apply := auth.require(http.MethodPut, true, func(w http.ResponseWriter, r *http.Request) {
		values := r.Header.Values(managementExpectedRevision)
		if len(values) != 1 || !nodeconfig.ValidRevision(values[0]) {
			http.Error(w, "invalid expected revision", http.StatusBadRequest)
			return
		}
		src, ok := readConfigArtifact(w, r)
		if !ok {
			return
		}
		identity, err := ops.Apply(r.Context(), values[0], src)
		if err != nil {
			writeConfigError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, makeNodeStatus(nodeID, identity))
	})

	// Match literal paths without ServeMux's cleaning redirects or aliases.
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case managementStatusPath:
			status(w, r)
		case managementConfigValidatePath:
			validate(w, r)
		case managementConfigPath:
			apply(w, r)
		default:
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, r)
		}
	}
}

func readConfigArtifact(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	types := r.Header.Values("Content-Type")
	if len(types) != 1 {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return nil, false
	}
	mediaType, _, err := mime.ParseMediaType(types[0])
	if err != nil || mediaType != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return nil, false
	}
	if encodings := r.Header.Values("Content-Encoding"); len(encodings) != 0 &&
		(len(encodings) != 1 || !strings.EqualFold(encodings[0], "identity")) {
		http.Error(w, "unsupported content encoding", http.StatusUnsupportedMediaType)
		return nil, false
	}
	if r.ContentLength > nodeconfig.MaxConfigBytes {
		writeConfigError(w, ErrConfigTooLarge)
		return nil, false
	}
	src, err := io.ReadAll(http.MaxBytesReader(w, r.Body, nodeconfig.MaxConfigBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeConfigError(w, ErrConfigTooLarge)
		} else {
			writeConfigError(w, ErrConfigInvalid)
		}
		return nil, false
	}
	return src, true
}

func writeConfigError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrConfigInvalid):
		http.Error(w, "invalid configuration", http.StatusBadRequest)
	case errors.Is(err, ErrConfigConflict):
		http.Error(w, "configuration conflict", http.StatusConflict)
	case errors.Is(err, ErrConfigTooLarge):
		http.Error(w, "configuration too large", http.StatusRequestEntityTooLarge)
	case errors.Is(err, ErrConfigUnavailable):
		http.Error(w, "configuration unavailable", http.StatusServiceUnavailable)
	default:
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}
