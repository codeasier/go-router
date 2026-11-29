// Package traeenterprisewire plans the CN enterprise SOLO request. It has no
// transport, credential access, process-global catalog, or personal-route fallback.
package traeenterprisewire

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
)

const (
	Provider       = "trae-enterprise"
	ChatURL        = "https://console.enterprise.trae.cn/api/agent/v3/llm_utils_chat"
	DirectoryURL   = "https://console.enterprise.trae.cn/api/ide/v1/get_detail_param"
	defaultChannel = "solo_work_lite"
	defaultModel   = "glm-5.2"
)

// Owner is trusted configuration/credential-store metadata, never ingress,
// a user-supplied claim, or copied from the requested route. Generation is an
// opaque non-secret credential generation; a rotation invalidates old catalog data.
type Owner struct{ Provider, ConnectionID, Generation string }

var errOwner = errors.New("enterprise connection ownership mismatch")
var errCatalog = errors.New("invalid enterprise directory")

func (o Owner) valid() bool {
	return o.Provider == Provider && identifier(o.ConnectionID) && identifier(o.Generation)
}

func identifier(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// Connection contains only the verified non-secret identity. Credential
// material, OAuth exchange and transport deliberately live outside this package.
type Connection struct{ owner Owner }

// Bind verifies the router-selected owner against independently resolved
// credential metadata. A missing credential is represented by the zero Owner.
func Bind(selected, credential Owner) (Connection, error) {
	if !selected.valid() || selected != credential {
		return Connection{}, errOwner
	}
	return Connection{owner: selected}, nil
}

// Channels returns a new ordered collection each call; the global-only directory
// and caller-specified hosts/channels are intentionally not configurable.
func Channels() [5]string {
	return [5]string{"solo_work_remote", "solo_work_lite", "solo_agent_remote", "chat_v3", "solo_coder"}
}

// Row is the supported subset of a remote directory row; nil Remote means the
// upstream omitted use_remote_service. A page is one already-bounded, decoded
// config_info_list response (no credential or response body is retained).
type Row struct {
	ID, Name, Usage string
	Remote          *bool
}
type Page struct {
	Owner   Owner
	Channel string
	Rows    []Row
}
type Model struct{ ID, Name, Channel string }

// Catalog is an immutable snapshot. Missing/failed channels may be omitted.
// A snapshot from a different connection or credential generation is an error,
// never an instruction to retry under that connection.
type Catalog struct {
	owner  Owner
	models []Model
}

func (c Connection) Catalog(pages []Page) (Catalog, error) {
	if !c.owner.valid() {
		return Catalog{}, errOwner
	}
	channels := Channels()
	if len(pages) > len(channels) {
		return Catalog{}, errCatalog
	}
	ordered := make(map[string][]Row, len(pages))
	for _, p := range pages {
		if p.Owner != c.owner {
			return Catalog{}, errOwner
		}
		valid := false
		for _, ch := range channels {
			if ch == p.Channel {
				valid = true
				break
			}
		}
		if _, ok := ordered[p.Channel]; ok || !valid {
			return Catalog{}, errCatalog
		}
		ordered[p.Channel] = p.Rows
	}
	seen := map[string]bool{}
	cat := Catalog{owner: c.owner}
	for _, ch := range channels {
		for _, r := range ordered[ch] {
			if r.ID == "" || seen[r.ID] || r.Remote != nil && !*r.Remote || r.Usage != "" && r.Usage != "chat_completion" && r.Usage != "custom_model" {
				continue
			}
			name := r.Name
			if name == "" || name == "-" {
				name = r.ID
			}
			cat.models = append(cat.models, Model{r.ID, name, ch})
			seen[r.ID] = true
		}
	}
	return cat, nil
}
func (c Catalog) Models() []Model { return append([]Model(nil), c.models...) }

// Fields are adapter-owned SOLO payload fields. NewFields takes no incoming
// session, gateway, provider, function, or authorization header and generates a
// fresh enterprise session even on two otherwise identical requests. The common
// message/tool translator supplies only messages, tools, and reasoning_effort;
// these fields must not be overlaid by untrusted request JSON.
type Fields struct {
	Model      string `json:"model"`
	ConfigName string `json:"config_name"`
	Function   string `json:"function"`
	Stream     bool   `json:"stream"`
	SessionID  string `json:"session_id"`
}

func (c Connection) NewFields(ctx context.Context, catalog Catalog, requested string) (Fields, error) {
	if !c.owner.valid() || catalog.owner != c.owner {
		return Fields{}, errOwner
	}
	if err := ctx.Err(); err != nil {
		return Fields{}, err
	}
	id := strings.Trim(requested, "\t\n\v\f\r \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
	channel := defaultChannel
	// Exact config name has priority over all display aliases, independent
	// of directory ordering. Case-insensitive lookup uses the reference domain.
	lookup := lowerKey(id)
	found := false
	for _, row := range catalog.models {
		if lowerKey(row.ID) == lookup {
			id, channel, found = row.ID, row.Channel, true
			break
		}
	}
	if !found {
		for _, row := range catalog.models {
			if lowerKey(row.Name) == lookup {
				id, channel = row.ID, row.Channel
				break
			}
		}
	}
	if id == "" {
		id = defaultModel
	}
	return Fields{id, id, channel, true, newSession()}, nil
}
func newSession() string {
	var uuid [16]byte
	rand.Read(uuid[:])
	uuid[6] = uuid[6]&0x0f | 0x40
	uuid[8] = uuid[8]&0x3f | 0x80
	var raw [32]byte
	hex.Encode(raw[:], uuid[:])
	return string(raw[:8]) + "-" + string(raw[8:12]) + "-" + string(raw[12:16]) + "-" + string(raw[16:20]) + "-" + string(raw[20:])
}
