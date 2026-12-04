package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Queryer is satisfied by *sql.DB and *sql.Tx. Reads take a Queryer so a
// caller can read through the reader pool or inside a write transaction.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

var (
	// ErrInvalid means a record failed repository validation.
	ErrInvalid = errors.New("store: invalid record")
	// ErrExists means a create collided with an existing primary key.
	ErrExists = errors.New("store: record already exists")
	// ErrNotFound means the requested record does not exist.
	ErrNotFound = errors.New("store: record not found")
)

const (
	maxIdentifierLen       = 128
	maxTextLen             = 512
	maxCredentialRefLen    = 256
	maxMetadataBytes       = 64 << 10
	maxModelsPerConnection = 1024
	maxComboTargets        = 64
	authTypeNone           = "none"
	authTypeAPIKey         = "api_key"
	authTypeOAuth          = "oauth"
	aliasProtocolAny       = ""
	aliasProtocolChat      = "chat"
)

var (
	identifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]*$`)
	// rawKeyPrefixes catch the common mistake of passing a literal credential
	// where a reference belongs. This is a guardrail, not a secret scanner.
	rawKeyPrefixes = []string{"sk-", "xai-", "eyJ", "ghp_", "github_pat_", "AKIA", "AIza"}
)

// Connection is one operator-managed provider connection. It never carries a
// plaintext credential: CredentialRef is an opaque reference and Secret is a
// sealed triple.
type Connection struct {
	ID              string
	Provider        string
	AuthType        string
	DisplayName     string
	AccountIdentity string
	Priority        int
	Enabled         bool
	NodeID          string
	CredentialRef   string
	Secret          SealedSecret
	Metadata        string
	Models          []ConnectionModel
	CreatedAt       string
	UpdatedAt       string
}

// ConnectionModel binds one model to a connection.
type ConnectionModel struct {
	Model         string
	UpstreamModel string
	Enabled       bool
}

// ProviderNode is a custom upstream definition.
type ProviderNode struct {
	ID        string
	Kind      string
	Name      string
	BaseURL   string
	Metadata  string
	CreatedAt string
	UpdatedAt string
}

// Alias maps a published name to a canonical model.
type Alias struct {
	Name        string
	TargetModel string
	Protocol    string
	Enabled     bool
	CreatedAt   string
	UpdatedAt   string
}

// Combo is an ordered fallback list over canonical models.
type Combo struct {
	Name      string
	Targets   []string
	CreatedAt string
	UpdatedAt string
}

// Setting is one secret-free JSON configuration value.
type Setting struct {
	Key       string
	Value     string
	UpdatedAt string
}

// Repos groups the typed repositories. It holds no state.
type Repos struct{}

// Repos returns the repository set for this store.
func (s *Store) Repos() Repos { return Repos{} }

func timestamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func validateIdentifier(kind, value string) error {
	if value == "" {
		return fmt.Errorf("%w: empty %s", ErrInvalid, kind)
	}
	if len(value) > maxIdentifierLen {
		return fmt.Errorf("%w: %s longer than %d bytes", ErrInvalid, kind, maxIdentifierLen)
	}
	if !identifierPattern.MatchString(value) {
		return fmt.Errorf("%w: %s has unsupported characters", ErrInvalid, kind)
	}
	return nil
}

func validateText(kind, value string, max int) error {
	if len(value) > max {
		return fmt.Errorf("%w: %s longer than %d bytes", ErrInvalid, kind, max)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: %s contains a control character", ErrInvalid, kind)
		}
	}
	return nil
}

func validateMetadata(kind, raw string) error {
	if raw == "" {
		return fmt.Errorf("%w: empty %s", ErrInvalid, kind)
	}
	if len(raw) > maxMetadataBytes {
		return fmt.Errorf("%w: %s larger than %d bytes", ErrInvalid, kind, maxMetadataBytes)
	}
	if err := ValidateSecretFreeJSON([]byte(raw)); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrInvalid, kind, err)
	}
	return nil
}

// ValidateCredentialRef reports whether ref is an acceptable opaque credential
// reference. Read paths that echo a stored reference can use it to redact a
// row that reached the database outside the repositories.
func ValidateCredentialRef(ref string) error { return validateCredentialRef(ref) }

func validateCredentialRef(ref string) error {
	if len(ref) > maxCredentialRefLen {
		return fmt.Errorf("%w: credential reference longer than %d bytes", ErrInvalid, maxCredentialRefLen)
	}
	if strings.ContainsAny(ref, " \t\r\n") {
		return fmt.Errorf("%w: credential reference contains whitespace", ErrInvalid)
	}
	if !identifierPattern.MatchString(ref) {
		return fmt.Errorf("%w: credential reference has unsupported characters", ErrInvalid)
	}
	for _, prefix := range rawKeyPrefixes {
		if strings.HasPrefix(ref, prefix) {
			return fmt.Errorf("%w: credential reference looks like a literal key", ErrInvalid)
		}
	}
	return nil
}

// Validate checks one connection without touching the database.
func (c Connection) Validate() error {
	if err := validateIdentifier("connection id", c.ID); err != nil {
		return err
	}
	if err := validateIdentifier("connection provider", c.Provider); err != nil {
		return err
	}
	switch c.AuthType {
	case authTypeNone, authTypeAPIKey, authTypeOAuth:
	default:
		return fmt.Errorf("%w: connection auth type %q", ErrInvalid, c.AuthType)
	}
	if err := validateText("connection display name", c.DisplayName, maxTextLen); err != nil {
		return err
	}
	if err := validateText("connection account identity", c.AccountIdentity, maxTextLen); err != nil {
		return err
	}
	if c.Priority < 0 {
		return fmt.Errorf("%w: negative connection priority", ErrInvalid)
	}
	if c.NodeID != "" {
		if err := validateIdentifier("connection node id", c.NodeID); err != nil {
			return err
		}
	}
	if c.CredentialRef != "" {
		if err := validateCredentialRef(c.CredentialRef); err != nil {
			return err
		}
	}
	hasSecret := c.Secret.Alg != "" || c.Secret.KeyID != "" || c.Secret.Ciphertext != nil
	if hasSecret {
		if err := c.Secret.Valid(); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	}
	if c.AuthType != authTypeNone && c.CredentialRef == "" && !hasSecret {
		return fmt.Errorf("%w: %s connection needs a credential reference or sealed secret", ErrInvalid, c.AuthType)
	}
	if err := validateMetadata("connection metadata", c.Metadata); err != nil {
		return err
	}
	if len(c.Models) > maxModelsPerConnection {
		return fmt.Errorf("%w: more than %d connection models", ErrInvalid, maxModelsPerConnection)
	}
	seen := make(map[string]bool, len(c.Models))
	for _, m := range c.Models {
		if err := validateIdentifier("connection model", m.Model); err != nil {
			return err
		}
		if err := validateText("connection upstream model", m.UpstreamModel, maxTextLen); err != nil {
			return err
		}
		if seen[m.Model] {
			return fmt.Errorf("%w: duplicate connection model %q", ErrInvalid, m.Model)
		}
		seen[m.Model] = true
	}
	return nil
}

// Equal compares the semantic content of two connections, ignoring timestamps.
func (c Connection) Equal(o Connection) bool {
	if c.ID != o.ID || c.Provider != o.Provider || c.AuthType != o.AuthType ||
		c.DisplayName != o.DisplayName || c.AccountIdentity != o.AccountIdentity ||
		c.Priority != o.Priority || c.Enabled != o.Enabled || c.NodeID != o.NodeID ||
		c.CredentialRef != o.CredentialRef || c.Metadata != o.Metadata {
		return false
	}
	if !c.Secret.Equal(o.Secret) {
		return false
	}
	if len(c.Models) != len(o.Models) {
		return false
	}
	for i := range c.Models {
		if c.Models[i] != o.Models[i] {
			return false
		}
	}
	return true
}

// Equal compares two sealed secrets.
func (s SealedSecret) Equal(o SealedSecret) bool {
	return s.Alg == o.Alg && s.KeyID == o.KeyID && bytes.Equal(s.Ciphertext, o.Ciphertext)
}

// Validate checks one provider node.
func (n ProviderNode) Validate() error {
	if err := validateIdentifier("provider node id", n.ID); err != nil {
		return err
	}
	if err := validateIdentifier("provider node kind", n.Kind); err != nil {
		return err
	}
	if err := validateText("provider node name", n.Name, maxTextLen); err != nil {
		return err
	}
	if n.BaseURL != "" {
		parsed, err := url.Parse(n.BaseURL)
		if err != nil {
			return fmt.Errorf("%w: provider node base url: %v", ErrInvalid, err)
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return fmt.Errorf("%w: provider node base url scheme %q", ErrInvalid, parsed.Scheme)
		}
		if parsed.Host == "" {
			return fmt.Errorf("%w: provider node base url has no host", ErrInvalid)
		}
		if parsed.User != nil {
			return fmt.Errorf("%w: provider node base url carries credentials", ErrInvalid)
		}
	}
	return validateMetadata("provider node metadata", n.Metadata)
}

// Equal compares two provider nodes, ignoring timestamps.
func (n ProviderNode) Equal(o ProviderNode) bool {
	return n.ID == o.ID && n.Kind == o.Kind && n.Name == o.Name && n.BaseURL == o.BaseURL && n.Metadata == o.Metadata
}

// Validate checks one alias.
func (a Alias) Validate() error {
	if err := validateIdentifier("alias name", a.Name); err != nil {
		return err
	}
	if err := validateIdentifier("alias target model", a.TargetModel); err != nil {
		return err
	}
	if a.Protocol != aliasProtocolAny && a.Protocol != aliasProtocolChat {
		return fmt.Errorf("%w: alias protocol %q", ErrInvalid, a.Protocol)
	}
	return nil
}

// Equal compares two aliases, ignoring timestamps.
func (a Alias) Equal(o Alias) bool {
	return a.Name == o.Name && a.TargetModel == o.TargetModel && a.Protocol == o.Protocol && a.Enabled == o.Enabled
}

// Validate checks one combo.
func (c Combo) Validate() error {
	if err := validateIdentifier("combo name", c.Name); err != nil {
		return err
	}
	if len(c.Targets) == 0 {
		return fmt.Errorf("%w: combo without targets", ErrInvalid)
	}
	if len(c.Targets) > maxComboTargets {
		return fmt.Errorf("%w: more than %d combo targets", ErrInvalid, maxComboTargets)
	}
	seen := make(map[string]bool, len(c.Targets))
	for _, target := range c.Targets {
		if err := validateIdentifier("combo target", target); err != nil {
			return err
		}
		if seen[target] {
			return fmt.Errorf("%w: duplicate combo target %q", ErrInvalid, target)
		}
		seen[target] = true
	}
	return nil
}

// Equal compares two combos, ignoring timestamps.
func (c Combo) Equal(o Combo) bool {
	if c.Name != o.Name || len(c.Targets) != len(o.Targets) {
		return false
	}
	for i := range c.Targets {
		if c.Targets[i] != o.Targets[i] {
			return false
		}
	}
	return true
}

// Validate checks one setting.
func (s Setting) Validate() error {
	if err := validateIdentifier("setting key", s.Key); err != nil {
		return err
	}
	if s.Value == "" {
		return fmt.Errorf("%w: empty setting value", ErrInvalid)
	}
	if len(s.Value) > maxMetadataBytes {
		return fmt.Errorf("%w: setting value larger than %d bytes", ErrInvalid, maxMetadataBytes)
	}
	if !jsonValid(s.Value) {
		return fmt.Errorf("%w: setting value is not JSON", ErrInvalid)
	}
	return nil
}

// Equal compares two settings, ignoring timestamps.
func (s Setting) Equal(o Setting) bool { return s.Key == o.Key && s.Value == o.Value }

func jsonUnmarshalStrict(raw string, v any) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing JSON content")
	}
	return nil
}

func jsonValid(raw string) bool {
	var v any
	return jsonUnmarshalStrict(raw, &v) == nil
}

func uniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func wrapInsert(kind, id string, err error) error {
	if uniqueViolation(err) {
		return fmt.Errorf("%w: %s %s", ErrExists, kind, id)
	}
	return fmt.Errorf("store: insert %s %s: %w", kind, id, err)
}

func wrapUpdate(kind, id string, res sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("store: update %s %s: %w", kind, id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update %s %s: %w", kind, id, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s %s", ErrNotFound, kind, id)
	}
	return nil
}

func wrapDelete(kind, id string, res sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("store: delete %s %s: %w", kind, id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete %s %s: %w", kind, id, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s %s", ErrNotFound, kind, id)
	}
	return nil
}

// GetConnection reads one connection with its models.
func (Repos) GetConnection(ctx context.Context, q Queryer, id string) (Connection, error) {
	var (
		c         Connection
		nodeID    sql.NullString
		cipher    []byte
		alg       string
		keyID     string
		enabled   int
		createdAt string
		updatedAt string
	)
	err := q.QueryRowContext(ctx,
		`SELECT id, provider, auth_type, display_name, account_identity, priority, enabled, node_id,
		 credential_ref, secret_alg, secret_key_id, secret_ciphertext, metadata, created_at, updated_at
		 FROM connections WHERE id = ?`, id).
		Scan(&c.ID, &c.Provider, &c.AuthType, &c.DisplayName, &c.AccountIdentity, &c.Priority, &enabled,
			&nodeID, &c.CredentialRef, &alg, &keyID, &cipher, &c.Metadata, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Connection{}, fmt.Errorf("%w: connection %s", ErrNotFound, id)
	}
	if err != nil {
		return Connection{}, fmt.Errorf("store: read connection %s: %w", id, err)
	}
	c.Enabled = enabled != 0
	c.NodeID = nodeID.String
	c.Secret = SealedSecret{Alg: alg, KeyID: keyID, Ciphertext: cipher}
	c.CreatedAt, c.UpdatedAt = createdAt, updatedAt
	models, err := listConnectionModels(ctx, q, id)
	if err != nil {
		return Connection{}, err
	}
	c.Models = models
	return c, nil
}

func listConnectionModels(ctx context.Context, q Queryer, connectionID string) ([]ConnectionModel, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT model, upstream_model, enabled FROM connection_models WHERE connection_id = ? ORDER BY model`, connectionID)
	if err != nil {
		return nil, fmt.Errorf("store: read connection models %s: %w", connectionID, err)
	}
	defer rows.Close()
	var out []ConnectionModel
	for rows.Next() {
		var (
			m       ConnectionModel
			enabled int
		)
		if err := rows.Scan(&m.Model, &m.UpstreamModel, &enabled); err != nil {
			return nil, fmt.Errorf("store: scan connection model: %w", err)
		}
		m.Enabled = enabled != 0
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read connection models %s: %w", connectionID, err)
	}
	return out, nil
}

// ListConnections returns every connection ordered by ID.
func (Repos) ListConnections(ctx context.Context, q Queryer) ([]Connection, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM connections ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: list connections: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan connection id: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list connections: %w", err)
	}
	out := make([]Connection, 0, len(ids))
	for _, id := range ids {
		c, err := Repos{}.GetConnection(ctx, q, id)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func replaceConnectionModels(ctx context.Context, tx *sql.Tx, connectionID string, models []ConnectionModel) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM connection_models WHERE connection_id = ?`, connectionID); err != nil {
		return fmt.Errorf("store: clear connection models %s: %w", connectionID, err)
	}
	for _, m := range models {
		enabled := 0
		if m.Enabled {
			enabled = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO connection_models (connection_id, model, upstream_model, enabled) VALUES (?, ?, ?, ?)`,
			connectionID, m.Model, m.UpstreamModel, enabled); err != nil {
			return fmt.Errorf("store: insert connection model %s/%s: %w", connectionID, m.Model, err)
		}
	}
	return nil
}

// CreateConnection inserts a validated connection and its models.
func (Repos) CreateConnection(ctx context.Context, tx *sql.Tx, c Connection) error {
	if err := c.Validate(); err != nil {
		return err
	}
	ts := timestamp()
	enabled := 0
	if c.Enabled {
		enabled = 1
	}
	var nodeID any
	if c.NodeID != "" {
		nodeID = c.NodeID
	}
	var cipher any
	if c.Secret.Ciphertext != nil {
		cipher = c.Secret.Ciphertext
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO connections (id, provider, auth_type, display_name, account_identity, priority, enabled,
		 node_id, credential_ref, secret_alg, secret_key_id, secret_ciphertext, metadata, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Provider, c.AuthType, c.DisplayName, c.AccountIdentity, c.Priority, enabled,
		nodeID, c.CredentialRef, c.Secret.Alg, c.Secret.KeyID, cipher, c.Metadata, ts, ts)
	if err != nil {
		return wrapInsert("connection", c.ID, err)
	}
	return replaceConnectionModels(ctx, tx, c.ID, c.Models)
}

// UpdateConnection replaces a validated connection and its models.
func (Repos) UpdateConnection(ctx context.Context, tx *sql.Tx, c Connection) error {
	if err := c.Validate(); err != nil {
		return err
	}
	enabled := 0
	if c.Enabled {
		enabled = 1
	}
	var nodeID any
	if c.NodeID != "" {
		nodeID = c.NodeID
	}
	var cipher any
	if c.Secret.Ciphertext != nil {
		cipher = c.Secret.Ciphertext
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE connections SET provider = ?, auth_type = ?, display_name = ?, account_identity = ?, priority = ?,
		 enabled = ?, node_id = ?, credential_ref = ?, secret_alg = ?, secret_key_id = ?, secret_ciphertext = ?,
		 metadata = ?, updated_at = ? WHERE id = ?`,
		c.Provider, c.AuthType, c.DisplayName, c.AccountIdentity, c.Priority, enabled,
		nodeID, c.CredentialRef, c.Secret.Alg, c.Secret.KeyID, cipher, c.Metadata, timestamp(), c.ID)
	if err := wrapUpdate("connection", c.ID, res, err); err != nil {
		return err
	}
	return replaceConnectionModels(ctx, tx, c.ID, c.Models)
}

// DeleteConnection removes a connection and, by cascade, its models.
func (Repos) DeleteConnection(ctx context.Context, tx *sql.Tx, id string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM connections WHERE id = ?`, id)
	return wrapDelete("connection", id, res, err)
}

// GetProviderNode reads one provider node.
func (Repos) GetProviderNode(ctx context.Context, q Queryer, id string) (ProviderNode, error) {
	var n ProviderNode
	err := q.QueryRowContext(ctx,
		`SELECT id, kind, name, base_url, metadata, created_at, updated_at FROM provider_nodes WHERE id = ?`, id).
		Scan(&n.ID, &n.Kind, &n.Name, &n.BaseURL, &n.Metadata, &n.CreatedAt, &n.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ProviderNode{}, fmt.Errorf("%w: provider node %s", ErrNotFound, id)
	}
	if err != nil {
		return ProviderNode{}, fmt.Errorf("store: read provider node %s: %w", id, err)
	}
	return n, nil
}

// ListProviderNodes returns every provider node ordered by ID.
func (Repos) ListProviderNodes(ctx context.Context, q Queryer) ([]ProviderNode, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, kind, name, base_url, metadata, created_at, updated_at FROM provider_nodes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: list provider nodes: %w", err)
	}
	defer rows.Close()
	var out []ProviderNode
	for rows.Next() {
		var n ProviderNode
		if err := rows.Scan(&n.ID, &n.Kind, &n.Name, &n.BaseURL, &n.Metadata, &n.CreatedAt, &n.UpdatedAt); err != nil {
			return nil, fmt.Errorf("store: scan provider node: %w", err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list provider nodes: %w", err)
	}
	return out, nil
}

// CreateProviderNode inserts a validated provider node.
func (Repos) CreateProviderNode(ctx context.Context, tx *sql.Tx, n ProviderNode) error {
	if err := n.Validate(); err != nil {
		return err
	}
	ts := timestamp()
	_, err := tx.ExecContext(ctx,
		`INSERT INTO provider_nodes (id, kind, name, base_url, metadata, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		n.ID, n.Kind, n.Name, n.BaseURL, n.Metadata, ts, ts)
	if err != nil {
		return wrapInsert("provider node", n.ID, err)
	}
	return nil
}

// UpdateProviderNode replaces a validated provider node.
func (Repos) UpdateProviderNode(ctx context.Context, tx *sql.Tx, n ProviderNode) error {
	if err := n.Validate(); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE provider_nodes SET kind = ?, name = ?, base_url = ?, metadata = ?, updated_at = ? WHERE id = ?`,
		n.Kind, n.Name, n.BaseURL, n.Metadata, timestamp(), n.ID)
	return wrapUpdate("provider node", n.ID, res, err)
}

// DeleteProviderNode removes a provider node.
func (Repos) DeleteProviderNode(ctx context.Context, tx *sql.Tx, id string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM provider_nodes WHERE id = ?`, id)
	return wrapDelete("provider node", id, res, err)
}

// GetAlias reads one alias.
func (Repos) GetAlias(ctx context.Context, q Queryer, name string) (Alias, error) {
	var (
		a       Alias
		enabled int
	)
	err := q.QueryRowContext(ctx,
		`SELECT name, target_model, protocol, enabled, created_at, updated_at FROM aliases WHERE name = ?`, name).
		Scan(&a.Name, &a.TargetModel, &a.Protocol, &enabled, &a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Alias{}, fmt.Errorf("%w: alias %s", ErrNotFound, name)
	}
	if err != nil {
		return Alias{}, fmt.Errorf("store: read alias %s: %w", name, err)
	}
	a.Enabled = enabled != 0
	return a, nil
}

// ListAliases returns every alias ordered by name.
func (Repos) ListAliases(ctx context.Context, q Queryer) ([]Alias, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT name, target_model, protocol, enabled, created_at, updated_at FROM aliases ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("store: list aliases: %w", err)
	}
	defer rows.Close()
	var out []Alias
	for rows.Next() {
		var (
			a       Alias
			enabled int
		)
		if err := rows.Scan(&a.Name, &a.TargetModel, &a.Protocol, &enabled, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, fmt.Errorf("store: scan alias: %w", err)
		}
		a.Enabled = enabled != 0
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list aliases: %w", err)
	}
	return out, nil
}

// CreateAlias inserts a validated alias.
func (Repos) CreateAlias(ctx context.Context, tx *sql.Tx, a Alias) error {
	if err := a.Validate(); err != nil {
		return err
	}
	ts := timestamp()
	enabled := 0
	if a.Enabled {
		enabled = 1
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO aliases (name, target_model, protocol, enabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		a.Name, a.TargetModel, a.Protocol, enabled, ts, ts)
	if err != nil {
		return wrapInsert("alias", a.Name, err)
	}
	return nil
}

// UpdateAlias replaces a validated alias.
func (Repos) UpdateAlias(ctx context.Context, tx *sql.Tx, a Alias) error {
	if err := a.Validate(); err != nil {
		return err
	}
	enabled := 0
	if a.Enabled {
		enabled = 1
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE aliases SET target_model = ?, protocol = ?, enabled = ?, updated_at = ? WHERE name = ?`,
		a.TargetModel, a.Protocol, enabled, timestamp(), a.Name)
	return wrapUpdate("alias", a.Name, res, err)
}

// DeleteAlias removes an alias.
func (Repos) DeleteAlias(ctx context.Context, tx *sql.Tx, name string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM aliases WHERE name = ?`, name)
	return wrapDelete("alias", name, res, err)
}

// GetCombo reads one combo with its ordered targets.
func (Repos) GetCombo(ctx context.Context, q Queryer, name string) (Combo, error) {
	var c Combo
	err := q.QueryRowContext(ctx, `SELECT name, created_at, updated_at FROM combos WHERE name = ?`, name).
		Scan(&c.Name, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Combo{}, fmt.Errorf("%w: combo %s", ErrNotFound, name)
	}
	if err != nil {
		return Combo{}, fmt.Errorf("store: read combo %s: %w", name, err)
	}
	targets, err := listComboTargets(ctx, q, name)
	if err != nil {
		return Combo{}, err
	}
	c.Targets = targets
	return c, nil
}

func listComboTargets(ctx context.Context, q Queryer, name string) ([]string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT model FROM combo_targets WHERE combo_name = ? ORDER BY position`, name)
	if err != nil {
		return nil, fmt.Errorf("store: read combo targets %s: %w", name, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var model string
		if err := rows.Scan(&model); err != nil {
			return nil, fmt.Errorf("store: scan combo target: %w", err)
		}
		out = append(out, model)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read combo targets %s: %w", name, err)
	}
	return out, nil
}

// ListCombos returns every combo ordered by name.
func (Repos) ListCombos(ctx context.Context, q Queryer) ([]Combo, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM combos ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("store: list combos: %w", err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan combo name: %w", err)
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list combos: %w", err)
	}
	out := make([]Combo, 0, len(names))
	for _, name := range names {
		c, err := Repos{}.GetCombo(ctx, q, name)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func replaceComboTargets(ctx context.Context, tx *sql.Tx, name string, targets []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM combo_targets WHERE combo_name = ?`, name); err != nil {
		return fmt.Errorf("store: clear combo targets %s: %w", name, err)
	}
	for i, target := range targets {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO combo_targets (combo_name, position, model) VALUES (?, ?, ?)`,
			name, i, target); err != nil {
			return fmt.Errorf("store: insert combo target %s/%d: %w", name, i, err)
		}
	}
	return nil
}

// CreateCombo inserts a validated combo and its ordered targets.
func (Repos) CreateCombo(ctx context.Context, tx *sql.Tx, c Combo) error {
	if err := c.Validate(); err != nil {
		return err
	}
	ts := timestamp()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO combos (name, created_at, updated_at) VALUES (?, ?, ?)`, c.Name, ts, ts); err != nil {
		return wrapInsert("combo", c.Name, err)
	}
	return replaceComboTargets(ctx, tx, c.Name, c.Targets)
}

// UpdateCombo replaces a validated combo and its ordered targets.
func (Repos) UpdateCombo(ctx context.Context, tx *sql.Tx, c Combo) error {
	if err := c.Validate(); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE combos SET updated_at = ? WHERE name = ?`, timestamp(), c.Name)
	if err := wrapUpdate("combo", c.Name, res, err); err != nil {
		return err
	}
	return replaceComboTargets(ctx, tx, c.Name, c.Targets)
}

// DeleteCombo removes a combo and, by cascade, its targets.
func (Repos) DeleteCombo(ctx context.Context, tx *sql.Tx, name string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM combos WHERE name = ?`, name)
	return wrapDelete("combo", name, res, err)
}

// GetSetting reads one setting.
func (Repos) GetSetting(ctx context.Context, q Queryer, key string) (Setting, error) {
	var s Setting
	err := q.QueryRowContext(ctx, `SELECT key, value, updated_at FROM settings WHERE key = ?`, key).
		Scan(&s.Key, &s.Value, &s.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Setting{}, fmt.Errorf("%w: setting %s", ErrNotFound, key)
	}
	if err != nil {
		return Setting{}, fmt.Errorf("store: read setting %s: %w", key, err)
	}
	return s, nil
}

// ListSettings returns every setting ordered by key.
func (Repos) ListSettings(ctx context.Context, q Queryer) ([]Setting, error) {
	rows, err := q.QueryContext(ctx, `SELECT key, value, updated_at FROM settings ORDER BY key`)
	if err != nil {
		return nil, fmt.Errorf("store: list settings: %w", err)
	}
	defer rows.Close()
	var out []Setting
	for rows.Next() {
		var s Setting
		if err := rows.Scan(&s.Key, &s.Value, &s.UpdatedAt); err != nil {
			return nil, fmt.Errorf("store: scan setting: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list settings: %w", err)
	}
	return out, nil
}

// CreateSetting inserts a validated setting.
func (Repos) CreateSetting(ctx context.Context, tx *sql.Tx, s Setting) error {
	if err := s.Validate(); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)`, s.Key, s.Value, timestamp())
	if err != nil {
		return wrapInsert("setting", s.Key, err)
	}
	return nil
}

// UpdateSetting replaces a validated setting.
func (Repos) UpdateSetting(ctx context.Context, tx *sql.Tx, s Setting) error {
	if err := s.Validate(); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE settings SET value = ?, updated_at = ? WHERE key = ?`, s.Value, timestamp(), s.Key)
	return wrapUpdate("setting", s.Key, res, err)
}

// DeleteSetting removes a setting.
func (Repos) DeleteSetting(ctx context.Context, tx *sql.Tx, key string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key)
	return wrapDelete("setting", key, res, err)
}
