package oauthconnection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	testKey    = Key{"native", "account-a", "connection-1"}
	epoch      = time.Unix(1700000000, 0)
	privateErr = errors.New("synthetic-sensitive-body")
)

func example(v string) Secret {
	s, err := NewSecret(v)
	if err != nil {
		panic("invalid test fixture")
	}
	return s
}
func creds(k Key, v string, delta time.Duration) Credentials {
	return Credentials{k, example("synthetic-access-" + v), example("synthetic-refresh-" + v), epoch.Add(delta)}
}

// Test double only. Not an encrypted/durable credential store.
type memory struct {
	mu                    sync.Mutex
	rows                  map[Key]Record
	claimFail, commitFail bool
}

func stored(keys ...Key) *memory {
	s := &memory{rows: map[Key]Record{}}
	for _, k := range keys {
		s.rows[k] = Record{Credentials: creds(k, "old", -time.Minute), Revision: 1, Active: true}
	}
	return s
}
func (s *memory) Load(_ context.Context, k Key) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[k]
	if !ok {
		return Record{}, privateErr
	}
	return r, nil
}
func (s *memory) Claim(_ context.Context, k Key, v uint64) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rows[k]
	if s.claimFail || r.Pending || !r.Active || r.Revision != v {
		return 0, privateErr
	}
	r.Revision++
	r.Pending = true
	s.rows[k] = r
	return r.Revision, nil
}
func (s *memory) Commit(_ context.Context, k Key, v uint64, c Credentials) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rows[k]
	if s.commitFail || !r.Active || !r.Pending || r.Revision != v || k != c.Key {
		return privateErr
	}
	r.Credentials = c
	r.Revision++
	r.Pending = false
	s.rows[k] = r
	return nil
}
func mgr(t *testing.T, s Store, x Exchange) *Manager {
	t.Helper()
	m, err := New(testKey.Provider, s, x, func() time.Time { return epoch }, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return m
}
func noExchange(context.Context, Key, Secret) (Credentials, error) { panic("unexpected exchange") }
func denied(t *testing.T, m *Manager, ctx context.Context, k Key, want error) {
	t.Helper()
	got, err := m.Access(ctx, k)
	if !errors.Is(err, want) || got.Reveal() != "" {
		t.Fatalf("expected fail closed: got token=%t error=%v", got.Reveal() != "", err)
	}
}

func TestCachedAndBinding(t *testing.T) {
	for _, name := range []string{"fresh", "provider", "account", "connection", "inactive", "missing", "returned-binding", "missing-refresh", "pending", "zero-revision"} {
		t.Run(name, func(t *testing.T) {
			k := testKey
			s := stored(k)
			r := s.rows[k]
			r.ExpiresAt = epoch.Add(time.Hour)
			want := ErrUnavailable
			switch name {
			case "provider":
				k.Provider = "another"
				want = ErrBinding
			case "account":
				k.Account = " "
				want = ErrBinding
			case "connection":
				k.Connection = ""
				want = ErrBinding
			case "inactive":
				r.Active = false
			case "missing":
				k.Connection = "absent"
			case "returned-binding":
				r.Key.Account = "another"
				want = ErrBinding
			case "missing-refresh":
				r.ExpiresAt = time.Time{}
				r.Refresh = Secret{}
			case "pending":
				r.Pending = true
				want = ErrReconcile
			case "zero-revision":
				r.Revision = 0
			}
			s.rows[testKey] = r
			m := mgr(t, s, noExchange)
			if name == "fresh" {
				x, err := m.Access(t.Context(), k)
				if err != nil || x != r.Access {
					t.Fatal("cached credential missing")
				}
				return
			}
			denied(t, m, t.Context(), k, want)
		})
	}
}

func TestRotateAndRefreshMargin(t *testing.T) {
	for _, expiry := range []time.Time{time.Time{}, epoch.Add(-time.Second), epoch.Add(time.Minute)} {
		k := testKey
		s := stored(k)
		r := s.rows[k]
		r.ExpiresAt = expiry
		s.rows[k] = r
		calls := 0
		next := creds(k, "new", time.Hour)
		m := mgr(t, s, func(_ context.Context, key Key, rt Secret) (Credentials, error) {
			calls++
			if key != k || rt != r.Refresh {
				t.Fatal("wrong owner or refresh token")
			}
			at, _ := s.Load(t.Context(), k)
			if !at.Pending || at.Credentials != r.Credentials {
				t.Fatal("exchange before durable claim")
			}
			return next, nil
		})
		x, err := m.Access(t.Context(), k)
		if err != nil || x != next.Access {
			t.Fatal("no rotated access")
		}
		got, _ := s.Load(t.Context(), k)
		if got.Pending || got.Revision != 3 || got.Credentials != next {
			t.Fatal("wrong stored rotation")
		}
		if _, err = m.Access(t.Context(), k); err != nil || calls != 1 {
			t.Fatal("unexpected repeat exchange")
		}
	}
}

func TestAmbiguousExchangeNeverRetriedEvenAfterRestart(t *testing.T) {
	for _, mode := range []string{"provider-error", "claim-failure", "store-failure", "wrong-account", "wrong-provider", "wrong-connection", "missing-expiry", "expired", "margin", "missing-access", "missing-refresh", "canceled", "disabled-after-claim"} {
		t.Run(mode, func(t *testing.T) {
			k := testKey
			s := stored(k)
			s.claimFail = mode == "claim-failure"
			s.commitFail = mode == "store-failure"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			m := mgr(t, s, func(context.Context, Key, Secret) (Credentials, error) {
				calls++
				n := creds(k, "new", time.Hour)
				switch mode {
				case "provider-error":
					return Credentials{}, privateErr
				case "wrong-account":
					n.Key.Account = "other"
				case "wrong-provider":
					n.Key.Provider = "other"
				case "wrong-connection":
					n.Key.Connection = "other"
				case "missing-expiry":
					n.ExpiresAt = time.Time{}
				case "expired":
					n.ExpiresAt = epoch.Add(-time.Second)
				case "margin":
					n.ExpiresAt = epoch.Add(time.Minute)
				case "missing-access":
					n.Access = Secret{}
				case "missing-refresh":
					n.Refresh = Secret{}
				case "canceled":
					cancel()
				case "disabled-after-claim":
					s.mu.Lock()
					r := s.rows[k]
					r.Active = false
					r.Revision++
					s.rows[k] = r
					s.mu.Unlock()
				}
				return n, nil
			})
			want := ErrReconcile
			if mode == "claim-failure" {
				want = ErrUnavailable
			}
			if mode == "canceled" {
				want = context.Canceled
			}
			denied(t, m, ctx, k, want)
			r, _ := s.Load(t.Context(), k)
			if r.Access != creds(k, "old", 0).Access {
				t.Fatal("candidate leaked into store")
			}
			if mode == "claim-failure" {
				if calls != 0 || r.Pending {
					t.Fatal("claim failure sent exchange")
				}
				return
			}
			want = ErrReconcile
			if mode == "disabled-after-claim" {
				want = ErrUnavailable
			}
			if !r.Pending || calls != 1 {
				t.Fatal("unfenced exchange")
			}
			denied(t, mgr(t, s, noExchange), t.Context(), k, want)
		})
	}
}

func TestConcurrentScopesAndCanceledWaiter(t *testing.T) {
	k := testKey
	q := k
	q.Account = "account-b"
	w := k
	w.Connection = "connection-2"
	s := stored(k, q, w)
	entered := make(chan Key, 3)
	gate := make(chan struct{})
	var calls atomic.Int32
	m := mgr(t, s, func(ctx context.Context, key Key, _ Secret) (Credentials, error) {
		calls.Add(1)
		entered <- key
		select {
		case <-gate:
		case <-ctx.Done():
			return Credentials{}, ctx.Err()
		}
		return creds(key, key.Account+key.Connection, time.Hour), nil
	})
	const count = 30
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		key := []Key{k, q, w}[i%3]
		wg.Go(func() {
			got, err := m.Access(t.Context(), key)
			if err != nil || got != creds(key, key.Account+key.Connection, time.Hour).Access {
				t.Error("wrong scoped result")
			}
		})
	}
	for i := 0; i < 3; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("distinct connections were serialized")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan bool)
	go func() { _, err := m.Access(ctx, k); done <- errors.Is(err, context.Canceled) }()
	cancel()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("waiter ignored cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter stuck")
	}
	// A separate manager simulating a fresh process must see the durable fence.
	denied(t, mgr(t, s, noExchange), t.Context(), k, ErrReconcile)
	close(gate)
	wg.Wait()
	if calls.Load() != 3 {
		t.Fatalf("expected one exchange per key: %d", calls.Load())
	}
}

func TestNoSecretDiagnostic(t *testing.T) {
	s := example("synthetic-never-print")
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		out := fmt.Sprintf(format, s)
		if strings.Contains(out, s.Reveal()) || strings.Contains(out, fmt.Sprintf("%x", s.Reveal())) {
			t.Fatal("unmasked secret")
		}
	}
	b, err := json.Marshal(s)
	if err != nil || strings.Contains(string(b), s.Reveal()) {
		t.Fatal("secret serialized")
	}
	for _, v := range []string{"", "bad value", "bad\r\nvalue", strings.Repeat("v", 65537)} {
		if _, err := NewSecret(v); err == nil {
			t.Fatal("invalid token accepted")
		}
	}
}

// Signaling the waiter's select entry makes the cancellation scenario
// deterministic (not a pre-canceled call that never joined a refresh).
type waitingContext struct {
	context.Context
	selecting chan struct{}
	once      sync.Once
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.selecting) })
	return c.Context.Done()
}

type interceptCommit struct {
	*memory
	onCommit func()
}

func (s interceptCommit) Commit(ctx context.Context, k Key, rev uint64, c Credentials) error {
	s.onCommit()
	return s.memory.Commit(ctx, k, rev, c)
}

func TestWaitingClientsCannotReadRotationUntilCommit(t *testing.T) {
	k := testKey
	raw := stored(k)
	atCommit := make(chan struct{})
	release := make(chan struct{})
	s := interceptCommit{raw, func() { close(atCommit); <-release }}
	n := creds(k, "next", time.Hour)
	m := mgr(t, s, func(context.Context, Key, Secret) (Credentials, error) { return n, nil })
	type result struct {
		token Secret
		err   error
	}
	answer := make(chan result, 1)
	go func() { tok, err := m.Access(t.Context(), k); answer <- result{tok, err} }()
	<-atCommit
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiter := &waitingContext{Context: ctx, selecting: make(chan struct{})}
	waitAnswer := make(chan result, 1)
	go func() { tok, err := m.Access(waiter, k); waitAnswer <- result{tok, err} }()
	<-waiter.selecting
	cancel()
	r := <-waitAnswer
	if r.token != (Secret{}) || r.err != context.Canceled {
		t.Fatal("waiting caller got uncommitted rotation")
	}
	before, _ := raw.Load(t.Context(), k)
	if !before.Pending || before.Access == n.Access {
		t.Fatal("credential adopted early")
	}
	select {
	case <-answer:
		t.Fatal("leader returned before commit")
	default:
	}
	close(release)
	r = <-answer
	if r.err != nil || r.token != n.Access {
		t.Fatal("waiting cancellation affected leader")
	}
}

func TestExpiredDuringDurableCommit(t *testing.T) {
	k := testKey
	now := epoch
	raw := stored(k)
	s := interceptCommit{raw, func() { now = epoch.Add(2 * time.Hour) }}
	m, err := New(k.Provider, s, func(context.Context, Key, Secret) (Credentials, error) { return creds(k, "new", time.Hour), nil }, func() time.Time { return now }, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	denied(t, m, t.Context(), k, ErrUnavailable)
	got, _ := raw.Load(t.Context(), k)
	if got.Pending || got.Revision != 3 {
		t.Fatal("successful rotation lost")
	}
}

func TestLeaderCancellationDoesNotSendAgain(t *testing.T) {
	k := testKey
	started := make(chan struct{})
	s := stored(k)
	var count atomic.Int32
	m := mgr(t, s, func(ctx context.Context, _ Key, _ Secret) (Credentials, error) {
		count.Add(1)
		close(started)
		<-ctx.Done()
		return Credentials{}, ctx.Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := m.Access(ctx, k); done <- err }()
	<-started
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatal("leader not canceled")
	}
	denied(t, m, t.Context(), k, ErrReconcile)
	if count.Load() != 1 {
		t.Fatal("retried canceled exchange")
	}
}
