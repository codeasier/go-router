package main

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/codeasier/go-router/internal/nodeconfig"
	"github.com/codeasier/go-router/internal/server"
)

const maxProcessRevisions = 1024

var errInvalidLocalConfig = errors.New("invalid node configuration")

// activeConfiguration binds the accepted catalog and its data-plane routes.
type activeConfiguration struct {
	*nodeconfig.Snapshot
	routes *compiledRoutes
}

type compiledRoutes struct {
	http.Handler
	ready bool
}

type localConfiguration struct {
	path          string
	managementKey string
	writeKey      string
	providerKey   string
	commit        sync.Mutex
	accepted      map[string]struct{}
	active        atomic.Pointer[activeConfiguration]
	buildRoutes   func(*nodeconfig.Snapshot) (*compiledRoutes, error)
	managed       *managedConfiguration
}

func newLocalConfiguration(path, managementKey string) *localConfiguration {
	return &localConfiguration{
		path: path, managementKey: managementKey,
		accepted: make(map[string]struct{}),
	}
}

// identity pairs the revision and byte digest from one immutable snapshot. Never
// re-read active between the two values: a concurrent reload may replace it.
func (c *localConfiguration) identity() (revision, digest string, ready bool) {
	if c == nil {
		return "", "", false
	}
	current := c.snapshotIdentity(c.active.Load())
	return current.Revision, current.Digest, current.Ready
}

// ready reports whether the published snapshot can serve inference. A missing
// snapshot, an unpublished route set or a route set with no routable provider
// all mean the node is not ready, independent of process liveness.
func (c *localConfiguration) ready() (bool, string) {
	if c == nil {
		return false, "no node configuration"
	}
	if current := c.snapshotIdentity(c.active.Load()); !current.Ready {
		return false, "provider configuration is missing or not routable"
	}
	return true, ""
}

func (c *localConfiguration) containsConfigSecret(value string) bool {
	return (c.managementKey != "" && strings.Contains(value, c.managementKey)) ||
		(c.writeKey != "" && strings.Contains(value, c.writeKey)) ||
		(c.providerKey != "" && strings.Contains(value, c.providerKey))
}

func (c *localConfiguration) snapshotIdentity(snap *activeConfiguration) server.ConfigIdentity {
	if snap == nil {
		return server.ConfigIdentity{}
	}
	sum := snap.Digest()
	digest := hex.EncodeToString(sum[:])
	// Even canonical hex can equal or contain a deliberately chosen bearer.
	if c.containsConfigSecret(digest) {
		digest = ""
	}
	return server.ConfigIdentity{Revision: snap.Revision(), Digest: digest, Ready: snap.routes != nil && snap.routes.ready}
}

func (c *localConfiguration) serveActive(w http.ResponseWriter, r *http.Request) {
	active := c.active.Load()
	if active == nil || active.routes == nil {
		http.Error(w, "node configuration unavailable", http.StatusServiceUnavailable)
		return
	}
	active.routes.ServeHTTP(w, r)
}

func (c *localConfiguration) load(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var candidate *nodeconfig.Snapshot
	var err error
	if c.managed != nil {
		candidate, err = c.managed.store.load()
	} else {
		candidate, err = nodeconfig.Load(c.path)
	}
	if err != nil || candidate == nil {
		return false, errInvalidLocalConfig
	}
	return c.activate(ctx, candidate)
}

func (c *localConfiguration) activate(ctx context.Context, candidate *nodeconfig.Snapshot) (bool, error) {
	c.commit.Lock()
	defer c.commit.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	revision := candidate.Revision()
	if active := c.active.Load(); active != nil && active.Revision() == revision && active.Digest() == candidate.Digest() {
		return false, nil
	}
	// Rollback must use a new label, including when the prior payload is known.
	// Never evict labels or permit rebinding within this process. This isn't a
	// durable audit or a mechanism for rolling back across processes.
	if _, exists := c.accepted[revision]; exists || len(c.accepted) >= maxProcessRevisions {
		return false, errInvalidLocalConfig
	}
	next, err := c.prepare(candidate)
	if err != nil {
		return false, err
	}
	c.publish(next)
	return true, nil
}

func (c *localConfiguration) prepare(candidate *nodeconfig.Snapshot) (*activeConfiguration, error) {
	if candidate.Revision() == "" || c.containsConfigSecret(candidate.Revision()) {
		return nil, errInvalidLocalConfig
	}
	next := &activeConfiguration{Snapshot: candidate}
	if c.buildRoutes != nil {
		routes, err := c.buildRoutes(candidate)
		if err != nil || routes == nil {
			return nil, errInvalidLocalConfig
		}
		next.routes = routes
	}
	return next, nil
}

// publish is called only while holding commit, after a candidate is accepted.
func (c *localConfiguration) publish(next *activeConfiguration) {
	c.accepted[next.Revision()] = struct{}{}
	c.active.Store(next)
}

// fence waits for publication already racing cancellation. The manual file
// watcher reads outside this lock, so a blocked read cannot delay shutdown.
func (c *localConfiguration) fence() {
	if c != nil {
		c.commit.Lock()
		if c.managed != nil {
			c.managed.stopping = true
		}
		c.commit.Unlock()
	}
}

// watch reloads on SIGHUP. onResult, when set, receives every attempt's outcome
// so the caller can publish readiness and reload metrics; a rejected reload
// leaves the previously accepted snapshot serving.
func (c *localConfiguration) watch(ctx context.Context, signals <-chan os.Signal, logger *slog.Logger, onResult func(changed bool, err error)) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-signals:
			if !ok {
				return
			}
		}
		changed, err := c.load(ctx)
		if ctx.Err() != nil {
			return
		}
		if onResult != nil {
			onResult(changed, err)
		}
		switch {
		case err != nil:
			logger.Warn("node configuration reload rejected")
		case changed:
			logger.Info("node configuration reloaded")
		default:
			logger.Info("node configuration unchanged")
		}
	}
}
