package oauthconnection

import "errors"

const maxLocalCandidates = 128

// ErrAmbiguousSelection indicates duplicate binding metadata or tied active
// priorities. It carries no provider, account or connection identifiers.
var ErrAmbiguousSelection = errors.New("ambiguous local OAuth connection selection")

// LocalCandidate describes one operator-authorized OAuth binding before any
// store lookup or dispatch. It is not a credential or a statement that a
// stored credential is usable. Priority is an explicit positive integer;
// smaller values are preferred. Active is eligibility in this local snapshot.
type LocalCandidate struct {
	Key      Key
	Priority uint32
	Active   bool
}

// SelectLocalConnection returns at most one binding from a fixed,
// already authorized, provider-scoped candidate snapshot. The caller must
// determine eligibility and allowed bindings before calling: neither account
// membership nor priorities may be derived from inbound request input.
//
// This is the default fill-first ordering only, not a router or retry API.
// It neither modifies the caller's snapshot nor reads, claims, or refreshes
// credentials; Manager.Access separately checks the selected binding at use.
// If that access or dispatch fails, this result is not permission to select
// another binding. Missing priorities, mixed providers and malformed keys
// are errors, including on inactive entries. Connection IDs must be unique
// within the snapshot, even between accounts, so a downstream journal can
// identify the chosen binding. Equal active priorities are rejected instead
// of relying on input order.
func SelectLocalConnection(provider string, candidates []LocalCandidate) (Key, error) {
	if !idOK(provider) || len(candidates) > maxLocalCandidates {
		return Key{}, ErrBinding
	}
	ids := make(map[string]struct{}, len(candidates))
	priorities := make(map[uint32]struct{}, len(candidates))
	var best LocalCandidate
	ambiguous := false
	for _, c := range candidates {
		k := c.Key
		if k.Provider != provider || !idOK(k.Account) || !idOK(k.Connection) || c.Priority == 0 {
			return Key{}, ErrBinding
		}
		if _, exists := ids[k.Connection]; exists {
			ambiguous = true
		}
		ids[k.Connection] = struct{}{}
		if !c.Active {
			continue
		}
		if _, exists := priorities[c.Priority]; exists {
			ambiguous = true
		}
		priorities[c.Priority] = struct{}{}
		if best.Priority == 0 || c.Priority < best.Priority {
			best = c
		}
	}
	if ambiguous {
		return Key{}, ErrAmbiguousSelection
	}
	if best.Priority == 0 {
		return Key{}, ErrUnavailable
	}
	return best.Key, nil
}
