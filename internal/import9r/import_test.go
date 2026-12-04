package import9r

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/store"
)

const (
	secretAPIKey   = "sk-fixture-secret-key"
	secretRefresh  = "refresh-fixture-token"
	secretIDToken  = "id-fixture-token"
	secretProxyURL = "https://proxy-user:proxy-pass@proxy.example"
	secretOIDC     = "oidc-fixture-secret"
	secretPassword = "sso-fixture-password"
)

var fixtureSecrets = []string{secretAPIKey, secretRefresh, secretIDToken, secretProxyURL, secretOIDC, secretPassword}

func newSnapshot(t *testing.T, build func(*sql.DB)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "snapshot.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	build(db)
	if err := db.Close(); err != nil {
		t.Fatalf("close snapshot: %v", err)
	}
	return path
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// snapshotSchema mirrors the pinned 9router tables without primary keys, so a
// fixture can also exercise duplicate identifiers.
func snapshotSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	exec(t, db, `CREATE TABLE _meta (key TEXT, value TEXT)`)
	exec(t, db, `CREATE TABLE providerConnections (id TEXT, provider TEXT, authType TEXT, name TEXT, email TEXT,
		priority INTEGER, isActive INTEGER, data TEXT, createdAt TEXT, updatedAt TEXT)`)
	exec(t, db, `CREATE TABLE providerNodes (id TEXT, type TEXT, name TEXT, data TEXT, createdAt TEXT, updatedAt TEXT)`)
	exec(t, db, `CREATE TABLE combos (id TEXT, name TEXT, kind TEXT, models TEXT, createdAt TEXT, updatedAt TEXT, capabilities TEXT)`)
	exec(t, db, `CREATE TABLE kv (scope TEXT, key TEXT, value TEXT)`)
	exec(t, db, `CREATE TABLE settings (id INTEGER, data TEXT)`)
	exec(t, db, `CREATE TABLE apiKeys (id TEXT, key TEXT, name TEXT)`)
}

func newTarget(t *testing.T) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "go-router.db")
	s, err := store.Open(context.Background(), store.Options{Path: path})
	if err != nil {
		t.Fatalf("open target: %v", err)
	}
	if err := s.Migrate(context.Background()); err != nil {
		s.Close()
		t.Fatalf("migrate target: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func fullSnapshot(t *testing.T) string {
	t.Helper()
	return newSnapshot(t, func(db *sql.DB) {
		snapshotSchema(t, db)
		exec(t, db, `INSERT INTO _meta (key, value) VALUES ('schemaVersion','1'),('appVersion','0.5.123')`)
		exec(t, db, `INSERT INTO providerNodes (id, type, name, data, createdAt, updatedAt) VALUES
			('custom-embedding-1','custom-embedding','ark','{"baseUrl":"https://ark.example/api/v3","prefix":"ark"}','t','t')`)
		exec(t, db, `INSERT INTO providerConnections (id, provider, authType, name, email, priority, isActive, data, createdAt, updatedAt) VALUES
			('conn-1','volceapi','apikey','Volce','ops@example.com',10,1,?,'t','t')`,
			`{"apiKey":"`+secretAPIKey+`","refreshToken":"`+secretRefresh+`","defaultModel":"doubao","displayName":"Volce main","scope":"a b","allowOverwrite":true,"providerSpecificData":{"prefix":"v","nodeName":"n","region":"cn","idToken":"`+secretIDToken+`","connectionProxyUrl":"`+secretProxyURL+`"}}`)
		exec(t, db, `INSERT INTO providerConnections (id, provider, authType, name, email, priority, isActive, data, createdAt, updatedAt) VALUES
			('conn-2','xiaomi-tokenplan-cn','apikey','Xiaomi','',5,1,'{"apiKey":"x"}','t','t'),
			('conn-3','codex','oauth','Codex','codex@example.com',0,0,'{"accessToken":"`+secretRefresh+`"}','t','t'),
			('conn-4','custom-embedding-1','apikey','Ark','',1,1,'{"apiKey":"x"}','t','t'),
			('conn-5','openai-compatible-missing','apikey','Compat','',1,1,'{}','t','t')`)
		exec(t, db, `INSERT INTO combos (id, name, kind, models, createdAt, updatedAt, capabilities) VALUES
			('c1','resilient','',?,'t','t','{"contextWindow":1000}')`,
			`["volceapi/test/model-a","volceapi/test/model-a","volceapi/test/model-b"]`)
		exec(t, db, `INSERT INTO kv (scope, key, value) VALUES
			('modelAliases','fast','"volceapi/test/model-a"'),
			('modelAliases','slow','"volceapi/test/model-b"'),
			('customModels','v|m|llm','{"id":"m"}'),
			('pricing','m','{"input":1}')`)
		exec(t, db, `INSERT INTO settings (id, data) VALUES (1, ?)`,
			`{"allowComboModelsOnly":true,"fallbackStrategy":"priority","oidcClientSecret":"`+secretOIDC+`","password":"`+secretPassword+`","outboundProxyUrl":"`+secretProxyURL+`","capacityAdapter":{"mode":"fixed"},"quotaVisibility":{"secret_token":"x"}}`)
		exec(t, db, `INSERT INTO apiKeys (id, key, name) VALUES ('k1','`+secretAPIKey+`','svc')`)
	})
}

func assertNoSecretsOnDisk(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		for _, secret := range fixtureSecrets {
			if bytes.Contains(data, []byte(secret)) {
				t.Fatalf("file %s contains fixture secret material", entry.Name())
			}
		}
	}
}

func TestImportCreatesRecordsWithoutCopyingSecrets(t *testing.T) {
	ctx := context.Background()
	source := fullSnapshot(t)
	target := newTarget(t)

	summary, err := Import(ctx, Options{
		SourcePath:            source,
		Target:                target,
		VerifySourceUnchanged: true,
		ProtectedDataDirs:     []string{filepath.Dir(filepath.Dir(source))},
		AllowProtected:        true,
		LegacyProviderIDs:     nil,
	})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if !summary.Applied || summary.DryRun || summary.RolledBack {
		t.Fatalf("unexpected state: applied=%v dryRun=%v rolledBack=%v", summary.Applied, summary.DryRun, summary.RolledBack)
	}
	if summary.SourceSchemaVersion != "1" || summary.SourceAppVersion != "0.5.123" {
		t.Fatalf("snapshot metadata = %q/%q", summary.SourceSchemaVersion, summary.SourceAppVersion)
	}
	if summary.SourceDigestBefore == "" || summary.SourceDigestBefore != summary.SourceDigestAfter {
		t.Fatalf("source digest moved: %q -> %q", summary.SourceDigestBefore, summary.SourceDigestAfter)
	}
	if summary.ProviderNodes.Created != 1 || summary.Connections.Created != 5 ||
		summary.Combos.Created != 1 || summary.Aliases.Created != 2 || summary.Settings.Created != 3 {
		t.Fatalf("unexpected created counts: %+v", summary)
	}
	if summary.Settings.Skipped != 4 {
		t.Fatalf("settings skipped = %d, want 4", summary.Settings.Skipped)
	}
	if summary.UnresolvedNodeLinks != 1 {
		t.Fatalf("unresolved node links = %d, want 1", summary.UnresolvedNodeLinks)
	}
	if summary.UnverifiedTargets != 4 {
		t.Fatalf("unverified targets = %d, want 4", summary.UnverifiedTargets)
	}
	if summary.DroppedFields == 0 || summary.SecretShapedFieldsDropped == 0 {
		t.Fatalf("dropped field accounting missing: %+v", summary)
	}
	if len(summary.LegacyProviderMappings) != 1 ||
		summary.LegacyProviderMappings[0].From != "xiaomi-tokenplan-cn" ||
		summary.LegacyProviderMappings[0].To != "xiaomi-tokenplan" ||
		summary.LegacyProviderMappings[0].Applied != 1 {
		t.Fatalf("legacy mappings = %+v", summary.LegacyProviderMappings)
	}

	repos := target.Repos()
	conn1, err := repos.GetConnection(ctx, target.Reader(), "conn-1")
	if err != nil {
		t.Fatalf("get conn-1: %v", err)
	}
	if conn1.Provider != "volceapi" || conn1.AuthType != "api_key" || conn1.Priority != 10 || !conn1.Enabled {
		t.Fatalf("conn-1 = %+v", conn1)
	}
	if conn1.CredentialRef != credentialRefPrefix+"conn-1" {
		t.Fatalf("conn-1 credential ref = %q", conn1.CredentialRef)
	}
	if conn1.Secret.Alg != "" || conn1.Secret.KeyID != "" || conn1.Secret.Ciphertext != nil {
		t.Fatalf("conn-1 carries a secret: %+v", conn1.Secret)
	}
	if conn1.AccountIdentity != "ops@example.com" || conn1.DisplayName != "Volce" {
		t.Fatalf("conn-1 identity = %q/%q", conn1.AccountIdentity, conn1.DisplayName)
	}
	for _, forbidden := range []string{"apiKey", "refreshToken", "idToken", "connectionProxyUrl"} {
		if strings.Contains(conn1.Metadata, forbidden) {
			t.Fatalf("conn-1 metadata kept %s: %s", forbidden, conn1.Metadata)
		}
	}
	for _, required := range []string{"defaultModel", "displayName", "scope", "allowOverwrite", "providerSpecificData", "prefix", "region"} {
		if !strings.Contains(conn1.Metadata, required) {
			t.Fatalf("conn-1 metadata lost %s: %s", required, conn1.Metadata)
		}
	}
	if err := store.ValidateSecretFreeJSON([]byte(conn1.Metadata)); err != nil {
		t.Fatalf("conn-1 metadata is not secret-free: %v", err)
	}

	conn2, err := repos.GetConnection(ctx, target.Reader(), "conn-2")
	if err != nil {
		t.Fatalf("get conn-2: %v", err)
	}
	if conn2.Provider != "xiaomi-tokenplan" {
		t.Fatalf("legacy provider not mapped: %q", conn2.Provider)
	}
	conn3, err := repos.GetConnection(ctx, target.Reader(), "conn-3")
	if err != nil {
		t.Fatalf("get conn-3: %v", err)
	}
	if conn3.Enabled || conn3.AuthType != "oauth" {
		t.Fatalf("conn-3 = %+v", conn3)
	}
	conn4, err := repos.GetConnection(ctx, target.Reader(), "conn-4")
	if err != nil {
		t.Fatalf("get conn-4: %v", err)
	}
	if conn4.NodeID != "custom-embedding-1" {
		t.Fatalf("conn-4 node link = %q", conn4.NodeID)
	}
	conn5, err := repos.GetConnection(ctx, target.Reader(), "conn-5")
	if err != nil {
		t.Fatalf("get conn-5: %v", err)
	}
	if conn5.NodeID != "" {
		t.Fatalf("conn-5 linked an unknown node: %q", conn5.NodeID)
	}

	node, err := repos.GetProviderNode(ctx, target.Reader(), "custom-embedding-1")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if node.BaseURL != "https://ark.example/api/v3" || node.Kind != "custom-embedding" || node.Metadata != `{"prefix":"ark"}` {
		t.Fatalf("node = %+v", node)
	}

	combo, err := repos.GetCombo(ctx, target.Reader(), "resilient")
	if err != nil {
		t.Fatalf("get combo: %v", err)
	}
	if len(combo.Targets) != 2 || combo.Targets[0] != "volceapi/test/model-a" || combo.Targets[1] != "volceapi/test/model-b" {
		t.Fatalf("combo targets = %v", combo.Targets)
	}
	alias, err := repos.GetAlias(ctx, target.Reader(), "fast")
	if err != nil {
		t.Fatalf("get alias: %v", err)
	}
	if alias.TargetModel != "volceapi/test/model-a" || alias.Protocol != "" || !alias.Enabled {
		t.Fatalf("alias = %+v", alias)
	}

	settings, err := repos.ListSettings(ctx, target.Reader())
	if err != nil {
		t.Fatalf("list settings: %v", err)
	}
	keys := map[string]string{}
	for _, s := range settings {
		keys[s.Key] = s.Value
	}
	if len(keys) != 3 || keys["allowComboModelsOnly"] != "true" || keys["fallbackStrategy"] != `"priority"` || keys["capacityAdapter"] != `{"mode":"fixed"}` {
		t.Fatalf("settings = %v", keys)
	}

	notImported := map[string]bool{}
	for _, entry := range summary.NotImported {
		notImported[entry.Source] = true
	}
	for _, expected := range []string{"apiKeys", "combos.capabilities", "providerConnections.data credentials", "kv scope customModels", "kv scope pricing"} {
		if !notImported[expected] {
			t.Fatalf("missing not-imported entry %q in %+v", expected, summary.NotImported)
		}
	}

	// The target must not contain any credential material from the snapshot.
	// The source legitimately does; its immutability is proven by the digest.
	assertNoSecretsOnDisk(t, filepath.Dir(target.Path()))
}

func TestImportIsIdempotent(t *testing.T) {
	ctx := context.Background()
	source := fullSnapshot(t)
	target := newTarget(t)

	first, err := Import(ctx, Options{SourcePath: source, Target: target})
	if err != nil {
		t.Fatalf("first import: %v", err)
	}
	second, err := Import(ctx, Options{SourcePath: source, Target: target})
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if !second.Applied {
		t.Fatal("second import did not apply")
	}
	if second.Connections.Created != 0 || second.Connections.Unchanged != first.Connections.Created ||
		second.Combos.Created != 0 || second.Aliases.Created != 0 ||
		second.Settings.Created != 0 || second.ProviderNodes.Created != 0 {
		t.Fatalf("second import was not idempotent: %+v", second)
	}
	if second.Connections.Conflicts != 0 || second.Combos.Conflicts != 0 ||
		second.Aliases.Conflicts != 0 || second.Settings.Conflicts != 0 {
		t.Fatalf("second import reported conflicts: %+v", second)
	}
}

func TestImportDryRunWritesNothing(t *testing.T) {
	ctx := context.Background()
	source := fullSnapshot(t)
	target := newTarget(t)

	summary, err := Import(ctx, Options{SourcePath: source, Target: target, DryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if summary.Applied || !summary.DryRun {
		t.Fatalf("dry run applied changes: %+v", summary)
	}
	if summary.Connections.Created != 5 || summary.Combos.Created != 1 {
		t.Fatalf("dry run did not classify creates: %+v", summary)
	}
	connections, err := target.Repos().ListConnections(ctx, target.Reader())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(connections) != 0 {
		t.Fatalf("dry run wrote %d connections", len(connections))
	}
}

func TestImportReportsConflictsWithoutOverwriting(t *testing.T) {
	ctx := context.Background()
	source := fullSnapshot(t)
	target := newTarget(t)
	repos := target.Repos()

	existing := store.Connection{
		ID:            "conn-1",
		Provider:      "volceapi",
		AuthType:      "api_key",
		DisplayName:   "Operator edited",
		Priority:      99,
		Enabled:       true,
		CredentialRef: "env:VOLCE_KEY",
		Metadata:      `{"region":"operator"}`,
	}
	if err := target.Write(ctx, func(tx *sql.Tx) error { return repos.CreateConnection(ctx, tx, existing) }); err != nil {
		t.Fatalf("seed: %v", err)
	}

	summary, err := Import(ctx, Options{SourcePath: source, Target: target})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if summary.Connections.Conflicts != 1 || summary.Connections.Created != 4 {
		t.Fatalf("conflict accounting = %+v", summary.Connections)
	}
	got, err := repos.GetConnection(ctx, target.Reader(), "conn-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Priority != 99 || got.DisplayName != "Operator edited" || got.CredentialRef != "env:VOLCE_KEY" {
		t.Fatalf("import overwrote an operator record: %+v", got)
	}
}

func TestImportHandlesMissingTablesMalformedRowsAndDuplicates(t *testing.T) {
	ctx := context.Background()
	source := newSnapshot(t, func(db *sql.DB) {
		exec(t, db, `CREATE TABLE providerConnections (id TEXT, provider TEXT, authType TEXT, name TEXT, email TEXT,
			priority INTEGER, isActive INTEGER, data TEXT, createdAt TEXT, updatedAt TEXT)`)
		exec(t, db, `INSERT INTO providerConnections (id, provider, authType, name, email, priority, isActive, data, createdAt, updatedAt) VALUES
			('dup','p','apikey','n','',1,1,'{}','t','t'),
			('dup','p','apikey','n2','',1,1,'{}','t','t'),
			(NULL,'p','apikey','n','',1,1,'{}','t','t'),
			('bad-json','p','apikey','n','',1,1,'not json','t','t'),
			('cookie','deepseek-web','cookie','n','',1,1,'{}','t','t'),
			('neg','p','apikey','n','',-1,1,'{}','t','t'),
			('active2','p','apikey','n','',1,2,'{}','t','t'),
			('ok','p','apikey','n','',1,1,'{}','t','t')`)
	})
	target := newTarget(t)

	summary, err := Import(ctx, Options{SourcePath: source, Target: target})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if summary.Connections.Read != 8 || summary.Connections.DuplicateIDs != 1 ||
		summary.Connections.Malformed != 4 || summary.Connections.Skipped != 1 || summary.Connections.Created != 2 {
		t.Fatalf("connection accounting = %+v", summary.Connections)
	}
	statuses := map[string]TableStatus{}
	for _, status := range summary.Tables {
		statuses[status.Name] = status
	}
	if !statuses[tableProviderConnections].Present || !statuses[tableProviderConnections].Compatible {
		t.Fatalf("providerConnections status = %+v", statuses[tableProviderConnections])
	}
	for _, missing := range []string{tableProviderNodes, tableCombos, tableKV, tableSettings, tableMeta} {
		status := statuses[missing]
		if status.Present || status.Compatible || status.Reason == "" {
			t.Fatalf("%s status = %+v, want missing with reason", missing, status)
		}
	}
	connections, err := target.Repos().ListConnections(ctx, target.Reader())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	stored := map[string]bool{}
	for _, c := range connections {
		stored[c.ID] = true
	}
	if len(connections) != 2 || !stored["dup"] || !stored["ok"] {
		t.Fatalf("stored connections = %+v", connections)
	}
}

func TestImportRejectsIncompatibleTable(t *testing.T) {
	ctx := context.Background()
	source := newSnapshot(t, func(db *sql.DB) {
		exec(t, db, `CREATE TABLE providerConnections (id TEXT, provider TEXT)`)
		exec(t, db, `INSERT INTO providerConnections (id, provider) VALUES ('a','p')`)
	})
	target := newTarget(t)

	summary, err := Import(ctx, Options{SourcePath: source, Target: target})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	for _, status := range summary.Tables {
		if status.Name != tableProviderConnections {
			continue
		}
		if !status.Present || status.Compatible || !strings.Contains(status.Reason, "missing columns") {
			t.Fatalf("status = %+v", status)
		}
		return
	}
	t.Fatal("providerConnections status missing")
}

func TestImportRefusesProtectedDataDir(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	source := filepath.Join(dir, "snapshot.db")
	db, err := sql.Open("sqlite", "file:"+source)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	snapshotSchema(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	target := newTarget(t)

	if _, err := Import(ctx, Options{SourcePath: source, Target: target, ProtectedDataDirs: []string{dir}}); !errors.Is(err, ErrProtectedData) {
		t.Fatalf("protected import error = %v, want ErrProtectedData", err)
	}

	t.Setenv("DATA_DIR", dir)
	if _, err := Import(ctx, Options{SourcePath: source, Target: target}); !errors.Is(err, ErrProtectedData) {
		t.Fatalf("DATA_DIR import error = %v, want ErrProtectedData", err)
	}

	summary, err := Import(ctx, Options{
		SourcePath:            source,
		Target:                target,
		AllowProtected:        true,
		VerifySourceUnchanged: true,
	})
	if err != nil {
		t.Fatalf("approved import: %v", err)
	}
	if !summary.Applied || summary.SourceDigestBefore != summary.SourceDigestAfter {
		t.Fatalf("approved import state = %+v", summary)
	}
}

func TestImportRequiresMigratedTarget(t *testing.T) {
	ctx := context.Background()
	source := fullSnapshot(t)
	path := filepath.Join(t.TempDir(), "go-router.db")
	target, err := store.Open(ctx, store.Options{Path: path})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer target.Close()

	if _, err := Import(ctx, Options{SourcePath: source, Target: target}); !errors.Is(err, ErrOptions) {
		t.Fatalf("unmigrated target error = %v, want ErrOptions", err)
	}
	if _, err := Import(ctx, Options{Target: target}); !errors.Is(err, ErrOptions) {
		t.Fatalf("missing source error = %v, want ErrOptions", err)
	}
	if _, err := Import(ctx, Options{SourcePath: source}); !errors.Is(err, ErrOptions) {
		t.Fatalf("missing target error = %v, want ErrOptions", err)
	}
}

func TestImportAcceptsComboTableWithoutCapabilities(t *testing.T) {
	ctx := context.Background()
	source := newSnapshot(t, func(db *sql.DB) {
		exec(t, db, `CREATE TABLE combos (id TEXT, name TEXT, models TEXT)`)
		exec(t, db, `INSERT INTO combos (id, name, models) VALUES ('c','solo','["p/m"]')`)
	})
	target := newTarget(t)

	summary, err := Import(ctx, Options{SourcePath: source, Target: target})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if summary.Combos.Created != 1 {
		t.Fatalf("combo accounting = %+v", summary.Combos)
	}
	for _, entry := range summary.NotImported {
		if entry.Source == "combos.capabilities" {
			t.Fatal("reported a column the snapshot does not have")
		}
	}
}

func TestImportAddsCustomLegacyMapping(t *testing.T) {
	ctx := context.Background()
	source := newSnapshot(t, func(db *sql.DB) {
		exec(t, db, `CREATE TABLE providerConnections (id TEXT, provider TEXT, authType TEXT, name TEXT, email TEXT,
			priority INTEGER, isActive INTEGER, data TEXT, createdAt TEXT, updatedAt TEXT)`)
		exec(t, db, `INSERT INTO providerConnections (id, provider, authType, name, email, priority, isActive, data, createdAt, updatedAt) VALUES
			('c1','retired-provider','apikey','n','',1,1,'{}','t','t')`)
	})
	target := newTarget(t)

	summary, err := Import(ctx, Options{
		SourcePath:        source,
		Target:            target,
		LegacyProviderIDs: map[string]string{"retired-provider": "current-provider"},
	})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if len(summary.LegacyProviderMappings) != 1 || summary.LegacyProviderMappings[0].To != "current-provider" {
		t.Fatalf("mappings = %+v", summary.LegacyProviderMappings)
	}
	connection, err := target.Repos().GetConnection(ctx, target.Reader(), "c1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if connection.Provider != "current-provider" {
		t.Fatalf("provider = %q", connection.Provider)
	}
}
