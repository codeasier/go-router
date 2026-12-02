package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

var (
	nodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	bearerPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
)

const managementStatusPath = "/admin/v1/status"

// dataPlaneReady describes inference readiness, not process or management liveness.
// Accepted metadata alone does not make the inference path routable.
func dataPlaneReady() bool { return false }

func handleReadyz(w http.ResponseWriter, _ *http.Request) {
	ready := dataPlaneReady()
	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]bool{"ready": ready})
}

type nodeStatus struct {
	NodeID          string  `json:"node_id"`
	Ready           bool    `json:"ready"`
	AppliedRevision *string `json:"applied_revision"`
	AppliedDigest   *string `json:"applied_digest"`
}

// NewManagement builds an optional read-only HTTP listener, independent of the
// inference listener. Only a literal loopback address is accepted: this stage
// does not implement secure cross-host transport.
func NewManagement(addr, nodeID, key string) (*Server, error) {
	return NewManagementWithIdentity(addr, nodeID, key, nil)
}

// NewManagementWithIdentity reads a revision and exact-byte SHA-256 together
// from a trusted snapshot source. Missing identity evidence is reported as null.
func NewManagementWithIdentity(addr, nodeID, key string, identity func() (string, string, bool)) (*Server, error) {
	return newManagement(addr, nodeID, key, "", identity, nil)
}

func newManagement(addr, nodeID, key, writeKey string, identity func() (string, string, bool), ops *ManagementConfig) (*Server, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || !ap.Addr().IsLoopback() || ap.Addr().Zone() != "" || ap.Port() == 0 {
		return nil, errors.New("management address must be a numeric loopback address with a nonzero port")
	}
	if !nodeIDPattern.MatchString(nodeID) {
		return nil, errors.New("node ID must be 1-64 ASCII letters, digits, dots, underscores or hyphens, starting with a letter or digit")
	}
	if !validManagementKey(key) {
		return nil, errors.New("management key must be a 32-256 character bearer token")
	}

	// Handlers capture only the bearer hashes, never the configured tokens.
	auth := managementAuth{read: sha256.Sum256([]byte(key)), writeEnabled: ops != nil}
	if ops != nil {
		if !validManagementKey(writeKey) {
			return nil, errors.New("management write key must be a 32-256 character bearer token")
		}
		auth.write = sha256.Sum256([]byte(writeKey))
		if subtle.ConstantTimeCompare(auth.read[:], auth.write[:]) == 1 {
			return nil, errors.New("management read and write keys must be distinct")
		}
		if strings.Contains(nodeID, key) || strings.Contains(nodeID, writeKey) {
			return nil, errors.New("node ID must not contain a management key")
		}
		if ops.Validate == nil || ops.Apply == nil {
			return nil, errors.New("management config requires validate and apply callbacks")
		}
	}

	status := auth.require(http.MethodGet, false, func(w http.ResponseWriter, _ *http.Request) {
		current := ConfigIdentity{Ready: dataPlaneReady()}
		if identity != nil {
			current.Revision, current.Digest, current.Ready = identity()
		}
		writeJSON(w, http.StatusOK, makeNodeStatus(nodeID, current))
	})

	s := &http.Server{
		Addr:              addr,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	if ops == nil {
		mux := http.NewServeMux()
		mux.HandleFunc(managementStatusPath, status)
		s.Handler = mux
	} else {
		s.Handler = ops.handler(nodeID, auth, status)
		// Bound the entire request read and leave time to respond after it.
		s.ReadTimeout = 5 * time.Second
		s.WriteTimeout = 10 * time.Second
	}
	return &Server{httpServer: s}, nil
}

func makeNodeStatus(nodeID string, current ConfigIdentity) nodeStatus {
	status := nodeStatus{NodeID: nodeID, Ready: current.Ready}
	if current.Revision != "" {
		status.AppliedRevision = &current.Revision
		if current.Digest != "" {
			status.AppliedDigest = &current.Digest
		}
	}
	return status
}

func validManagementKey(key string) bool {
	return len(key) >= 32 && len(key) <= 256 && bearerPattern.MatchString(key)
}

type managementAuth struct {
	read, write  [sha256.Size]byte
	writeEnabled bool
}

func (a managementAuth) require(method string, writeRequired bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		readMatch, writeMatch := 0, 0
		if got, ok := managementBearerHash(r); ok {
			readMatch = subtle.ConstantTimeCompare(got[:], a.read[:])
			if a.writeEnabled {
				writeMatch = subtle.ConstantTimeCompare(got[:], a.write[:])
			}
		}
		var message string
		var status int
		switch {
		case readMatch|writeMatch == 0:
			w.Header().Set("WWW-Authenticate", "Bearer")
			message, status = "unauthorized", http.StatusUnauthorized
		case writeRequired && writeMatch == 0:
			message, status = "forbidden", http.StatusForbidden
		case r.Method != method:
			w.Header().Set("Allow", method)
			message, status = "method not allowed", http.StatusMethodNotAllowed
		default:
			next(w, r)
			return
		}
		if a.writeEnabled && r.ProtoMajor == 1 && r.ContentLength != 0 {
			// Respond without waiting for net/http to drain a rejected upload.
			w.Header().Set("Connection", "close")
		}
		http.Error(w, message, status)
	}
}

func managementBearerHash(r *http.Request) ([sha256.Size]byte, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return [sha256.Size]byte{}, false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(token) > 256 {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256([]byte(token)), true
}
