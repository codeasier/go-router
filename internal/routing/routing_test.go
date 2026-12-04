package routing

import (
	"errors"
	"math"
	"testing"

	"github.com/codeasier/go-router/internal/attemptlog"
)

func route(provider, model, connection string, priority uint32, active bool) Route {
	return Route{Provider: provider, Model: provider + "/" + model, ConnectionID: connection, Priority: priority, Active: active}
}

func ids(plan []Route) []string {
	out := make([]string, 0, len(plan))
	for _, r := range plan {
		out = append(out, r.ConnectionID)
	}
	return out
}

func equal(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestResolveOrdersByPriorityNotSnapshotOrder(t *testing.T) {
	routes := []Route{
		route("custom", "m", "c-third", 3, true),
		route("custom", "m", "c-first", 1, true),
		route("custom", "m", "c-second", 2, true),
		route("custom", "m", "c-off", 9, false),
		route("other", "m", "o-only", 0, true),
	}
	if err := Validate(routes, nil); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		plan, err := Resolve("custom/m", routes, nil)
		if err != nil || !equal(ids(plan), []string{"c-first", "c-second", "c-third"}) {
			t.Fatal("wrong deterministic order", ids(plan), err)
		}
	}
	plan, err := Resolve("other/m", routes, nil)
	if err != nil || !equal(ids(plan), []string{"o-only"}) {
		t.Fatal("single-route model must not require a priority", ids(plan), err)
	}
}

func TestValidateRejectsAmbiguity(t *testing.T) {
	for name, tc := range map[string]struct {
		routes []Route
		combos []Combo
		want   error
	}{
		"tie":             {[]Route{route("custom", "m", "a", 1, true), route("custom", "m", "b", 1, true)}, nil, ErrAmbiguous},
		"missing":         {[]Route{route("custom", "m", "a", 1, true), route("custom", "m", "b", 0, true)}, nil, ErrInvalid},
		"same-connection": {[]Route{route("custom", "m", "a", 1, true), route("custom", "m", "a", 2, true)}, nil, ErrInvalid},
		"empty":           {nil, nil, ErrInvalid},
		"prefix":          {[]Route{{Provider: "custom", Model: "other/m", ConnectionID: "a", Active: true}}, nil, ErrInvalid},
		"bad-id":          {[]Route{{Provider: "custom", Model: "custom/m", ConnectionID: "a b", Active: true}}, nil, ErrInvalid},
		"unknown-target":  {[]Route{route("custom", "m", "a", 0, true)}, []Combo{{"combo/x", []string{"custom/absent"}}}, ErrUnknown},
		"inactive-target": {[]Route{route("custom", "m", "a", 1, false)}, []Combo{{"combo/x", []string{"custom/m"}}}, ErrUnknown},
		"duplicate-target": {[]Route{route("custom", "m", "a", 0, true)},
			[]Combo{{"combo/x", []string{"custom/m", "custom/m"}}}, ErrUnknown},
		"empty-combo":    {[]Route{route("custom", "m", "a", 0, true)}, []Combo{{"combo/x", nil}}, ErrInvalid},
		"combo-is-route": {[]Route{route("custom", "m", "a", 0, true)}, []Combo{{"custom/m", []string{"custom/m"}}}, ErrInvalid},
		"duplicate-combo": {[]Route{route("custom", "m", "a", 0, true)},
			[]Combo{{"combo/x", []string{"custom/m"}}, {"combo/x", []string{"custom/m"}}}, ErrInvalid},
		"bad-combo-name": {[]Route{route("custom", "m", "a", 0, true)}, []Combo{{"combo x", []string{"custom/m"}}}, ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			if err := Validate(tc.routes, tc.combos); !errors.Is(err, tc.want) {
				t.Fatal("wrong validation result", err)
			}
		})
	}
}

func TestResolveComboExpandsTargetsThenPriority(t *testing.T) {
	routes := []Route{
		route("alpha", "m", "a1", 2, true),
		route("alpha", "m", "a2", 1, true),
		route("beta", "m", "b1", 1, true),
	}
	combos := []Combo{{Name: "combo/resilient", Targets: []string{"beta/m", "alpha/m"}}}
	if err := Validate(routes, combos); err != nil {
		t.Fatal(err)
	}
	plan, err := Resolve("combo/resilient", routes, combos)
	if err != nil || !equal(ids(plan), []string{"b1", "a2", "a1"}) {
		t.Fatal("combo order must be target order, then priority", ids(plan), err)
	}
	if _, err := Resolve("combo/absent", routes, combos); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
	if _, err := Resolve("alpha/absent", routes, combos); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
	if _, err := Resolve("../etc", routes, combos); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
}

func TestResolveBoundsPlan(t *testing.T) {
	var routes []Route
	var targets []string
	for i := 0; i < 9; i++ {
		model := string(rune('a'+i)) + "-model"
		for j := 1; j <= 4; j++ {
			routes = append(routes, route("custom", model, model+"-c"+string(rune('0'+j)), uint32(j), true))
		}
		targets = append(targets, "custom/"+model)
	}
	if err := Validate(routes, []Combo{{"combo/big", targets}}); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve("combo/big", routes, []Combo{{"combo/big", targets}}); !errors.Is(err, ErrInvalid) {
		t.Fatal("oversized plan must fail closed", err)
	}
}

func TestSummarizeOnlyCountsExecutedUsage(t *testing.T) {
	in, out, total := int64(2), int64(3), int64(5)
	cached := int64(1)
	facts := []Fact{
		{Provider: "custom", Model: "custom/m", ConnectionID: "a", Outcome: attemptlog.Outcome{Execution: attemptlog.NotSent}},
		{Provider: "custom", Model: "custom/m", ConnectionID: "b", Outcome: attemptlog.Outcome{Execution: attemptlog.RejectedWithoutExecution, HTTPStatus: 429}},
		{Provider: "custom", Model: "custom/m", ConnectionID: "c", Outcome: attemptlog.Outcome{Execution: attemptlog.Unknown, HTTPStatus: 502}},
	}
	if s := Summarize(facts); s.Usage != nil || Executed(facts) != 0 || len(s.Facts) != 3 {
		t.Fatal("non-executed attempts contributed usage")
	}
	facts = append(facts, Fact{Provider: "custom", Model: "custom/m", ConnectionID: "d", Outcome: attemptlog.Outcome{
		Execution: attemptlog.Executed, Complete: true,
		Usage: &attemptlog.Usage{InputTokens: &in, OutputTokens: &out, TotalTokens: &total, CachedInput: &cached},
	}})
	s := Summarize(facts)
	if Executed(facts) != 1 || s.Usage == nil || *s.Usage.InputTokens != 2 || *s.Usage.OutputTokens != 3 ||
		*s.Usage.TotalTokens != 5 || *s.Usage.CachedInput != 1 || s.Usage.CacheCreation != nil || s.Usage.ReasoningOutput != nil {
		t.Fatal("executed usage was altered or invented", s.Usage)
	}
	// A counter missing from one executing attempt stays unknown overall.
	second := Fact{Provider: "custom", Model: "custom/m", ConnectionID: "e", Outcome: attemptlog.Outcome{
		Execution: attemptlog.Executed, Complete: true, Usage: &attemptlog.Usage{InputTokens: &in},
	}}
	if s := Summarize([]Fact{facts[3], second}); s.Usage == nil || s.Usage.OutputTokens != nil || s.Usage.TotalTokens != nil || *s.Usage.InputTokens != 4 {
		t.Fatal("partially reported counters must not become a lower bound", s.Usage)
	}
	// Overflow is unknown, never wrapped.
	big := int64(math.MaxInt64)
	if s := Summarize([]Fact{facts[3], {Outcome: attemptlog.Outcome{Execution: attemptlog.Executed, Complete: true, Usage: &attemptlog.Usage{InputTokens: &big}}}}); s.Usage.InputTokens != nil {
		t.Fatal("counter overflow was wrapped")
	}
}
