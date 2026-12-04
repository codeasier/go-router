package import9r

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Source table and column names from the pinned 9router schema
// (build/v0.5.123-patch). The importer reads them; it never writes to them.
const (
	tableProviderConnections = "providerConnections"
	tableProviderNodes       = "providerNodes"
	tableCombos              = "combos"
	tableKV                  = "kv"
	tableSettings            = "settings"
	tableMeta                = "_meta"

	kvScopeModelAliases = "modelAliases"

	// credentialRefPrefix marks an imported connection whose credential still
	// lives in 9router. The reference is opaque and carries no secret.
	credentialRefPrefix = "9router:providerConnections:"
)

// authTypeMap maps 9router authType values to go-router auth types. Anything
// else, such as `cookie`, is reported and skipped instead of guessed.
var authTypeMap = map[string]string{
	"apikey": "api_key",
	"oauth":  "oauth",
	"none":   "none",
}

// defaultLegacyProviderIDs maps retired 9router provider IDs to the IDs
// go-router publishes. Callers may add mappings through Options.
var defaultLegacyProviderIDs = map[string]string{
	"xiaomi-tokenplan-cn": "xiaomi-tokenplan",
}

// connectionMetadataKeys is the allowlist of non-secret top-level keys copied
// from providerConnections.data. Everything else, including apiKey,
// accessToken, refreshToken and idToken, is dropped and counted.
var connectionMetadataKeys = []string{"defaultModel", "displayName", "scope", "allowOverwrite"}

// providerSpecificMetadataKeys is the allowlist inside
// providerConnections.data.providerSpecificData. Proxy URLs, account IDs,
// device IDs and tokens in that object are never copied.
var providerSpecificMetadataKeys = []string{"prefix", "nodeName", "region", "userRegion", "aiRegion", "protocol", "chatRoute"}

// nodeMetadataKeys is the allowlist for providerNodes.data. baseUrl is mapped
// to its own column and therefore excluded here.
var nodeMetadataKeys = []string{"prefix"}

// outOfScopeTables explains why a present source table is not imported.
var outOfScopeTables = map[string]string{
	"apiKeys":                  "service keys are out of scope for M3.2 and contain credential material",
	"usageHistory":             "historical telemetry; the table also carries an apiKey column",
	"usageDaily":               "aggregated telemetry; no go-router contract yet",
	"requestDetails":           "per-request telemetry; no go-router contract yet",
	"proxyPools":               "no go-router equivalent in M3.2",
	"codexResetCreditAttempts": "no go-router equivalent in M3.2",
}

// kvScopeReasons explains why a non-alias kv scope is not imported.
var kvScopeReasons = map[string]string{
	"customModels":              "provider/model catalog is not imported; go-router binds models separately",
	"disabledModels":            "no go-router contract yet",
	"pricing":                   "billing and pricing are out of scope",
	"gemini_thought_signatures": "opaque provider blobs; not imported",
}

func allowlisted(allow []string, key string) bool {
	for _, candidate := range allow {
		if candidate == key {
			return true
		}
	}
	return false
}

func legacyProviderMap(extra map[string]string) map[string]string {
	out := make(map[string]string, len(defaultLegacyProviderIDs)+len(extra))
	for from, to := range defaultLegacyProviderIDs {
		out[from] = to
	}
	for from, to := range extra {
		out[from] = to
	}
	return out
}

// protectedDataDirs returns the directories that require explicit approval.
func protectedDataDirs(extra []string) []string {
	dirs := append([]string(nil), extra...)
	if env := strings.TrimSpace(os.Getenv("DATA_DIR")); env != "" {
		dirs = append(dirs, env)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".9router", "db"))
	}
	return dirs
}

func resolvePath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

// insideProtected reports whether path is one of dirs or lives under one.
func insideProtected(path string, dirs []string) bool {
	target := resolvePath(path)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		clean := resolvePath(filepath.Clean(dir))
		if target == clean || strings.HasPrefix(target, clean+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// metadataDocument builds a deterministic JSON object from allowlisted keys.
func metadataDocument(source map[string]json.RawMessage, allow []string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for key, raw := range source {
		if allowlisted(allow, key) {
			out[key] = raw
		}
	}
	return out
}

func marshalMetadata(doc map[string]json.RawMessage) (string, error) {
	if len(doc) == 0 {
		return "{}", nil
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func decodeObject(raw string) (map[string]json.RawMessage, bool) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || doc == nil {
		return nil, false
	}
	return doc, true
}

func decodeString(raw json.RawMessage) (string, bool) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

// valueCarriesCredentials reports whether a JSON string looks like a URL with
// embedded userinfo, for example https://user:pass@host.
func valueCarriesCredentials(raw json.RawMessage) bool {
	text, ok := decodeString(raw)
	if !ok || !strings.Contains(text, "://") {
		return false
	}
	scheme, rest, found := strings.Cut(text, "://")
	if !found || scheme == "" {
		return false
	}
	authority := rest
	if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
		authority = rest[:idx]
	}
	return strings.Contains(authority, "@")
}
