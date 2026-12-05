package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/codeasier/go-router/internal/adminapi"
	"github.com/codeasier/go-router/internal/observability"
)

var (
	nodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	bearerPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
)

const (
	managementStatusPath = "/admin/v1/status"
	// maxServiceKeys bounds the recognized service-key set so a misconfigured
	// environment cannot turn one request into an unbounded comparison loop.
	maxServiceKeys = 64
)

// dataPlaneReady describes inference readiness, not process or management liveness.
// Accepted metadata alone does not make the inference path routable.
func dataPlaneReady() bool { return false }

type nodeStatus struct {
	NodeID          string   `json:"node_id"`
	Ready           bool     `json:"ready"`
	AppliedRevision *string  `json:"applied_revision"`
	AppliedDigest   *string  `json:"applied_digest"`
	Capabilities    []string `json:"capabilities,omitempty"`
}

// ManagementOptions configures the loopback management listener. Every field
// beyond Addr, NodeID and Key is opt in: a listener built without Config or
// Admin serves status only, exactly as before.
type ManagementOptions struct {
	// Addr is a numeric loopback address with a nonzero port.
	Addr string
	// NodeID is a stable, nonsecret node identifier.
	NodeID string
	// Key is the read bearer token.
	Key string
	// WriteKey is the write bearer token. It requires Config.
	WriteKey string
	// ServiceKeys are bearer tokens this listener recognizes as service keys.
	// A service key authenticates but holds no management capability: every
	// admin route answers it with 403, reads included. Listing them makes
	// "a service key cannot mutate configuration" an explicit, auditable rule
	// instead of an accident of unknown-token rejection.
	ServiceKeys []string
	// Identity reads the applied revision and digest from a trusted source.
	Identity func() (string, string, bool)
	// Config mounts the configuration validate and apply endpoints.
	Config *ManagementConfig
	// Admin mounts the M3.3 admin API over a verified store.
	Admin *adminapi.API
	// Observability carries the shared metrics, access log, readiness and drain
	// state. A nil value keeps the listener exactly as it was.
	Observability *ListenerOptions
	// Capabilities is the node's advertised capability inventory. It is
	// reported verbatim in the status document so a fleet controller can
	// compare nodes without reading their configuration.
	Capabilities []string
}

// NewManagement builds an optional read-only HTTP listener, independent of the
// inference listener. Only a literal loopback address is accepted: this stage
// does not implement secure cross-host transport.
func NewManagement(addr, nodeID, key string) (*Server, error) {
	return newManagement(ManagementOptions{Addr: addr, NodeID: nodeID, Key: key})
}

// NewManagementWithIdentity reads a revision and exact-byte SHA-256 together
// from a trusted snapshot source. Missing identity evidence is reported as null.
func NewManagementWithIdentity(addr, nodeID, key string, identity func() (string, string, bool)) (*Server, error) {
	return newManagement(ManagementOptions{Addr: addr, NodeID: nodeID, Key: key, Identity: identity})
}

// NewManagementWithOptions builds the management listener from explicit
// options, including the service-key set and the admin API.
func NewManagementWithOptions(opts ManagementOptions) (*Server, error) {
	return newManagement(opts)
}

// ValidateManagementOptions reports whether opts describe a usable management
// listener. It builds nothing and binds nothing, so a caller can refuse a bad
// configuration before it opens a database or a port.
func ValidateManagementOptions(opts ManagementOptions) error {
	_, err := managementAuthFor(opts)
	return err
}

// managementAuthFor validates the listener configuration and returns the
// hashed credentials. Handlers capture only the bearer hashes, never the
// configured tokens. Without a write key every mutation stays forbidden, which
// is the safe default for an admin API that was mounted read-only.
func managementAuthFor(opts ManagementOptions) (managementAuth, error) {
	ap, err := netip.ParseAddrPort(opts.Addr)
	if err != nil || !ap.Addr().IsLoopback() || ap.Addr().Zone() != "" || ap.Port() == 0 {
		return managementAuth{}, errors.New("management address must be a numeric loopback address with a nonzero port")
	}
	if !nodeIDPattern.MatchString(opts.NodeID) {
		return managementAuth{}, errors.New("node ID must be 1-64 ASCII letters, digits, dots, underscores or hyphens, starting with a letter or digit")
	}
	if !validManagementKey(opts.Key) {
		return managementAuth{}, errors.New("management key must be a 32-256 character bearer token")
	}
	if opts.Config != nil && !validManagementKey(opts.WriteKey) {
		return managementAuth{}, errors.New("management write key must be a 32-256 character bearer token")
	}
	if opts.WriteKey != "" && !validManagementKey(opts.WriteKey) {
		return managementAuth{}, errors.New("management write key must be a 32-256 character bearer token")
	}

	auth := managementAuth{read: sha256.Sum256([]byte(opts.Key)), writeEnabled: opts.WriteKey != ""}
	if auth.writeEnabled {
		auth.write = sha256.Sum256([]byte(opts.WriteKey))
		if subtle.ConstantTimeCompare(auth.read[:], auth.write[:]) == 1 {
			return managementAuth{}, errors.New("management read and write keys must be distinct")
		}
		if strings.Contains(opts.NodeID, opts.Key) || strings.Contains(opts.NodeID, opts.WriteKey) {
			return managementAuth{}, errors.New("node ID must not contain a management key")
		}
	}
	if opts.Config != nil && (opts.Config.Validate == nil || opts.Config.Apply == nil) {
		return managementAuth{}, errors.New("management config requires validate and apply callbacks")
	}
	if auth.service, err = serviceKeyHashes(opts.NodeID, auth, opts.ServiceKeys); err != nil {
		return managementAuth{}, err
	}
	return auth, nil
}

func newManagement(opts ManagementOptions) (*Server, error) {
	auth, err := managementAuthFor(opts)
	if err != nil {
		return nil, err
	}
	status := auth.require(http.MethodGet, false, func(w http.ResponseWriter, _ *http.Request) {
		current := ConfigIdentity{Ready: dataPlaneReady()}
		if opts.Identity != nil {
			current.Revision, current.Digest, current.Ready = opts.Identity()
		}
		if opts.Observability != nil && opts.Observability.Readiness != nil {
			// Published readiness also covers drain state: an identity snapshot
			// alone cannot report that the node stopped accepting work.
			ready, _ := opts.Observability.Readiness.State()
			current.Ready = current.Ready && ready
		}
		status := makeNodeStatus(opts.NodeID, current)
		// The status document is the only place that advertises the inventory;
		// an apply receipt stays the four fields an operator compares.
		status.Capabilities = opts.Capabilities
		writeJSON(w, http.StatusOK, status)
	})

	s := &http.Server{
		Addr:              opts.Addr,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	switch {
	case opts.Admin != nil:
		var validate, apply http.HandlerFunc
		if opts.Config != nil {
			validate, apply = opts.Config.routes(opts.NodeID, auth)
		}
		s.Handler = managementDispatcher(status, validate, apply, auth.adminHandler(opts.Admin))
		// Bound the entire request read and leave time to respond after it.
		s.ReadTimeout = 5 * time.Second
		s.WriteTimeout = 10 * time.Second
	case opts.Config != nil:
		validate, apply := opts.Config.routes(opts.NodeID, auth)
		s.Handler = managementDispatcher(status, validate, apply, nil)
		// Bound the entire request read and leave time to respond after it.
		s.ReadTimeout = 5 * time.Second
		s.WriteTimeout = 10 * time.Second
	default:
		mux := http.NewServeMux()
		mux.HandleFunc(managementStatusPath, status)
		s.Handler = mux
	}
	if opts.Observability != nil {
		s.Handler = opts.Observability.wrap(observability.ListenerManagement, s.Handler)
	}
	return &Server{httpServer: s}, nil
}

// managementDispatcher matches literal paths without ServeMux's cleaning
// redirects or aliases. A nil handler means the path is not mounted, so an
// endpoint this listener was not opted in to stays a plain 404.
func managementDispatcher(status, validate, apply, admin http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch path := r.URL.EscapedPath(); path {
		case managementStatusPath:
			status(w, r)
		case managementConfigValidatePath:
			if validate != nil {
				validate(w, r)
				return
			}
			managementNotFound(w, r)
		case managementConfigPath:
			if apply != nil {
				apply(w, r)
				return
			}
			managementNotFound(w, r)
		default:
			if admin != nil {
				admin(w, r)
				return
			}
			managementNotFound(w, r)
		}
	}
}

func managementNotFound(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	http.NotFound(w, r)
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

// serviceKeyHashes validates the recognized service-key set and returns only
// its hashes. No error message ever contains a key.
func serviceKeyHashes(nodeID string, auth managementAuth, keys []string) ([][sha256.Size]byte, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	if len(keys) > maxServiceKeys {
		return nil, errors.New("too many management service keys")
	}
	out := make([][sha256.Size]byte, 0, len(keys))
	for _, key := range keys {
		if !validManagementKey(key) {
			return nil, errors.New("management service key must be a 32-256 character bearer token")
		}
		hash := sha256.Sum256([]byte(key))
		if subtle.ConstantTimeCompare(hash[:], auth.read[:]) == 1 ||
			(auth.writeEnabled && subtle.ConstantTimeCompare(hash[:], auth.write[:]) == 1) {
			return nil, errors.New("management service keys must differ from the read and write keys")
		}
		for _, existing := range out {
			if subtle.ConstantTimeCompare(hash[:], existing[:]) == 1 {
				return nil, errors.New("management service keys must be distinct")
			}
		}
		if strings.Contains(nodeID, key) {
			return nil, errors.New("node ID must not contain a management key")
		}
		out = append(out, hash)
	}
	return out, nil
}

type managementAuth struct {
	read, write  [sha256.Size]byte
	service      [][sha256.Size]byte
	writeEnabled bool
}

// classify reports which configured principal a request presented. Every
// comparison runs for every candidate so the answer does not depend on which
// key matched first.
func (a managementAuth) classify(r *http.Request) (read, write, service int) {
	got, ok := managementBearerHash(r)
	if !ok {
		return 0, 0, 0
	}
	read = subtle.ConstantTimeCompare(got[:], a.read[:])
	if a.writeEnabled {
		write = subtle.ConstantTimeCompare(got[:], a.write[:])
	}
	for i := range a.service {
		service |= subtle.ConstantTimeCompare(got[:], a.service[i][:])
	}
	return read, write, service
}

// authorize answers an unknown bearer with 401 and a recognized principal that
// holds no capability with 403. It reports whether the request may proceed and,
// when it may, whether the write key was presented.
func (a managementAuth) authorize(w http.ResponseWriter, r *http.Request) (writeMatch int, ok bool) {
	w.Header().Set("Cache-Control", "no-store")
	readMatch, writeMatch, serviceMatch := a.classify(r)
	switch {
	case readMatch|writeMatch|serviceMatch == 0:
		w.Header().Set("WWW-Authenticate", "Bearer")
		a.refuse(w, r, "unauthorized", http.StatusUnauthorized)
		return 0, false
	case serviceMatch == 1:
		a.refuse(w, r, "forbidden", http.StatusForbidden)
		return 0, false
	}
	return writeMatch, true
}

func (a managementAuth) require(method string, writeRequired bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeMatch, ok := a.authorize(w, r)
		if !ok {
			return
		}
		var message string
		var status int
		switch {
		case writeRequired && writeMatch == 0:
			message, status = "forbidden", http.StatusForbidden
		case r.Method != method:
			w.Header().Set("Allow", method)
			message, status = "method not allowed", http.StatusMethodNotAllowed
		default:
			next(w, r)
			return
		}
		a.refuse(w, r, message, status)
	}
}

// dispatch serves one admin path that may accept several methods. It keeps the
// listener's order: an unknown bearer is unauthorized, a recognized principal
// without capability is forbidden, and only then does the method decide. A
// method this path does not mount can never reach a handler, so no rejected
// request can mutate anything.
func (a managementAuth) dispatch(routes []adminapi.Route) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeMatch, ok := a.authorize(w, r)
		if !ok {
			return
		}
		var route *adminapi.Route
		for i := range routes {
			if routes[i].Method == r.Method {
				route = &routes[i]
				break
			}
		}
		var message string
		var status int
		switch {
		case route == nil:
			w.Header().Set("Allow", allowHeader(routes))
			message, status = "method not allowed", http.StatusMethodNotAllowed
		case route.Write && writeMatch == 0:
			message, status = "forbidden", http.StatusForbidden
		default:
			route.Handle(w, r)
			return
		}
		a.refuse(w, r, message, status)
	}
}

// adminHandler serves the admin paths. An unmatched path is refused for an
// unknown bearer and for a capability-less principal before the 404 is
// answered, so the admin surface cannot be enumerated without a key.
func (a managementAuth) adminHandler(api *adminapi.API) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		routes, matched := api.Match(r.URL.EscapedPath())
		if !matched {
			if _, ok := a.authorize(w, r); !ok {
				return
			}
			managementNotFound(w, r)
			return
		}
		a.dispatch(routes)(w, r)
	}
}

// refuse answers a rejected request. A rejected upload is closed rather than
// drained, so a large body cannot hold the listener open.
func (a managementAuth) refuse(w http.ResponseWriter, r *http.Request, message string, status int) {
	if a.writeEnabled && r.ProtoMajor == 1 && r.ContentLength != 0 {
		// Respond without waiting for net/http to drain a rejected upload.
		w.Header().Set("Connection", "close")
	}
	http.Error(w, message, status)
}

func allowHeader(routes []adminapi.Route) string {
	methods := make([]string, 0, len(routes))
	for _, route := range routes {
		methods = append(methods, route.Method)
	}
	sort.Strings(methods)
	return strings.Join(methods, ", ")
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
