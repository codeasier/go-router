// Package import9r imports a 9router SQLite snapshot into go-router's store.
//
// The import is read-only on the source, create-only on the target and
// idempotent: an existing record is never overwritten, a differing record is
// reported as a conflict, and re-running the same snapshot changes nothing.
// Credential material in the snapshot is never copied; connections receive an
// opaque credential reference instead.
package import9r

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/codeasier/go-router/internal/store"
)

const maxDetails = 100

var (
	// ErrOptions means the options are unusable.
	ErrOptions = errors.New("import9r: invalid options")
	// ErrProtectedData means the source lives in a protected data directory
	// and explicit approval was not given.
	ErrProtectedData = errors.New("import9r: source is inside a protected data directory")
	// ErrSourceChanged means the source digest moved during the import.
	ErrSourceChanged = errors.New("import9r: source changed during import")
)

// Options configures Import.
type Options struct {
	// SourcePath is the 9router snapshot to read.
	SourcePath string
	// Target is a migrated go-router store.
	Target *store.Store
	// DryRun classifies everything and writes nothing.
	DryRun bool
	// Immutable opens the source with immutable=1. Use it only for a frozen
	// copy that no other process writes.
	Immutable bool
	// AllowProtected permits reading a source inside a protected data
	// directory, such as the production 9router DATA_DIR. It never permits a
	// write: the source is always opened read-only.
	AllowProtected bool
	// ProtectedDataDirs adds directories that require AllowProtected. The
	// DATA_DIR environment variable and ~/.9router/db are always protected.
	ProtectedDataDirs []string
	// LegacyProviderIDs adds provider ID mappings on top of the defaults.
	LegacyProviderIDs map[string]string
	// VerifySourceUnchanged hashes the source before and after the import and
	// fails with ErrSourceChanged if it moved.
	VerifySourceUnchanged bool
	// BusyTimeout bounds lock waits on the source.
	BusyTimeout time.Duration
}

// TableStatus reports one source table.
type TableStatus struct {
	Name       string
	Present    bool
	Compatible bool
	Rows       int
	Reason     string
}

// Detail is one bounded report entry. It never contains a source value.
type Detail struct {
	Kind   string
	ID     string
	Reason string
}

// EntityReport counts one entity kind.
type EntityReport struct {
	Read             int
	Created          int
	Unchanged        int
	Conflicts        int
	Skipped          int
	Malformed        int
	DuplicateIDs     int
	Details          []Detail
	DetailsTruncated bool
}

func (r *EntityReport) note(kind, id, reason string) {
	if len(r.Details) >= maxDetails {
		r.DetailsTruncated = true
		return
	}
	r.Details = append(r.Details, Detail{Kind: kind, ID: id, Reason: reason})
}

// LegacyMapping records one applied provider ID mapping.
type LegacyMapping struct {
	From    string
	To      string
	Applied int
}

// NotImported explains a source object that was deliberately not imported.
type NotImported struct {
	Source string
	Reason string
}

// Summary is the full import report.
type Summary struct {
	SourcePath                string
	SourceSchemaVersion       string
	SourceAppVersion          string
	DryRun                    bool
	Applied                   bool
	RolledBack                bool
	SourceDigestBefore        string
	SourceDigestAfter         string
	Tables                    []TableStatus
	ProviderNodes             EntityReport
	Connections               EntityReport
	Combos                    EntityReport
	Aliases                   EntityReport
	Settings                  EntityReport
	LegacyProviderMappings    []LegacyMapping
	DroppedFields             int
	SecretShapedFieldsDropped int
	UnresolvedNodeLinks       int
	UnverifiedTargets         int
	NotImported               []NotImported
	Notes                     []string
}

type importer struct {
	opts     Options
	src      *sql.DB
	repos    store.Repos
	legacy   map[string]string
	mappings map[string]*LegacyMapping
	summary  *Summary
	nodeIDs  map[string]bool
}

func (imp *importer) note(source, reason string) {
	imp.summary.NotImported = append(imp.summary.NotImported, NotImported{Source: source, Reason: reason})
}

func (imp *importer) mapProvider(provider string) string {
	if to, ok := imp.legacy[provider]; ok {
		mapping := imp.mappings[provider]
		if mapping == nil {
			mapping = &LegacyMapping{From: provider, To: to}
			imp.mappings[provider] = mapping
		}
		mapping.Applied++
		return to
	}
	return provider
}

func tablePresent(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var found string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("import9r: inspect table %s: %w", name, err)
	}
	return true, nil
}

func tableColumns(ctx context.Context, db *sql.DB, name string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+name+")")
	if err != nil {
		return nil, fmt.Errorf("import9r: inspect columns of %s: %w", name, err)
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var (
			cid        int
			columnName string
			columnType string
			notNull    int
			defaultVal sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &columnName, &columnType, &notNull, &defaultVal, &primaryKey); err != nil {
			return nil, fmt.Errorf("import9r: scan column of %s: %w", name, err)
		}
		columns[columnName] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("import9r: inspect columns of %s: %w", name, err)
	}
	return columns, nil
}

// requireTable reports a table status and whether the caller should read it.
func (imp *importer) requireTable(ctx context.Context, name string, required, optional []string) (map[string]bool, bool, error) {
	status := TableStatus{Name: name}
	present, err := tablePresent(ctx, imp.src, name)
	if err != nil {
		return nil, false, err
	}
	status.Present = present
	if !present {
		status.Reason = "table not present in snapshot"
		imp.summary.Tables = append(imp.summary.Tables, status)
		return nil, false, nil
	}
	columns, err := tableColumns(ctx, imp.src, name)
	if err != nil {
		return nil, false, err
	}
	var missing []string
	for _, column := range required {
		if !columns[column] {
			missing = append(missing, column)
		}
	}
	if len(missing) > 0 {
		status.Reason = "missing columns: " + strings.Join(missing, ", ")
		imp.summary.Tables = append(imp.summary.Tables, status)
		return columns, false, nil
	}
	status.Compatible = true
	imp.summary.Tables = append(imp.summary.Tables, status)
	return columns, true, nil
}

func (imp *importer) setRows(name string, rows int) {
	for i := range imp.summary.Tables {
		if imp.summary.Tables[i].Name == name {
			imp.summary.Tables[i].Rows = rows
			return
		}
	}
}

// Import reads the snapshot and applies create-only changes to the target.
func Import(ctx context.Context, opts Options) (Summary, error) {
	if opts.SourcePath == "" {
		return Summary{}, fmt.Errorf("%w: source path is required", ErrOptions)
	}
	if opts.Target == nil {
		return Summary{}, fmt.Errorf("%w: target store is required", ErrOptions)
	}
	abs, err := filepath.Abs(opts.SourcePath)
	if err != nil {
		return Summary{}, fmt.Errorf("%w: resolve source: %v", ErrOptions, err)
	}
	if insideProtected(abs, protectedDataDirs(opts.ProtectedDataDirs)) && !opts.AllowProtected {
		return Summary{}, fmt.Errorf("%w: %s", ErrProtectedData, abs)
	}
	version, err := opts.Target.Version(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("import9r: read target version: %w", err)
	}
	if version != store.HeadVersion() {
		return Summary{}, fmt.Errorf("%w: target schema version %d, want %d", ErrOptions, version, store.HeadVersion())
	}

	summary := Summary{SourcePath: abs, DryRun: opts.DryRun}
	summary.Notes = []string{
		"connections carry credential references only; no 9router credential material was copied",
		"combo and alias targets are 9router paths and are not verified against go-router model names",
		"settings keys are 9router-specific; go-router has no settings contract yet",
	}
	if opts.VerifySourceUnchanged {
		digest, err := fileDigest(abs)
		if err != nil {
			return summary, fmt.Errorf("import9r: hash source: %w", err)
		}
		summary.SourceDigestBefore = digest
	}

	src, err := store.OpenForeign(ctx, store.ForeignOptions{
		Path:        abs,
		Immutable:   opts.Immutable,
		BusyTimeout: opts.BusyTimeout,
	})
	if err != nil {
		return summary, err
	}
	defer src.Close()

	imp := &importer{
		opts:     opts,
		src:      src,
		repos:    opts.Target.Repos(),
		legacy:   legacyProviderMap(opts.LegacyProviderIDs),
		mappings: map[string]*LegacyMapping{},
		summary:  &summary,
		nodeIDs:  map[string]bool{},
	}

	run := func(q store.Queryer, tx *sql.Tx) error {
		if err := imp.readMeta(ctx); err != nil {
			return err
		}
		if err := imp.importProviderNodes(ctx, q, tx); err != nil {
			return err
		}
		if err := imp.importConnections(ctx, q, tx); err != nil {
			return err
		}
		if err := imp.importCombos(ctx, q, tx); err != nil {
			return err
		}
		if err := imp.importAliases(ctx, q, tx); err != nil {
			return err
		}
		if err := imp.importSettings(ctx, q, tx); err != nil {
			return err
		}
		return imp.reportOutOfScope(ctx)
	}

	if opts.DryRun {
		if err := run(opts.Target.Reader(), nil); err != nil {
			return summary, err
		}
	} else {
		if err := opts.Target.Write(ctx, func(tx *sql.Tx) error { return run(tx, tx) }); err != nil {
			summary.RolledBack = true
			return summary, err
		}
		summary.Applied = true
	}

	for _, key := range sortedKeys(imp.mappings) {
		summary.LegacyProviderMappings = append(summary.LegacyProviderMappings, *imp.mappings[key])
	}

	if opts.VerifySourceUnchanged {
		digest, err := fileDigest(abs)
		if err != nil {
			return summary, fmt.Errorf("import9r: hash source: %w", err)
		}
		summary.SourceDigestAfter = digest
		if digest != summary.SourceDigestBefore {
			return summary, fmt.Errorf("%w: %s", ErrSourceChanged, abs)
		}
	}
	return summary, nil
}

func (imp *importer) readMeta(ctx context.Context) error {
	status := TableStatus{Name: tableMeta}
	present, err := tablePresent(ctx, imp.src, tableMeta)
	if err != nil {
		return err
	}
	status.Present = present
	if !present {
		status.Reason = "table not present in snapshot"
		imp.summary.Tables = append(imp.summary.Tables, status)
		imp.note(tableMeta, "snapshot metadata table not present")
		return nil
	}
	rows, err := imp.src.QueryContext(ctx, `SELECT key, value FROM _meta`)
	if err != nil {
		return fmt.Errorf("import9r: read _meta: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		status.Rows++
		var key string
		var value sql.NullString
		if err := rows.Scan(&key, &value); err != nil {
			return fmt.Errorf("import9r: scan _meta: %w", err)
		}
		switch key {
		case "schemaVersion":
			imp.summary.SourceSchemaVersion = value.String
		case "appVersion":
			imp.summary.SourceAppVersion = value.String
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("import9r: read _meta: %w", err)
	}
	status.Compatible = true
	imp.summary.Tables = append(imp.summary.Tables, status)
	return nil
}

func (imp *importer) importProviderNodes(ctx context.Context, q store.Queryer, tx *sql.Tx) error {
	_, ok, err := imp.requireTable(ctx, tableProviderNodes, []string{"id", "type", "name", "data"}, nil)
	if err != nil || !ok {
		return err
	}
	rows, err := imp.src.QueryContext(ctx, `SELECT id, type, name, data FROM providerNodes`)
	if err != nil {
		return fmt.Errorf("import9r: read providerNodes: %w", err)
	}
	defer rows.Close()

	report := &imp.summary.ProviderNodes
	seen := map[string]bool{}
	count := 0
	for rows.Next() {
		count++
		report.Read++
		var id, kind, name, data sql.NullString
		if err := rows.Scan(&id, &kind, &name, &data); err != nil {
			return fmt.Errorf("import9r: scan providerNodes: %w", err)
		}
		if !id.Valid || !kind.Valid || !data.Valid {
			report.Malformed++
			report.note("provider_node", id.String, "null id, type or data")
			continue
		}
		if seen[id.String] {
			report.DuplicateIDs++
			report.note("provider_node", id.String, "duplicate id in snapshot")
			continue
		}
		seen[id.String] = true

		node := store.ProviderNode{ID: id.String, Kind: kind.String, Name: name.String, Metadata: "{}"}
		doc, decoded := decodeObject(data.String)
		if !decoded {
			report.Malformed++
			report.note("provider_node", node.ID, "data is not a JSON object")
			continue
		}
		if raw, present := doc["baseUrl"]; present {
			text, ok := decodeString(raw)
			if !ok {
				report.Malformed++
				report.note("provider_node", node.ID, "baseUrl is not a string")
				continue
			}
			node.BaseURL = text
		}
		metadata, err := marshalMetadata(metadataDocument(doc, nodeMetadataKeys))
		if err != nil {
			report.Malformed++
			report.note("provider_node", node.ID, "metadata could not be encoded")
			continue
		}
		node.Metadata = metadata
		exists, err := imp.applyNode(ctx, q, tx, node, report)
		if err != nil {
			return err
		}
		if exists {
			imp.nodeIDs[node.ID] = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("import9r: read providerNodes: %w", err)
	}
	imp.setRows(tableProviderNodes, count)
	return nil
}

// applyNode reports whether the node exists in the target afterwards, so a
// connection may safely reference it.
func (imp *importer) applyNode(ctx context.Context, q store.Queryer, tx *sql.Tx, node store.ProviderNode, report *EntityReport) (bool, error) {
	if err := node.Validate(); err != nil {
		report.Malformed++
		report.note("provider_node", node.ID, "record failed validation")
		return false, nil
	}
	existing, err := imp.repos.GetProviderNode(ctx, q, node.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if tx == nil {
			report.Created++
			return false, nil
		}
		if err := imp.repos.CreateProviderNode(ctx, tx, node); err != nil {
			if errors.Is(err, store.ErrExists) {
				report.Conflicts++
				report.note("provider_node", node.ID, "created concurrently")
				return true, nil
			}
			return false, err
		}
		report.Created++
		return true, nil
	case err != nil:
		return false, err
	case existing.Equal(node):
		report.Unchanged++
		return true, nil
	default:
		report.Conflicts++
		report.note("provider_node", node.ID, "existing record differs; not overwritten")
		return true, nil
	}
}

func (imp *importer) importConnections(ctx context.Context, q store.Queryer, tx *sql.Tx) error {
	_, ok, err := imp.requireTable(ctx, tableProviderConnections,
		[]string{"id", "provider", "authType", "name", "email", "priority", "isActive", "data"}, nil)
	if err != nil || !ok {
		return err
	}
	imp.note(tableProviderConnections+".data credentials",
		"apiKey, accessToken, refreshToken, idToken and providerSpecificData credentials are never copied")

	existingNodes, err := imp.repos.ListProviderNodes(ctx, q)
	if err != nil {
		return err
	}
	for _, node := range existingNodes {
		imp.nodeIDs[node.ID] = true
	}

	rows, err := imp.src.QueryContext(ctx,
		`SELECT id, provider, authType, name, email, priority, isActive, data FROM providerConnections`)
	if err != nil {
		return fmt.Errorf("import9r: read providerConnections: %w", err)
	}
	defer rows.Close()

	report := &imp.summary.Connections
	seen := map[string]bool{}
	count := 0
	for rows.Next() {
		count++
		report.Read++
		var (
			id, provider, authType, name, email, data sql.NullString
			priority, isActive                        sql.NullInt64
		)
		if err := rows.Scan(&id, &provider, &authType, &name, &email, &priority, &isActive, &data); err != nil {
			return fmt.Errorf("import9r: scan providerConnections: %w", err)
		}
		if !id.Valid || !provider.Valid || !authType.Valid || !data.Valid {
			report.Malformed++
			report.note("connection", id.String, "null id, provider, authType or data")
			continue
		}
		if seen[id.String] {
			report.DuplicateIDs++
			report.note("connection", id.String, "duplicate id in snapshot")
			continue
		}
		seen[id.String] = true

		mappedAuth, known := authTypeMap[authType.String]
		if !known {
			report.Skipped++
			report.note("connection", id.String, "unsupported authType")
			continue
		}
		if priority.Valid && priority.Int64 < 0 {
			report.Malformed++
			report.note("connection", id.String, "negative priority")
			continue
		}
		if isActive.Valid && isActive.Int64 != 0 && isActive.Int64 != 1 {
			report.Malformed++
			report.note("connection", id.String, "isActive is not 0 or 1")
			continue
		}

		doc, decoded := decodeObject(data.String)
		if !decoded {
			report.Malformed++
			report.note("connection", id.String, "data is not a JSON object")
			continue
		}
		metadata, dropped, secretDropped, ok := connectionMetadata(doc)
		imp.summary.DroppedFields += dropped
		imp.summary.SecretShapedFieldsDropped += secretDropped
		if !ok {
			report.Malformed++
			report.note("connection", id.String, "metadata could not be encoded")
			continue
		}

		mappedProvider := imp.mapProvider(provider.String)
		connection := store.Connection{
			ID:              id.String,
			Provider:        mappedProvider,
			AuthType:        mappedAuth,
			DisplayName:     name.String,
			AccountIdentity: email.String,
			Priority:        int(priority.Int64),
			Enabled:         !isActive.Valid || isActive.Int64 == 1,
			Metadata:        metadata,
		}
		if mappedAuth != "none" {
			connection.CredentialRef = credentialRefPrefix + id.String
		}
		if imp.nodeIDs[mappedProvider] {
			connection.NodeID = mappedProvider
		} else if strings.HasPrefix(mappedProvider, "openai-compatible-") || strings.HasPrefix(mappedProvider, "custom-embedding-") {
			imp.summary.UnresolvedNodeLinks++
		}
		if err := imp.applyConnection(ctx, q, tx, connection, report); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("import9r: read providerConnections: %w", err)
	}
	imp.setRows(tableProviderConnections, count)
	return nil
}

// connectionMetadata builds the allowlisted metadata document and counts what
// was dropped.
func connectionMetadata(doc map[string]json.RawMessage) (string, int, int, bool) {
	metadata := map[string]json.RawMessage{}
	dropped, secretDropped := 0, 0
	for key, raw := range doc {
		if allowlisted(connectionMetadataKeys, key) {
			metadata[key] = raw
			continue
		}
		dropped++
		if store.SecretShapedKey(key) {
			secretDropped++
		}
		if key == "providerSpecificData" {
			nested, ok := decodeObject(string(raw))
			if !ok {
				continue
			}
			inner := map[string]json.RawMessage{}
			for innerKey, innerRaw := range nested {
				if allowlisted(providerSpecificMetadataKeys, innerKey) {
					inner[innerKey] = innerRaw
					continue
				}
				dropped++
				if store.SecretShapedKey(innerKey) {
					secretDropped++
				}
			}
			if len(inner) > 0 {
				encoded, err := json.Marshal(inner)
				if err != nil {
					return "", dropped, secretDropped, false
				}
				metadata["providerSpecificData"] = encoded
			}
		}
	}
	encoded, err := marshalMetadata(metadata)
	if err != nil {
		return "", dropped, secretDropped, false
	}
	return encoded, dropped, secretDropped, true
}

func (imp *importer) applyConnection(ctx context.Context, q store.Queryer, tx *sql.Tx, c store.Connection, report *EntityReport) error {
	if err := c.Validate(); err != nil {
		report.Malformed++
		report.note("connection", c.ID, "record failed validation")
		return nil
	}
	existing, err := imp.repos.GetConnection(ctx, q, c.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if tx == nil {
			report.Created++
			return nil
		}
		if err := imp.repos.CreateConnection(ctx, tx, c); err != nil {
			if errors.Is(err, store.ErrExists) {
				report.Conflicts++
				report.note("connection", c.ID, "created concurrently")
				return nil
			}
			return err
		}
		report.Created++
	case err != nil:
		return err
	case existing.Equal(c):
		report.Unchanged++
	default:
		report.Conflicts++
		report.note("connection", c.ID, "existing record differs; not overwritten")
	}
	return nil
}

func (imp *importer) importCombos(ctx context.Context, q store.Queryer, tx *sql.Tx) error {
	columns, ok, err := imp.requireTable(ctx, tableCombos, []string{"name", "models"}, []string{"capabilities"})
	if err != nil || !ok {
		return err
	}
	if columns["capabilities"] {
		imp.note(tableCombos+".capabilities", "no column in schema version 2")
	}
	rows, err := imp.src.QueryContext(ctx, `SELECT name, models FROM combos`)
	if err != nil {
		return fmt.Errorf("import9r: read combos: %w", err)
	}
	defer rows.Close()

	report := &imp.summary.Combos
	seen := map[string]bool{}
	count := 0
	for rows.Next() {
		count++
		report.Read++
		var name, models sql.NullString
		if err := rows.Scan(&name, &models); err != nil {
			return fmt.Errorf("import9r: scan combos: %w", err)
		}
		if !name.Valid || !models.Valid {
			report.Malformed++
			report.note("combo", name.String, "null name or models")
			continue
		}
		if seen[name.String] {
			report.DuplicateIDs++
			report.note("combo", name.String, "duplicate name in snapshot")
			continue
		}
		seen[name.String] = true

		targets, duplicates, ok := comboTargets(models.String)
		if !ok {
			report.Malformed++
			report.note("combo", name.String, "models is not an array of strings")
			continue
		}
		for _, duplicate := range duplicates {
			report.note("combo", name.String, "duplicate target "+duplicate+" dropped")
		}
		combo := store.Combo{Name: name.String, Targets: targets}
		imp.summary.UnverifiedTargets += len(targets)
		if err := imp.applyCombo(ctx, q, tx, combo, report); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("import9r: read combos: %w", err)
	}
	imp.setRows(tableCombos, count)
	return nil
}

func comboTargets(raw string) ([]string, []string, bool) {
	var elements []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &elements); err != nil {
		return nil, nil, false
	}
	var (
		targets    []string
		duplicates []string
	)
	seen := map[string]bool{}
	for _, element := range elements {
		target, ok := decodeString(element)
		if !ok || strings.TrimSpace(target) == "" {
			return nil, nil, false
		}
		if seen[target] {
			duplicates = append(duplicates, target)
			continue
		}
		seen[target] = true
		targets = append(targets, target)
	}
	return targets, duplicates, true
}

func (imp *importer) applyCombo(ctx context.Context, q store.Queryer, tx *sql.Tx, c store.Combo, report *EntityReport) error {
	if err := c.Validate(); err != nil {
		report.Malformed++
		report.note("combo", c.Name, "record failed validation")
		return nil
	}
	existing, err := imp.repos.GetCombo(ctx, q, c.Name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if tx == nil {
			report.Created++
			return nil
		}
		if err := imp.repos.CreateCombo(ctx, tx, c); err != nil {
			if errors.Is(err, store.ErrExists) {
				report.Conflicts++
				report.note("combo", c.Name, "created concurrently")
				return nil
			}
			return err
		}
		report.Created++
	case err != nil:
		return err
	case existing.Equal(c):
		report.Unchanged++
	default:
		report.Conflicts++
		report.note("combo", c.Name, "existing record differs; not overwritten")
	}
	return nil
}

func (imp *importer) importAliases(ctx context.Context, q store.Queryer, tx *sql.Tx) error {
	_, ok, err := imp.requireTable(ctx, tableKV, []string{"scope", "key", "value"}, nil)
	if err != nil || !ok {
		return err
	}
	rows, err := imp.src.QueryContext(ctx, `SELECT key, value FROM kv WHERE scope = ?`, kvScopeModelAliases)
	if err != nil {
		return fmt.Errorf("import9r: read kv aliases: %w", err)
	}
	defer rows.Close()

	report := &imp.summary.Aliases
	seen := map[string]bool{}
	count := 0
	for rows.Next() {
		count++
		report.Read++
		var key, value sql.NullString
		if err := rows.Scan(&key, &value); err != nil {
			return fmt.Errorf("import9r: scan kv alias: %w", err)
		}
		if !key.Valid || !value.Valid {
			report.Malformed++
			report.note("alias", key.String, "null key or value")
			continue
		}
		if seen[key.String] {
			report.DuplicateIDs++
			report.note("alias", key.String, "duplicate name in snapshot")
			continue
		}
		seen[key.String] = true

		target, ok := decodeString(json.RawMessage(value.String))
		if !ok {
			report.Malformed++
			report.note("alias", key.String, "value is not a JSON string")
			continue
		}
		alias := store.Alias{Name: key.String, TargetModel: target, Protocol: "", Enabled: true}
		imp.summary.UnverifiedTargets++
		if err := imp.applyAlias(ctx, q, tx, alias, report); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("import9r: read kv aliases: %w", err)
	}
	imp.setRows(tableKV, count)
	return nil
}

func (imp *importer) applyAlias(ctx context.Context, q store.Queryer, tx *sql.Tx, a store.Alias, report *EntityReport) error {
	if err := a.Validate(); err != nil {
		report.Malformed++
		report.note("alias", a.Name, "record failed validation")
		return nil
	}
	existing, err := imp.repos.GetAlias(ctx, q, a.Name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if tx == nil {
			report.Created++
			return nil
		}
		if err := imp.repos.CreateAlias(ctx, tx, a); err != nil {
			if errors.Is(err, store.ErrExists) {
				report.Conflicts++
				report.note("alias", a.Name, "created concurrently")
				return nil
			}
			return err
		}
		report.Created++
	case err != nil:
		return err
	case existing.Equal(a):
		report.Unchanged++
	default:
		report.Conflicts++
		report.note("alias", a.Name, "existing record differs; not overwritten")
	}
	return nil
}

func (imp *importer) importSettings(ctx context.Context, q store.Queryer, tx *sql.Tx) error {
	_, ok, err := imp.requireTable(ctx, tableSettings, []string{"data"}, nil)
	if err != nil || !ok {
		return err
	}
	rows, err := imp.src.QueryContext(ctx, `SELECT data FROM settings`)
	if err != nil {
		return fmt.Errorf("import9r: read settings: %w", err)
	}
	defer rows.Close()

	report := &imp.summary.Settings
	seen := map[string]bool{}
	count := 0
	for rows.Next() {
		count++
		var data sql.NullString
		if err := rows.Scan(&data); err != nil {
			return fmt.Errorf("import9r: scan settings: %w", err)
		}
		if !data.Valid {
			report.Malformed++
			report.note("settings", "", "null data")
			continue
		}
		doc, decoded := decodeObject(data.String)
		if !decoded {
			report.Malformed++
			report.note("settings", "", "data is not a JSON object")
			continue
		}
		for _, key := range sortedKeys(doc) {
			report.Read++
			if seen[key] {
				report.DuplicateIDs++
				report.note("setting", key, "duplicate key in snapshot")
				continue
			}
			seen[key] = true
			raw := doc[key]
			if store.SecretShapedKey(key) {
				report.Skipped++
				imp.summary.SecretShapedFieldsDropped++
				report.note("setting", key, "secret-shaped key")
				continue
			}
			if valueCarriesCredentials(raw) {
				report.Skipped++
				report.note("setting", key, "value carries URL credentials")
				continue
			}
			if err := store.ValidateSecretFreeJSON(raw); err != nil && isContainer(raw) {
				report.Skipped++
				report.note("setting", key, "value contains a secret-shaped key")
				continue
			}
			setting := store.Setting{Key: key, Value: string(raw)}
			if err := imp.applySetting(ctx, q, tx, setting, report); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("import9r: read settings: %w", err)
	}
	imp.setRows(tableSettings, count)
	return nil
}

func isContainer(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")
}

func (imp *importer) applySetting(ctx context.Context, q store.Queryer, tx *sql.Tx, s store.Setting, report *EntityReport) error {
	if err := s.Validate(); err != nil {
		report.Malformed++
		report.note("setting", s.Key, "record failed validation")
		return nil
	}
	existing, err := imp.repos.GetSetting(ctx, q, s.Key)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if tx == nil {
			report.Created++
			return nil
		}
		if err := imp.repos.CreateSetting(ctx, tx, s); err != nil {
			if errors.Is(err, store.ErrExists) {
				report.Conflicts++
				report.note("setting", s.Key, "created concurrently")
				return nil
			}
			return err
		}
		report.Created++
	case err != nil:
		return err
	case existing.Equal(s):
		report.Unchanged++
	default:
		report.Conflicts++
		report.note("setting", s.Key, "existing record differs; not overwritten")
	}
	return nil
}

func (imp *importer) reportOutOfScope(ctx context.Context) error {
	for _, name := range sortedKeys(outOfScopeTables) {
		present, err := tablePresent(ctx, imp.src, name)
		if err != nil {
			return err
		}
		if present {
			imp.note(name, outOfScopeTables[name])
		}
	}
	scopes, err := imp.otherKVScopes(ctx)
	if err != nil {
		return err
	}
	for _, scope := range scopes {
		reason, known := kvScopeReasons[scope]
		if !known {
			reason = "no go-router contract yet"
		}
		imp.note(tableKV+" scope "+scope, reason)
	}
	return nil
}

func (imp *importer) otherKVScopes(ctx context.Context) ([]string, error) {
	present, err := tablePresent(ctx, imp.src, tableKV)
	if err != nil || !present {
		return nil, err
	}
	rows, err := imp.src.QueryContext(ctx, `SELECT DISTINCT scope FROM kv WHERE scope <> ? ORDER BY scope`, kvScopeModelAliases)
	if err != nil {
		return nil, fmt.Errorf("import9r: read kv scopes: %w", err)
	}
	defer rows.Close()
	var scopes []string
	for rows.Next() {
		var scope sql.NullString
		if err := rows.Scan(&scope); err != nil {
			return nil, fmt.Errorf("import9r: scan kv scope: %w", err)
		}
		if scope.Valid {
			scopes = append(scopes, scope.String)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("import9r: read kv scopes: %w", err)
	}
	return scopes, nil
}
