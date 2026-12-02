// Package codexcatal is the static Codex LLM catalog from 9router's
// build/v0.5.123-patch (dc5081566f5a68d9937690c179f09f211673030a).
package codexcatal

import (
	"slices"
	"strings"

	"github.com/codeasier/go-router/internal/codexwire"
)

type entry struct {
	id, upstream string
	lite         bool
}

// The Chat and Responses model table is shared by both lanes. Image generation
// and transcription are separate upstream APIs, not LLM catalog entries.
var models = []entry{
	{"gpt-6.2-sol", "gpt-6.2-sol", true},
	{"gpt-6.2-sol[1m]", "gpt-6.2-sol", true},
	{"gpt-6.2-sol-parallel", "gpt-6.2-sol", false},
	{"gpt-6.2-astra", "gpt-6.2-astra", false},
	{"gpt-6.2-astra[1m]", "gpt-6.2-astra", false},
	{"gpt-6.1-sol", "gpt-6.1-sol", true},
	{"gpt-6.1-terra", "gpt-6.1-terra", true},
	{"gpt-6.1-sol-parallel", "gpt-6.1-sol", false},
	{"gpt-6-astra", "gpt-6-astra", false},
	{"gpt-6-astra[1m]", "gpt-6-astra", false},
	{"gpt-6-sol", "gpt-6-sol", true},
	{"gpt-6-sol[1m]", "gpt-6-sol", true},
	{"gpt-6-luna", "gpt-6-luna", true},
	{"gpt-6-luna[1m]", "gpt-6-luna", true},
	{"gpt-5.6-sol", "gpt-5.6-sol", false},
	{"gpt-5.6-sol[1m]", "gpt-5.6-sol", false},
	{"gpt-5.6-sol-review", "gpt-5.6-sol", false},
	{"gpt-5.6-terra", "gpt-5.6-terra", false},
	{"gpt-5.6-terra[1m]", "gpt-5.6-terra", false},
	{"gpt-5.6-terra-review", "gpt-5.6-terra", false},
	{"gpt-5.6-luna", "gpt-5.6-luna", false},
	{"gpt-5.6-luna[1m]", "gpt-5.6-luna", false},
	{"gpt-5.6-luna-review", "gpt-5.6-luna", false},
	{"gpt-daybreak-blue-latest", "gpt-daybreak-blue-latest", false},
	{"gpt-reserve", "gpt-reserve", false},
	{"codex-auto-review", "codex-auto-review", false},
}

func IDs() []string {
	ids := make([]string, 0, len(models))
	for _, e := range models {
		ids = append(ids, e.id)
	}
	return ids
}

func Lane(qualified string) (provider, model string, ok bool) {
	prefix, model, ok := strings.Cut(qualified, "/")
	if !ok {
		return "", "", false
	}
	switch prefix {
	case "cx", "codex":
		return "codex", model, true
	case "cx-new", "codex-backup":
		return "codex-backup", model, true
	default:
		return "", "", false
	}
}

// InferenceLane adds the pinned bare-model shorthand for the known catalog.
// A bare model always means primary, even when only the backup is provisioned.
func InferenceLane(id string) (provider, model string, ok bool) {
	if provider, model, ok = Lane(id); ok || strings.Contains(id, "/") {
		return
	}
	if _, _, _, found := Lookup(id); found {
		return "codex", id, true
	}
	return "", "", false
}

func Lookup(id string) (base string, model codexwire.Model, opts codexwire.UpstreamOptions, ok bool) {
	var effort string
	if i := strings.LastIndexByte(id, '('); i > 0 && strings.HasSuffix(id, ")") {
		id, effort = id[:i], id[i+1:len(id)-1]
		if effort == "" {
			return "", model, opts, false
		}
	}
	var found entry
	for _, e := range models {
		if id == e.id {
			found = e
			break
		}
	}
	var legacy string
	if found.id == "" && effort == "" {
		for _, level := range []string{"none", "minimal", "low", "medium", "high", "xhigh"} {
			if name, ok := strings.CutSuffix(id, "-"+level); ok {
				for _, e := range models {
					if e.id == name {
						found, legacy = e, level
						break
					}
				}
			}
		}
	}
	if found.id == "" {
		return "", model, opts, false
	}
	for _, e := range models {
		if e.id == found.upstream {
			opts.BaseModelLite = e.lite
			break
		}
	}
	levels := []string{"none", "minimal", "low", "medium", "high", "xhigh"}
	switch {
	case opts.BaseModelLite:
		levels = []string{"low", "medium", "high", "xhigh", "max"}
	case strings.HasPrefix(found.upstream, "gpt-5.6-sol"), strings.HasPrefix(found.upstream, "gpt-5.6-terra"):
		levels = append(levels, "max", "ultra")
	case strings.HasPrefix(found.upstream, "gpt-6"), strings.HasPrefix(found.upstream, "gpt-5.6-luna"):
		levels = append(levels, "max")
	case found.upstream == "codex-auto-review":
		levels = []string{"low", "medium", "high", "xhigh"}
	}
	if effort != "" && !slices.Contains(levels, effort) {
		return "", model, opts, false
	}
	opts.ReasoningLevels, opts.EffortOverride, opts.LegacyEffort = levels, effort, legacy
	return found.id, codexwire.Model{Upstream: found.upstream, Lite: found.lite, DefaultInstructions: defaultInstructions}, opts, true
}
