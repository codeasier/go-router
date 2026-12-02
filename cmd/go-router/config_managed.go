package main

import (
	"context"
	"errors"

	"github.com/codeasier/go-router/internal/nodeconfig"
	"github.com/codeasier/go-router/internal/server"
)

// A successful rename is the commit point. A parent directory sync error can
// make durability uncertain after that point, but cannot undo the rename.
type managedConfigStore interface {
	load() (*nodeconfig.Snapshot, error)
	replace([]byte) (renamed bool, err error)
	sync() error
	Close() error
}

type managedConfiguration struct {
	store managedConfigStore
	// Protected by localConfiguration.commit.
	stopping bool
	unsynced bool
}

func (c *localConfiguration) parseManaged(src []byte) (*activeConfiguration, error) {
	candidate, err := nodeconfig.Parse(src)
	if errors.Is(err, nodeconfig.ErrSize) {
		return nil, server.ErrConfigTooLarge
	}
	// Check known bearer strings before persisting bytes; prepare also checks
	// the decoded public identifiers that can appear in responses.
	if err != nil || c.containsConfigSecret(string(src)) {
		return nil, server.ErrConfigInvalid
	}
	next, err := c.prepare(candidate)
	if err != nil {
		return nil, server.ErrConfigInvalid
	}
	return next, nil
}

func (c *localConfiguration) validateManaged(ctx context.Context, src []byte) (server.ConfigIdentity, error) {
	if ctx.Err() != nil {
		return server.ConfigIdentity{}, server.ErrConfigUnavailable
	}
	next, err := c.parseManaged(src)
	if err != nil {
		return server.ConfigIdentity{}, err
	}
	return c.snapshotIdentity(next), nil
}

func (c *localConfiguration) applyManaged(ctx context.Context, expected string, src []byte) (server.ConfigIdentity, error) {
	if ctx.Err() != nil {
		return server.ConfigIdentity{}, server.ErrConfigUnavailable
	}
	next, err := c.parseManaged(src)
	if err != nil {
		return server.ConfigIdentity{}, err
	}
	c.commit.Lock()
	defer c.commit.Unlock()
	if ctx.Err() != nil || c.managed.stopping {
		return server.ConfigIdentity{}, server.ErrConfigUnavailable
	}
	active := c.active.Load()
	if active == nil {
		return server.ConfigIdentity{}, server.ErrConfigUnavailable
	}
	identical := active.Revision() == next.Revision() && active.Digest() == next.Digest()
	if !identical {
		_, used := c.accepted[next.Revision()]
		if expected != active.Revision() || used || len(c.accepted) >= maxProcessRevisions {
			return server.ConfigIdentity{}, server.ErrConfigConflict
		}
	}
	if c.managed.unsynced {
		if c.managed.store.sync() != nil {
			return server.ConfigIdentity{}, server.ErrConfigUnavailable
		}
		c.managed.unsynced = false
	}
	if identical {
		return c.snapshotIdentity(active), nil
	}
	// Do not cancel after beginning persistence. A lost response is reconciled
	// by status readback and an exact retry, not by guessing whether we wrote.
	renamed, err := c.managed.store.replace(src)
	if renamed {
		c.publish(next)
		c.managed.unsynced = err != nil
	}
	if !renamed || err != nil {
		return server.ConfigIdentity{}, server.ErrConfigUnavailable
	}
	return c.snapshotIdentity(next), nil
}
