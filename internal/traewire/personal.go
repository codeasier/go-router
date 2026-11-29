// Package traewire projects data from the Trae personal CN SOLO gateway.
// It is a pure protocol component: no I/O, credential storage, fallback,
// registration, or client-visible route is installed by importing it.
package traewire

import (
	"encoding/json"
	"errors"
	"strings"
)

const (
	personalID  = "trae"
	cnChat      = "https://trae-api-cn.mchost.guru/api/agent/v3/llm_utils_chat"
	cnDirectory = "https://trae-api-cn.mchost.guru/api/ide/v1/get_detail_param"
	maxDocument = 1 << 20
)

var (
	ErrBinding = errors.New("trae: personal CN binding required")
	ErrSize    = errors.New("trae: oversized wire input")
)

// Personal is returned only if both the selected lane and the connection's
// trusted owner record belong to the personal CN provider. These IDs must not
// come from client headers or request bodies. This is not authentication.
type Personal struct{ bound bool }

func Bind(provider, connectionProvider string) (Personal, error) {
	if provider != personalID || connectionProvider != personalID {
		return Personal{}, ErrBinding
	}
	return Personal{bound: true}, nil
}

// Endpoints are constants: no client-supplied host, session ID or fallback.
func (p Personal) Endpoints() (chat, directory string, err error) {
	if !p.bound {
		return "", "", ErrBinding
	}
	return cnChat, cnDirectory, nil
}

// Channels returns a value copy. Map each channel's response to the matching
// slot in Resolve; an unsuccessful channel response must be left empty.
func Channels() [5]string {
	return [5]string{"solo_work_remote", "solo_work_lite", "solo_agent_remote", "chat_v3", "solo_coder"}
}

type Target struct {
	ConfigName string `json:"configName"`
	Function   string `json:"function"`
}

// Resolve follows CN directory order, keeping the first occurrence of each
// exact ID. For a lookup across all rows, IDs take priority over display names.
func (p Personal) Resolve(docs [5]json.RawMessage, requested string) (Target, error) {
	if !p.bound {
		return Target{}, ErrBinding
	}
	if len(requested) > maxDocument {
		return Target{}, ErrSize
	}
	type entry struct{ id, name, function string }
	rows := make([]entry, 0)
	seen := make(map[string]bool)
	for i, fn := range Channels() {
		if len(docs[i]) > maxDocument {
			return Target{}, ErrSize
		}
		var doc map[string]json.RawMessage
		if json.Unmarshal(docs[i], &doc) != nil {
			continue
		}
		var list []json.RawMessage
		if json.Unmarshal(doc["config_info_list"], &list) != nil {
			continue
		}
		for _, raw := range list {
			var row map[string]any
			if json.Unmarshal(raw, &row) != nil {
				continue
			}
			if remote, ok := row["use_remote_service"].(bool); ok && !remote {
				continue
			}
			usage, _ := row["usage"].(string)
			if usage != "" && usage != "chat_completion" && usage != "custom_model" {
				continue
			}
			id, _ := row["config_name"].(string)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			d, _ := row["display_config"].(map[string]any)
			name, _ := d["display_name"].(string)
			if name == "" || name == "-" {
				name = id
			}
			rows = append(rows, entry{id, name, fn})
		}
	}
	// ECMAScript trim removes BOM but not NEXT LINE.
	requested = strings.Trim(requested, "\u0009\u000a\u000b\u000c\u000d\u0020\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
	key := lowerKey(requested)
	for _, r := range rows {
		if lowerKey(r.id) == key {
			return Target{r.id, r.function}, nil
		}
	}
	for _, r := range rows {
		if lowerKey(r.name) == key {
			return Target{r.id, r.function}, nil
		}
	}
	if requested == "" {
		requested = "glm-5.2"
	}
	return Target{requested, "solo_work_lite"}, nil
}
