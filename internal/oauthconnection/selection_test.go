package oauthconnection

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func localCandidate(id string, priority uint32, active bool) LocalCandidate {
	return LocalCandidate{Key{Provider: "local", Account: "account-" + id, Connection: id}, priority, active}
}

// Oracle: codeasier/9router @39a793a282629ad8f1bfd6ce703e5dad26be700a.
// Execute getProviderCredentials (src/sse/services/auth.js) and its actual
// getProviderConnections (src/lib/db/repos/connectionsRepo.js) with fixture DB
// rows, no strategy override, no proxy, no vendor I/O. The fixture DB asserts
// the query filters by provider and isActive. The model-lock case gives us
// only the already eligible snapshot. It does not port model-lock policy.
// Source SHA-256:
//
//	2fe22f89a3b39922def2d35944bc5b433f512c4787a1b1b8b6a30453fff32776
//	cd4e66e3309a59e5141d5a53c559263d7e690e926b3723ed1361cfa4f2b57236
func TestLocalConnectionFillFirstReference(t *testing.T) {
	c := localCandidate
	for _, row := range []struct {
		name string
		in   []LocalCandidate
		want string
	}{
		{"empty", nil, ""},
		{"only-inactive", []LocalCandidate{c("off", 1, false)}, ""},
		{"single", []LocalCandidate{c("left", 3, true)}, "left"},
		{"unsorted", []LocalCandidate{c("tail", 60, true), c("first", 2, true), c("middle", 31, true)}, "first"},
		{"inactive-outranks-active", []LocalCandidate{c("off", 1, false), c("tail", 10, true), c("first", 2, true)}, "first"},
		{"inactive-same-priority", []LocalCandidate{c("off", 2, false), c("first", 2, true)}, "first"},
		{"model-locked-pre-filtered", []LocalCandidate{c("usable", 9, true)}, "usable"},
		{"outside-provider-pre-filtered", []LocalCandidate{c("local", 4, true)}, "local"},
		{"large-positive", []LocalCandidate{c("tail", math.MaxUint32, true), c("first", 1000, true)}, "first"},
	} {
		t.Run(row.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				in := slices.Clone(row.in)
				if reverse {
					slices.Reverse(in)
				}
				before := slices.Clone(in)
				got, err := SelectLocalConnection("local", in)
				if !slices.Equal(before, in) {
					t.Fatal("selection changed the input snapshot")
				}
				if row.want == "" {
					if got != (Key{}) || !errors.Is(err, ErrUnavailable) {
						t.Fatalf("expected no eligible connection: %v", err)
					}
				} else if err != nil || got != c(row.want, 1, true).Key {
					t.Fatalf("unexpected selection: %v", err)
				}
			}
		})
	}
}

func TestLocalConnectionRejectsInvalidAndAmbiguousScope(t *testing.T) {
	c := localCandidate
	mixed := c("foreign", 10, true)
	mixed.Key.Provider = "other"
	wrongCase := c("wrong-case", 2, true)
	wrongCase.Key.Provider = "Local"
	badAccount := c("no-account", 3, false)
	badAccount.Key.Account = ""
	badConnection := c("bad-conn", 3, false)
	badConnection.Key.Connection = "bad/id"
	longConn := c(strings.Repeat("x", 257), 3, true)
	longConn.Key.Account = "account"
	staleDuplicate := c("first", 4, false)
	crossAccount := c("first", 4, false)
	crossAccount.Key.Account = "other-account"
	for _, row := range []struct {
		name, provider string
		in             []LocalCandidate
		want           error
	}{
		{"missing-provider", "", nil, ErrBinding},
		{"invalid-provider", "local ", nil, ErrBinding},
		{"other-provider", "local", []LocalCandidate{c("first", 1, true), mixed}, ErrBinding},
		{"case-different-provider", "local", []LocalCandidate{c("first", 1, true), wrongCase}, ErrBinding},
		{"missing-account-on-inactive", "local", []LocalCandidate{c("first", 1, true), badAccount}, ErrBinding},
		{"bad-connection-on-inactive", "local", []LocalCandidate{c("first", 1, true), badConnection}, ErrBinding},
		{"too-long-connection", "local", []LocalCandidate{longConn}, ErrBinding},
		{"zero-priority-active", "local", []LocalCandidate{c("first", 0, true)}, ErrBinding},
		{"zero-priority-inactive", "local", []LocalCandidate{c("first", 1, true), c("off", 0, false)}, ErrBinding},
		{"duplicate-live", "local", []LocalCandidate{c("first", 1, true), c("first", 4, true)}, ErrAmbiguousSelection},
		{"duplicate-disabled-first", "local", []LocalCandidate{staleDuplicate, c("first", 1, true)}, ErrAmbiguousSelection},
		{"duplicate-cross-account", "local", []LocalCandidate{c("first", 1, true), crossAccount}, ErrAmbiguousSelection},
		// The pinned source picks whichever equal row the DB happened to
		// return first. No input order is authorized as a tie-break here.
		{"equal-active-best", "local", []LocalCandidate{c("tie-a", 1, true), c("tie-b", 1, true)}, ErrAmbiguousSelection},
		{"equal-active-later", "local", []LocalCandidate{c("first", 1, true), c("tie-a", 2, true), c("tie-b", 2, true)}, ErrAmbiguousSelection},
	} {
		t.Run(row.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				in := slices.Clone(row.in)
				if reverse {
					slices.Reverse(in)
				}
				if got, err := SelectLocalConnection(row.provider, in); got != (Key{}) || !errors.Is(err, row.want) {
					t.Fatalf("expected fail-closed selection: %v", err)
				}
			}
		})
	}
}

func TestLocalConnectionBoundsAndIdentity(t *testing.T) {
	in := make([]LocalCandidate, maxLocalCandidates, maxLocalCandidates+1)
	for i := range in {
		in[i] = localCandidate(fmt.Sprintf("scope-%d", i), uint32(len(in)-i), true)
	}
	if got, err := SelectLocalConnection("local", in); got != in[len(in)-1].Key || err != nil {
		t.Fatalf("maximum-size pool did not select its best candidate: %v", err)
	}
	in = append(in, localCandidate("extra", math.MaxUint32, false))
	if got, err := SelectLocalConnection("local", in); got != (Key{}) || !errors.Is(err, ErrBinding) {
		t.Fatalf("oversize snapshot accepted: %v", err)
	}

	exact := []LocalCandidate{localCandidate("ID", 1, true), localCandidate("id", 2, true)}
	if got, err := SelectLocalConnection("local", exact); got != (Key{"local", "account-ID", "ID"}) || err != nil {
		t.Fatalf("binding identity was not exact: %v", err)
	}
}

func TestLocalConnectionSelectionDoesNotGrantUseOrFallback(t *testing.T) {
	otherKey := Key{Provider: testKey.Provider, Account: "other-account", Connection: "other-connection"}
	ordered := []LocalCandidate{{testKey, 2, true}, {otherKey, 3, true}}
	selected, err := SelectLocalConnection(testKey.Provider, ordered)
	if err != nil || selected != testKey {
		t.Fatalf("unexpected fixed candidate: %v", err)
	}

	// The authoritative store has disabled the selected binding since the
	// operator snapshot. Access denies it even though the other row is fresh.
	s := stored(testKey, otherKey)
	s.rows[testKey] = Record{Credentials: Credentials{Key: testKey}, Revision: 2}
	other := s.rows[otherKey]
	other.Credentials = creds(otherKey, "other-valid", 2*time.Hour)
	s.rows[otherKey] = other
	m := mgr(t, s, noExchange)
	denied(t, m, t.Context(), selected, ErrUnavailable)
	if got, err := m.Access(t.Context(), otherKey); err != nil || got != other.Access {
		t.Fatalf("test's unrelated credential was not independently usable: %v", err)
	}
}
