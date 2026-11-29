// Package oauthconnection owns the credential lifecycle of one configured OAuth
// provider. It performs no I/O itself: store and refresh operations are injected.
// No production store or provider is registered by this package.
package oauthconnection

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

var (
	ErrBinding     = errors.New("invalid OAuth connection binding")
	ErrUnavailable = errors.New("OAuth connection unavailable")
	ErrReconcile   = errors.New("OAuth refresh needs reconciliation")
)

// Key contains stable, nonsecret IDs from local configuration, not request input.
// Aliased providers and distinct accounts must never share the same Key.
type Key struct{ Provider, Account, Connection string }

func idOK(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	for _, c := range id {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("-_.:@", c)) {
			return false
		}
	}
	return true
}

// Secret is deliberately opaque to JSON and ordinary formatting. Reveal only
// when calling the bound transport or persisting to the encrypted store.
type Secret struct{ value string }

func (Secret) String() string   { return "[redacted]" }
func (Secret) GoString() string { return "[redacted]" }
func (s Secret) Reveal() string { return s.value }
func NewSecret(value string) (Secret, error) {
	if len(value) == 0 || len(value) > 65536 {
		return Secret{}, ErrUnavailable
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 33 || value[i] > 126 {
			return Secret{}, ErrUnavailable
		}
	}
	return Secret{value: value}, nil
}

// Credentials are the complete replacement set. An adapter may copy the old
// refresh token only when that provider's trusted refresh contract permits it.
// ExpiresAt comes from a trusted issuer response or the trusted store; never
// infer it from an unverified token claim, request header or model metadata.
type Credentials struct {
	Key             Key
	Access, Refresh Secret
	ExpiresAt       time.Time
}

type Record struct {
	Credentials
	Revision uint64 // nonzero, monotonically increasing; never reuse after reauthorization
	Active   bool
	Pending  bool // durable fence: even a process restart must not re-exchange
}

// Store operations bind Key + revision. Claim atomically checks active, ready
// and expected revision, marks pending and durably commits a strictly newer
// revision before returning it. Commit atomically replaces only the matching
// active, pending revision, clears pending and advances revision. Nil means the
// write is durable. Any concurrent change must fail the CAS, including disable,
// reauthorization and deletion. Load must give a consistent, current view.
type Store interface {
	Load(context.Context, Key) (Record, error)
	Claim(context.Context, Key, uint64) (uint64, error)
	Commit(context.Context, Key, uint64, Credentials) error
}

// Exchange is one authorized provider refresh, never an automatic retry. Adapter
// errors are not returned verbatim as they can contain headers/response bodies.
type Exchange func(context.Context, Key, Secret) (Credentials, error)

type flight struct {
	done chan struct{}
	err  error
}
type Manager struct {
	provider string
	store    Store
	exchange Exchange
	now      func() time.Time
	margin   time.Duration
	mu       sync.Mutex
	active   map[Key]*flight
}

func New(provider string, s Store, x Exchange, now func() time.Time, margin time.Duration) (*Manager, error) {
	if !idOK(provider) || s == nil || x == nil || now == nil || margin < 0 {
		return nil, ErrBinding
	}
	return &Manager{provider: provider, store: s, exchange: x, now: now, margin: margin, active: make(map[Key]*flight)}, nil
}

// Access returns only a fresh, stored access credential. Waiters may cancel
// independently. A canceled leader stops its own exchange; later callers cannot
// reuse a refresh token after any possibly executed exchange.
func (m *Manager) Access(ctx context.Context, k Key) (Secret, error) {
	if k.Provider != m.provider || !idOK(k.Account) || !idOK(k.Connection) {
		return Secret{}, ErrBinding
	}
	for {
		if err := ctx.Err(); err != nil {
			return Secret{}, err
		}
		m.mu.Lock()
		f := m.active[k]
		if f != nil {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return Secret{}, ctx.Err()
			case <-f.done:
			}
			if err := ctx.Err(); err != nil {
				return Secret{}, err
			}
			if f.err != nil {
				return Secret{}, f.err
			}
			// Waiters re-read in parallel: the operator may have disabled or
			// replaced the connection since the leader returned.
			r, err := m.load(ctx, k)
			if err != nil {
				return Secret{}, err
			}
			if m.fresh(r.Credentials) {
				return r.Access, nil
			}
			continue
		}
		f = &flight{done: make(chan struct{})}
		m.active[k] = f
		m.mu.Unlock()
		return m.lead(ctx, k, f)
	}
}

// Always release waiters even if an injected dependency panics. Panics are
// not swallowed; a claim potentially in flight remains fenced in the store.
func (m *Manager) lead(ctx context.Context, k Key, f *flight) (Secret, error) {
	f.err = ErrReconcile
	defer func() {
		m.mu.Lock()
		delete(m.active, k)
		close(f.done)
		m.mu.Unlock()
	}()
	token, err := m.resolve(ctx, k)
	f.err = err
	return token, err
}

func (m *Manager) fresh(c Credentials) bool {
	return c.Access.value != "" && !c.ExpiresAt.IsZero() && c.ExpiresAt.After(m.now().Add(m.margin))
}

func (m *Manager) load(ctx context.Context, k Key) (Record, error) {
	r, err := m.store.Load(ctx, k)
	if ctx.Err() != nil {
		return Record{}, ctx.Err()
	}
	if err != nil {
		return Record{}, ErrUnavailable
	}
	if r.Key != k {
		return Record{}, ErrBinding
	}
	if !r.Active || r.Revision == 0 {
		return Record{}, ErrUnavailable
	}
	if r.Pending {
		return Record{}, ErrReconcile
	}
	return r, nil
}

func (m *Manager) resolve(ctx context.Context, k Key) (Secret, error) {
	r, err := m.load(ctx, k)
	if err != nil {
		return Secret{}, err
	}
	if m.fresh(r.Credentials) {
		return r.Access, nil
	}
	if r.Refresh.value == "" {
		return Secret{}, ErrUnavailable
	}
	rev, err := m.store.Claim(ctx, k, r.Revision)
	if ctx.Err() != nil {
		return Secret{}, ctx.Err()
	}
	if err != nil || rev <= r.Revision {
		return Secret{}, ErrUnavailable
	}
	next, err := m.exchange(ctx, k, r.Refresh)
	if ctx.Err() != nil {
		return Secret{}, ctx.Err()
	}
	if err != nil || next.Key != k || !m.fresh(next) || next.Refresh.value == "" {
		return Secret{}, ErrReconcile
	}
	err = m.store.Commit(ctx, k, rev, next)
	if ctx.Err() != nil {
		return Secret{}, ctx.Err()
	}
	if err != nil {
		return Secret{}, ErrReconcile
	}
	// Storage I/O can take long enough to exhaust the token lifetime.
	if !m.fresh(next) {
		return Secret{}, ErrUnavailable
	}
	return next.Access, nil
}
