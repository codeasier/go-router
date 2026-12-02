package main

import (
	"context"
	"errors"
	"testing"

	"github.com/codeasier/go-router/internal/nodeconfig"
	"github.com/codeasier/go-router/internal/server"
)

type stubManagedStore struct {
	replaces, syncs int
	rename          bool
	replaceErr      error
	syncErr         error
}

func (s *stubManagedStore) load() (*nodeconfig.Snapshot, error) {
	return nodeconfig.Parse([]byte(configJSON("base")))
}

func (s *stubManagedStore) replace([]byte) (bool, error) {
	s.replaces++
	return s.rename, s.replaceErr
}

func (s *stubManagedStore) sync() error {
	s.syncs++
	return s.syncErr
}

func (s *stubManagedStore) Close() error { return nil }

func startManagedTestConfig(t *testing.T, store *stubManagedStore) *localConfiguration {
	t.Helper()
	c := newLocalConfiguration("", "")
	c.managed = &managedConfiguration{store: store}
	if _, err := c.load(t.Context()); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestManagedConfigSerializesCompetingUpdates(t *testing.T) {
	store := &stubManagedStore{rename: true}
	c := startManagedTestConfig(t, store)
	type receipt struct {
		id  server.ConfigIdentity
		err error
	}
	start := make(chan struct{})
	result := make(chan receipt, 2)
	for _, revision := range []string{"one", "two"} {
		go func() {
			<-start
			id, err := c.applyManaged(t.Context(), "base", []byte(configJSON(revision)))
			result <- receipt{id, err}
		}()
	}
	close(start)
	a, b := <-result, <-result
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !errors.Is(b.err, server.ErrConfigConflict) || a.id.Revision != c.revision() ||
		a.id.Digest != configDigest(configJSON(a.id.Revision)) || store.replaces != 1 {
		t.Fatalf("competing PUTs should have one confirmed winner and one conflict: %+v, %+v", a, b)
	}
	c.fence()
	if _, err := c.applyManaged(context.Background(), a.id.Revision, []byte(configJSON("later"))); !errors.Is(err, server.ErrConfigUnavailable) || store.replaces != 1 {
		t.Fatal("accepted another write after the shutdown fence")
	}
}

func TestManagedConfigDistinguishesWriteFromDurabilityFailure(t *testing.T) {
	diskErr := errors.New("fixture disk failure")
	store := &stubManagedStore{replaceErr: diskErr, syncErr: diskErr}
	c := startManagedTestConfig(t, store)
	update := []byte(configJSON("update"))
	if _, err := c.applyManaged(t.Context(), "base", update); !errors.Is(err, server.ErrConfigUnavailable) || c.revision() != "base" {
		t.Fatal("failure before rename must not change the active snapshot")
	}
	store.rename = true
	if _, err := c.applyManaged(t.Context(), "base", update); !errors.Is(err, server.ErrConfigUnavailable) || c.revision() != "update" {
		t.Fatal("failure after rename must not return a durable receipt or report the old snapshot")
	}
	if _, err := c.applyManaged(t.Context(), "base", update); !errors.Is(err, server.ErrConfigUnavailable) || store.replaces != 2 || store.syncs != 1 {
		t.Fatal("exact retry must not rewrite the snapshot or succeed before the directory sync")
	}
	store.syncErr = nil
	if id, err := c.applyManaged(t.Context(), "base", update); err != nil || id.Revision != "update" || store.replaces != 2 || store.syncs != 2 {
		t.Fatal("exact retry must acknowledge the already-activated revision once durable")
	}
}
