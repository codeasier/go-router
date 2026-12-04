// Package routing orders operator-authorized attempt targets. It performs no
// I/O, holds no credentials and authorizes nothing: every attempt still needs
// its own durable receipt and its own final observation from the dispatcher.
//
// Ordering is deterministic fill-first by explicit priority. There is no
// rotation, health scoring, quota awareness or state carried between requests.
package routing

import (
	"errors"
	"math"
	"sort"
	"strings"

	"github.com/codeasier/go-router/internal/attemptlog"
)

const (
	MaxRoutes       = 256
	MaxCombos       = 32
	MaxComboTargets = 16
	MaxPlan         = 32
)

var (
	ErrInvalid   = errors.New("invalid routing configuration")
	ErrUnknown   = errors.New("unknown routing target")
	ErrAmbiguous = errors.New("ambiguous routing priority")
)

// Route is one operator-authorized (provider, model, connection) target.
// Priority is a positive integer, smaller first; it is only compared between
// active routes of the same model. Active is eligibility in this snapshot.
type Route struct {
	Provider     string
	Model        string // canonical provider/model
	ConnectionID string
	Priority     uint32
	Active       bool
}

// Combo publishes one ordered target list under a new name. Targets are
// canonical model IDs; each expands to that model's active routes by priority.
// A combo never changes an upstream model, credential or protocol.
type Combo struct {
	Name    string
	Targets []string
}

func validName(s string) bool { return attemptlog.ValidRouteIDs(s, s, s) }

// Validate rejects ambiguity instead of relying on input order: one model may
// not name the same connection twice, a model with several connections needs
// positive priorities, and equal priorities among its active routes are an
// error. Connection IDs are unique across the snapshot by construction; the
// caller owns that check because it also bounds the journal.
func Validate(routes []Route, combos []Combo) error {
	if len(routes) == 0 || len(routes) > MaxRoutes || len(combos) > MaxCombos {
		return ErrInvalid
	}
	byModel := make(map[string][]Route, len(routes))
	for _, r := range routes {
		if !attemptlog.ValidRouteIDs(r.Provider, r.Model, r.ConnectionID) ||
			!strings.HasPrefix(r.Model, r.Provider+"/") || len(r.Model) == len(r.Provider)+1 {
			return ErrInvalid
		}
		byModel[r.Model] = append(byModel[r.Model], r)
	}
	for _, group := range byModel {
		connections := make(map[string]bool, len(group))
		for _, r := range group {
			if connections[r.ConnectionID] {
				return ErrInvalid
			}
			connections[r.ConnectionID] = true
		}
		if len(group) == 1 {
			continue
		}
		seen := make(map[uint32]bool, len(group))
		for _, r := range group {
			if r.Priority == 0 {
				return ErrInvalid
			}
			if r.Active {
				if seen[r.Priority] {
					return ErrAmbiguous
				}
				seen[r.Priority] = true
			}
		}
	}
	names := make(map[string]bool, len(combos))
	for _, c := range combos {
		if !validName(c.Name) || names[c.Name] || len(c.Targets) == 0 || len(c.Targets) > MaxComboTargets {
			return ErrInvalid
		}
		names[c.Name] = true
		if _, isRoute := byModel[c.Name]; isRoute {
			return ErrInvalid
		}
		targets := make(map[string]bool, len(c.Targets))
		for _, t := range c.Targets {
			if targets[t] || len(activeRoutes(routes, t)) == 0 {
				return ErrUnknown
			}
			targets[t] = true
		}
	}
	return nil
}

// Resolve expands a published combo name or a canonical model ID into the
// ordered attempt list. An unknown name, an inactive-only model or an
// oversized plan fails closed; it never returns a partial or reordered plan.
func Resolve(name string, routes []Route, combos []Combo) ([]Route, error) {
	if !validName(name) {
		return nil, ErrUnknown
	}
	for _, c := range combos {
		if c.Name != name {
			continue
		}
		var plan []Route
		for _, target := range c.Targets {
			group := activeRoutes(routes, target)
			if len(group) == 0 {
				return nil, ErrUnknown
			}
			plan = append(plan, group...)
			if len(plan) > MaxPlan {
				return nil, ErrInvalid
			}
		}
		return plan, nil
	}
	plan := activeRoutes(routes, name)
	if len(plan) == 0 {
		return nil, ErrUnknown
	}
	if len(plan) > MaxPlan {
		return nil, ErrInvalid
	}
	return plan, nil
}

// activeRoutes returns one model's eligible routes in attempt order. Distinct
// active priorities make the result independent of snapshot order.
func activeRoutes(routes []Route, model string) []Route {
	var out []Route
	for _, r := range routes {
		if r.Model == model && r.Active {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority < out[j].Priority })
	return out
}

// Fact is one attempt's durable execution evidence for a routed request.
type Fact struct {
	Provider, Model, ConnectionID string
	Outcome                       attemptlog.Outcome
}

// Summary aggregates observed facts. Usage is nil unless at least one attempt
// executed and reported counters; a counter missing from any executing attempt
// stays unknown instead of becoming a lower bound.
type Summary struct {
	Facts []Fact
	Usage *attemptlog.Usage
}

func Executed(facts []Fact) int {
	n := 0
	for _, f := range facts {
		if f.Outcome.Execution == attemptlog.Executed {
			n++
		}
	}
	return n
}

func Summarize(facts []Fact) Summary {
	out := Summary{Facts: append([]Fact(nil), facts...)}
	var contributors []*attemptlog.Usage
	for _, f := range facts {
		if f.Outcome.Execution == attemptlog.Executed && f.Outcome.Usage != nil {
			contributors = append(contributors, f.Outcome.Usage)
		}
	}
	if len(contributors) == 0 {
		return out
	}
	sum := func(pick func(*attemptlog.Usage) *int64) *int64 {
		var total int64
		for _, u := range contributors {
			v := pick(u)
			if v == nil || *v > math.MaxInt64-total {
				return nil
			}
			total += *v
		}
		return &total
	}
	out.Usage = &attemptlog.Usage{
		InputTokens:     sum(func(u *attemptlog.Usage) *int64 { return u.InputTokens }),
		OutputTokens:    sum(func(u *attemptlog.Usage) *int64 { return u.OutputTokens }),
		TotalTokens:     sum(func(u *attemptlog.Usage) *int64 { return u.TotalTokens }),
		CachedInput:     sum(func(u *attemptlog.Usage) *int64 { return u.CachedInput }),
		CacheCreation:   sum(func(u *attemptlog.Usage) *int64 { return u.CacheCreation }),
		ReasoningOutput: sum(func(u *attemptlog.Usage) *int64 { return u.ReasoningOutput }),
	}
	return out
}
