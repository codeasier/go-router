//go:build linux

package oauthconnection

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func reopenForDisable(t *testing.T, path string) *FileStore {
	t.Helper()
	s, err := OpenFileStore(t.Context(), path, fileTestKey())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func checkTombstone(t *testing.T, s *FileStore, k Key, rev uint64, pending bool) {
	t.Helper()
	got, err := s.Load(t.Context(), k)
	if err != nil || got != (Record{Credentials: Credentials{Key: k}, Revision: rev, Pending: pending}) {
		t.Fatal("expected scoped, credential-free tombstone", err)
	}
	denied(t, mgr(t, s, noExchange), t.Context(), k, ErrUnavailable)
}

func TestFileStoreDisableReady(t *testing.T) {
	ctx := t.Context()
	store, path := fileTestStore(t)
	operator := reopenForDisable(t, path)
	k := testKey
	start := creds(k, "local-active", time.Hour)
	if err := store.Initialize(ctx, start); err != nil {
		t.Fatal(err)
	}
	okay, err := mgr(t, store, noExchange).Access(ctx, k)
	if err != nil || okay != start.Access {
		t.Fatal("fresh binding not usable before disable", err)
	}
	for _, rev := range []uint64{0, 2, math.MaxUint64} {
		if err := operator.Disable(ctx, k, rev); !errors.Is(err, ErrFileStoreConflict) {
			t.Fatal("accepted incorrect revision", rev, err)
		}
	}
	for _, bad := range []Key{{"", k.Account, k.Connection}, {k.Provider, "../bad", k.Connection}, {k.Provider, k.Account, ""}} {
		if err := operator.Disable(ctx, bad, 1); !errors.Is(err, ErrBinding) {
			t.Fatal("accepted invalid binding", err)
		}
	}
	for _, other := range []Key{{"alias", k.Account, k.Connection}, {k.Provider, "other", k.Connection}, {k.Provider, k.Account, "other"}} {
		if err := operator.Disable(ctx, other, 1); !errors.Is(err, ErrFileStoreConflict) {
			t.Fatal("accepted absent binding", err)
		}
		if _, err := store.Load(ctx, other); !errors.Is(err, ErrFileStoreUnavailable) {
			t.Fatal("disable created absent binding", err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := operator.Disable(canceled, k, 1); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled operation did not fail closed", err)
	}
	if err := operator.Disable(ctx, k, 1); err != nil {
		t.Fatal(err)
	}
	again := reopenForDisable(t, path)
	checkTombstone(t, again, k, 2, false)
	for _, rev := range []uint64{1, 2} {
		if err := store.Disable(ctx, k, rev); !errors.Is(err, ErrFileStoreConflict) {
			t.Fatal("disabled record changed", err)
		}
		if _, err := store.Claim(ctx, k, rev); !errors.Is(err, ErrFileStoreConflict) {
			t.Fatal("disabled credential claimed", err)
		}
		if err := store.Commit(ctx, k, rev, start); !errors.Is(err, ErrFileStoreConflict) {
			t.Fatal("disabled credential reinstated", err)
		}
	}
	if err := again.Initialize(ctx, start); !errors.Is(err, ErrFileStoreConflict) {
		t.Fatal("reinitialization resurrected a disabled record", err)
	}
	checkTombstone(t, reopenForDisable(t, path), k, 2, false)
}

// Real handles synchronize through the kernel's directory lock, not a shared
// Manager. The synthetic exchange is paused *after* its durable claim and
// returns a valid rotation only after another handle published a tombstone.
func TestFileStoreDisableWhileExchangePending(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, path := fileTestStore(t)
	operator := reopenForDisable(t, path)
	k := testKey
	otherKey := Key{k.Provider, "other-account", k.Connection}
	other := creds(otherKey, "local-unrelated", time.Hour)
	for _, c := range []Credentials{creds(k, "local-expired", -time.Minute), other} {
		if err := s.Initialize(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	entered, release := make(chan struct{}), make(chan struct{})
	leader := mgr(t, s, func(ctx context.Context, _ Key, _ Secret) (Credentials, error) {
		close(entered)
		select {
		case <-ctx.Done():
			return Credentials{}, ctx.Err()
		case <-release:
			return creds(k, "late-valid-rotation", time.Hour), nil
		}
	})
	type result struct {
		access Secret
		err    error
	}
	done := make(chan result, 1)
	go func() {
		token, err := leader.Access(ctx, k)
		done <- result{token, err}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("exchange never reached its durable claim")
	}
	if err := operator.Disable(ctx, k, 1); !errors.Is(err, ErrFileStoreConflict) {
		t.Fatal("stale operator revision superseded live claim", err)
	}
	denied(t, mgr(t, operator, noExchange), ctx, k, ErrReconcile)
	if err := operator.Disable(ctx, k, 2); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case got := <-done:
		if !errors.Is(got.err, ErrReconcile) || got.access != (Secret{}) {
			t.Fatal("late rotated access token returned")
		}
	case <-ctx.Done():
		t.Fatal("manager did not return")
	}
	again := reopenForDisable(t, path)
	checkTombstone(t, again, k, 3, true)
	if err := again.Initialize(ctx, creds(k, "would-reuse", time.Hour)); !errors.Is(err, ErrFileStoreConflict) {
		t.Fatal("pending tombstone was reusable", err)
	}
	if err := again.Commit(ctx, k, 3, creds(k, "newer-claim", time.Hour)); !errors.Is(err, ErrFileStoreConflict) {
		t.Fatal("tombstone revision treated as a new claim", err)
	}
	if got, err := again.Load(ctx, otherKey); err != nil || got.Key != otherKey || got.Revision != 1 || !got.Active || got.Pending || got.Access != other.Access || got.Refresh != other.Refresh {
		t.Fatal("independent account changed", err)
	}
	if got, err := mgr(t, again, noExchange).Access(ctx, otherKey); err != nil || got != other.Access {
		t.Fatal("independent account unusable", err)
	}
}

func TestFileStoreDisableSealedRecordValidation(t *testing.T) {
	// Direct codec checks include correctly authenticated but malformed records.
	s, path := fileTestStore(t)
	k := testKey
	name, err := s.codec.filename(k)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Initialize(t.Context(), creds(k, "will-be-discarded", time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.Disable(t.Context(), k, 1); err != nil {
		t.Fatal(err)
	}
	ciphertext, err := os.ReadFile(filepath.Join(path, name))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := s.codec.aead.Open(nil, nil, ciphertext[len(fileMagic):], []byte(fileMagic+name))
	if err != nil || len(plain) != recordHeader || plain[0] != 0 || binary.BigEndian.Uint64(plain[1:9]) != 2 || !bytes.Equal(plain[9:], make([]byte, recordHeader-9)) {
		t.Fatal("tombstone contains unexpected data")
	}
	for _, corrupt := range []func([]byte) []byte{
		func(p []byte) []byte { p[0] = 4; return p },
		func(p []byte) []byte { p[8] = 0; return p },
		func(p []byte) []byte { p[8] = 1; return p },
		func(p []byte) []byte { p[16] = 1; return p },
		func(p []byte) []byte { p[20] = 1; return p },
		func(p []byte) []byte { p[24] = 1; return append(p, 'X') },
		func(p []byte) []byte { p[28] = 1; return append(p, 'Y') },
		func(p []byte) []byte { return append(p, 0) },
	} {
		p := corrupt(bytes.Clone(plain))
		malformed := s.codec.aead.Seal([]byte(fileMagic), nil, p, []byte(fileMagic+name))
		if r, err := s.codec.open(k, malformed); !errors.Is(err, ErrFileStoreUnavailable) || r != (Record{}) {
			t.Fatal("malformed tombstone accepted")
		}
	}
	if _, err := s.codec.seal(k, Record{Credentials: creds(k, "forbidden", time.Hour), Revision: 2}); !errors.Is(err, ErrFileStoreUnavailable) {
		t.Fatal("codec sealed credentials in tombstone")
	}
	// A tampered nonce fails authentication. No operation may 'repair' the
	// record by creating a fresh one, erasing a possibly ambiguous fence.
	ciphertext[len(fileMagic)] ^= 1
	if err := os.WriteFile(filepath.Join(path, name), ciphertext, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Disable(t.Context(), k, 2); !errors.Is(err, ErrFileStoreUnavailable) {
		t.Fatal("tampered nonce accepted", err)
	}
	if err := s.Initialize(t.Context(), creds(k, "forbidden", time.Hour)); !errors.Is(err, ErrFileStoreUnavailable) {
		t.Fatal("corrupt tombstone reinitialized", err)
	}
}

func TestFileStoreDisableRevisionExhaustion(t *testing.T) {
	// Seed boundary revisions under the normal encrypted-store lock. Even a
	// pending claim from an older writer must leave room for terminal disable.
	for _, tc := range []struct {
		name    string
		rev     uint64
		pending bool
	}{
		{"ready", math.MaxUint64 - 2, false},
		{"old-pending", math.MaxUint64 - 1, true},
		{"already-exhausted", math.MaxUint64, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, path := fileTestStore(t)
			k := testKey
			r := Record{Credentials: creds(k, "boundary", time.Hour), Revision: tc.rev, Active: true, Pending: tc.pending}
			if err := s.update(ctx, k, func(Record, bool) (Record, error) { return r, nil }); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Claim(ctx, k, tc.rev); !errors.Is(err, ErrFileStoreConflict) {
				t.Fatal("claim allowed without space for terminal disable", err)
			}
			if err := s.Commit(ctx, k, tc.rev, r.Credentials); !errors.Is(err, ErrFileStoreConflict) {
				t.Fatal("commit allowed without space for terminal disable", err)
			}
			err := s.Disable(ctx, k, tc.rev)
			if tc.rev == math.MaxUint64 {
				if !errors.Is(err, ErrFileStoreConflict) {
					t.Fatal("disable wrapped revision", err)
				}
				got, err := s.Load(ctx, k)
				if err != nil || got.Revision != tc.rev || !got.Active {
					t.Fatal("exhausted record mutated", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkTombstone(t, reopenForDisable(t, path), k, tc.rev+1, tc.pending)
		})
	}
}

func TestFileStoreDisableDoesNotTakeOverCompletedRotation(t *testing.T) {
	ctx := t.Context()
	store, path := fileTestStore(t)
	operator := reopenForDisable(t, path)
	k := testKey
	if err := store.Initialize(ctx, creds(k, "pre-rotation", -time.Minute)); err != nil {
		t.Fatal(err)
	}
	rev, err := store.Claim(ctx, k, 1)
	if err != nil {
		t.Fatal(err)
	}
	next := creds(k, "post-rotation", time.Hour)
	if err := store.Commit(ctx, k, rev, next); err != nil {
		t.Fatal(err)
	}
	if err := operator.Disable(ctx, k, rev); !errors.Is(err, ErrFileStoreConflict) {
		t.Fatal("stale disable changed rotated binding", err)
	}
	if got, err := mgr(t, operator, noExchange).Access(ctx, k); err != nil || got != next.Access {
		t.Fatal("rotated binding lost on conflict", err)
	}
}
