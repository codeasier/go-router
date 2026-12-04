package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func testConnection(t *testing.T, s *Store) Connection {
	t.Helper()
	sealed, err := s.SealSecret("k1", []byte("payload"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	return Connection{
		ID:              "conn-1",
		Provider:        "fixture",
		AuthType:        "api_key",
		DisplayName:     "Fixture",
		AccountIdentity: "acct-1",
		Priority:        10,
		Enabled:         true,
		CredentialRef:   "env:FIXTURE_KEY",
		Secret:          sealed,
		Metadata:        `{"region":"cn"}`,
		Models: []ConnectionModel{
			{Model: "fixture/a", UpstreamModel: "a", Enabled: true},
			{Model: "fixture/b", Enabled: false},
		},
	}
}

func TestConnectionRepositoryRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t), Keyring: map[string][]byte{"k1": testKey()}})
	defer s.Close()
	repos := s.Repos()

	want := testConnection(t, s)
	if err := s.Write(ctx, func(tx *sql.Tx) error { return repos.CreateConnection(ctx, tx, want) }); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := repos.GetConnection(ctx, s.Reader(), want.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !got.Equal(want) {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", got, want)
	}
	if got.CreatedAt == "" || got.UpdatedAt == "" {
		t.Fatal("timestamps not populated")
	}
	list, err := repos.ListConnections(ctx, s.Reader())
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}

	// Update replaces models and keeps the identity.
	updated := want
	updated.Priority = 20
	updated.Models = []ConnectionModel{{Model: "fixture/c", Enabled: true}}
	if err := s.Write(ctx, func(tx *sql.Tx) error { return repos.UpdateConnection(ctx, tx, updated) }); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err = repos.GetConnection(ctx, s.Reader(), want.ID)
	if err != nil {
		t.Fatalf("get after update: %v", err)
	}
	if got.Priority != 20 || len(got.Models) != 1 || got.Models[0].Model != "fixture/c" {
		t.Fatalf("update not applied: %+v", got)
	}

	if err := s.Write(ctx, func(tx *sql.Tx) error { return repos.DeleteConnection(ctx, tx, want.ID) }); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := repos.GetConnection(ctx, s.Reader(), want.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get after delete = %v, want ErrNotFound", err)
	}
	var models int
	if err := s.Reader().QueryRowContext(ctx, `SELECT count(*) FROM connection_models`).Scan(&models); err != nil {
		t.Fatalf("count models: %v", err)
	}
	if models != 0 {
		t.Fatalf("connection models survived delete: %d", models)
	}
}

func TestConnectionRepositoryRejectsInvalidRecords(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t), Keyring: map[string][]byte{"k1": testKey()}})
	defer s.Close()
	repos := s.Repos()
	base := testConnection(t, s)

	cases := map[string]func(Connection) Connection{
		"empty id":           func(c Connection) Connection { c.ID = ""; return c },
		"bad id characters":  func(c Connection) Connection { c.ID = "conn 1"; return c },
		"unknown auth type":  func(c Connection) Connection { c.AuthType = "cookie"; return c },
		"missing credential": func(c Connection) Connection { c.CredentialRef = ""; c.Secret = SealedSecret{}; return c },
		"literal key as ref": func(c Connection) Connection { c.CredentialRef = "sk-live-abcdef"; return c },
		"negative priority":  func(c Connection) Connection { c.Priority = -1; return c },
		"secret in metadata": func(c Connection) Connection { c.Metadata = `{"api_key":"x"}`; return c },
		"metadata not json":  func(c Connection) Connection { c.Metadata = "region=cn"; return c },
		"duplicate model":    func(c Connection) Connection { c.Models = []ConnectionModel{{Model: "a"}, {Model: "a"}}; return c },
		"half sealed secret": func(c Connection) Connection { c.Secret = SealedSecret{Alg: SecretAlgAESGCM, KeyID: "k1"}; return c },
		"control character":  func(c Connection) Connection { c.DisplayName = "bad\nname"; return c },
		"invalid node id":    func(c Connection) Connection { c.NodeID = "node id"; return c },
		"oversized metadata": func(c Connection) Connection {
			c.Metadata = `{"pad":"` + strings.Repeat("x", maxMetadataBytes) + `"}`
			return c
		},
		"unknown secret alg":  func(c Connection) Connection { c.Secret.Alg = "aes-256-cbc"; return c },
		"empty provider":      func(c Connection) Connection { c.Provider = ""; return c },
		"credential ref ws":   func(c Connection) Connection { c.CredentialRef = "env: FIXTURE"; return c },
		"unknown model chars": func(c Connection) Connection { c.Models = []ConnectionModel{{Model: "bad model"}}; return c },
	}
	for name, mutate := range cases {
		candidate := mutate(base)
		err := s.Write(ctx, func(tx *sql.Tx) error { return repos.CreateConnection(ctx, tx, candidate) })
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: create error = %v, want ErrInvalid", name, err)
		}
	}
	var count int
	if err := s.Reader().QueryRowContext(ctx, `SELECT count(*) FROM connections`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("invalid records were stored: %d", count)
	}
}

func TestRepositoryExistsAndNotFound(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t), Keyring: map[string][]byte{"k1": testKey()}})
	defer s.Close()
	repos := s.Repos()
	c := testConnection(t, s)

	if err := s.Write(ctx, func(tx *sql.Tx) error { return repos.CreateConnection(ctx, tx, c) }); err != nil {
		t.Fatalf("create: %v", err)
	}
	err := s.Write(ctx, func(tx *sql.Tx) error { return repos.CreateConnection(ctx, tx, c) })
	if !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate create = %v, want ErrExists", err)
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		return repos.UpdateConnection(ctx, tx, Connection{ID: "absent", Provider: "p", AuthType: "none", Metadata: `{}`})
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing = %v, want ErrNotFound", err)
	}
	err = s.Write(ctx, func(tx *sql.Tx) error { return repos.DeleteConnection(ctx, tx, "absent") })
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing = %v, want ErrNotFound", err)
	}
}

func TestRepositoryCreateRollsBackWithTransaction(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t), Keyring: map[string][]byte{"k1": testKey()}})
	defer s.Close()
	repos := s.Repos()
	c := testConnection(t, s)

	sentinel := errors.New("abort")
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if err := repos.CreateConnection(ctx, tx, c); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("write error = %v", err)
	}
	if _, err := repos.GetConnection(ctx, s.Reader(), c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rolled back connection still visible: %v", err)
	}
}

func TestProviderNodeAliasComboSettingRepositories(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t)})
	defer s.Close()
	repos := s.Repos()

	node := ProviderNode{ID: "node-1", Kind: "openai-compatible", Name: "Node", BaseURL: "https://upstream.example/v1", Metadata: `{"prefix":"n1"}`}
	alias := Alias{Name: "fast", TargetModel: "fixture/a", Protocol: "chat", Enabled: true}
	combo := Combo{Name: "resilient", Targets: []string{"fixture/a", "fixture/b"}}
	setting := Setting{Key: "chat.max_in_flight", Value: `{"limit":16}`}

	if err := s.Write(ctx, func(tx *sql.Tx) error {
		if err := repos.CreateProviderNode(ctx, tx, node); err != nil {
			return err
		}
		if err := repos.CreateAlias(ctx, tx, alias); err != nil {
			return err
		}
		if err := repos.CreateCombo(ctx, tx, combo); err != nil {
			return err
		}
		return repos.CreateSetting(ctx, tx, setting)
	}); err != nil {
		t.Fatalf("create all: %v", err)
	}

	gotNode, err := repos.GetProviderNode(ctx, s.Reader(), node.ID)
	if err != nil || !gotNode.Equal(node) {
		t.Fatalf("node = %+v, %v", gotNode, err)
	}
	gotAlias, err := repos.GetAlias(ctx, s.Reader(), alias.Name)
	if err != nil || !gotAlias.Equal(alias) {
		t.Fatalf("alias = %+v, %v", gotAlias, err)
	}
	gotCombo, err := repos.GetCombo(ctx, s.Reader(), combo.Name)
	if err != nil || !gotCombo.Equal(combo) {
		t.Fatalf("combo = %+v, %v", gotCombo, err)
	}
	if len(gotCombo.Targets) != 2 || gotCombo.Targets[0] != "fixture/a" || gotCombo.Targets[1] != "fixture/b" {
		t.Fatalf("combo target order lost: %v", gotCombo.Targets)
	}
	gotSetting, err := repos.GetSetting(ctx, s.Reader(), setting.Key)
	if err != nil || !gotSetting.Equal(setting) {
		t.Fatalf("setting = %+v, %v", gotSetting, err)
	}

	// Updates and deletes.
	node.Name = "Renamed"
	alias.Enabled = false
	combo.Targets = []string{"fixture/b"}
	setting.Value = `{"limit":32}`
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		if err := repos.UpdateProviderNode(ctx, tx, node); err != nil {
			return err
		}
		if err := repos.UpdateAlias(ctx, tx, alias); err != nil {
			return err
		}
		if err := repos.UpdateCombo(ctx, tx, combo); err != nil {
			return err
		}
		return repos.UpdateSetting(ctx, tx, setting)
	}); err != nil {
		t.Fatalf("update all: %v", err)
	}
	if got, _ := repos.GetProviderNode(ctx, s.Reader(), node.ID); got.Name != "Renamed" {
		t.Fatalf("node update lost: %+v", got)
	}
	if got, _ := repos.GetAlias(ctx, s.Reader(), alias.Name); got.Enabled {
		t.Fatalf("alias update lost: %+v", got)
	}
	if got, _ := repos.GetCombo(ctx, s.Reader(), combo.Name); len(got.Targets) != 1 || got.Targets[0] != "fixture/b" {
		t.Fatalf("combo update lost: %+v", got)
	}
	if got, _ := repos.GetSetting(ctx, s.Reader(), setting.Key); got.Value != `{"limit":32}` {
		t.Fatalf("setting update lost: %+v", got)
	}

	if err := s.Write(ctx, func(tx *sql.Tx) error {
		if err := repos.DeleteCombo(ctx, tx, combo.Name); err != nil {
			return err
		}
		if err := repos.DeleteAlias(ctx, tx, alias.Name); err != nil {
			return err
		}
		if err := repos.DeleteSetting(ctx, tx, setting.Key); err != nil {
			return err
		}
		return repos.DeleteProviderNode(ctx, tx, node.ID)
	}); err != nil {
		t.Fatalf("delete all: %v", err)
	}
	if nodes, err := repos.ListProviderNodes(ctx, s.Reader()); err != nil || len(nodes) != 0 {
		t.Fatalf("nodes = %v, %v", nodes, err)
	}
	if aliases, err := repos.ListAliases(ctx, s.Reader()); err != nil || len(aliases) != 0 {
		t.Fatalf("aliases = %v, %v", aliases, err)
	}
	if combos, err := repos.ListCombos(ctx, s.Reader()); err != nil || len(combos) != 0 {
		t.Fatalf("combos = %v, %v", combos, err)
	}
	if settings, err := repos.ListSettings(ctx, s.Reader()); err != nil || len(settings) != 0 {
		t.Fatalf("settings = %v, %v", settings, err)
	}
}

func TestRepositoryValidationForOtherEntities(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t)})
	defer s.Close()
	repos := s.Repos()

	invalidNodes := []ProviderNode{
		{ID: "", Kind: "k", Metadata: `{}`},
		{ID: "n", Kind: "", Metadata: `{}`},
		{ID: "n", Kind: "k", BaseURL: "ftp://example", Metadata: `{}`},
		{ID: "n", Kind: "k", BaseURL: "https://user:pass@example/v1", Metadata: `{}`},
		{ID: "n", Kind: "k", BaseURL: "https:///v1", Metadata: `{}`},
		{ID: "n", Kind: "k", Metadata: `{"refresh_token":"x"}`},
	}
	for _, n := range invalidNodes {
		err := s.Write(ctx, func(tx *sql.Tx) error { return repos.CreateProviderNode(ctx, tx, n) })
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("node %+v accepted: %v", n, err)
		}
	}

	invalidAliases := []Alias{
		{Name: "", TargetModel: "m"},
		{Name: "a", TargetModel: ""},
		{Name: "a", TargetModel: "m", Protocol: "responses"},
		{Name: "a b", TargetModel: "m"},
	}
	for _, a := range invalidAliases {
		err := s.Write(ctx, func(tx *sql.Tx) error { return repos.CreateAlias(ctx, tx, a) })
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("alias %+v accepted: %v", a, err)
		}
	}

	invalidCombos := []Combo{
		{Name: "c"},
		{Name: "c", Targets: []string{"a", "a"}},
		{Name: "c", Targets: []string{""}},
		{Name: "c", Targets: []string{"a b"}},
	}
	for _, c := range invalidCombos {
		err := s.Write(ctx, func(tx *sql.Tx) error { return repos.CreateCombo(ctx, tx, c) })
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("combo %+v accepted: %v", c, err)
		}
	}

	invalidSettings := []Setting{
		{Key: "", Value: `{}`},
		{Key: "k", Value: ""},
		{Key: "k", Value: "not json"},
		{Key: "k", Value: `{} {}`},
	}
	for _, st := range invalidSettings {
		err := s.Write(ctx, func(tx *sql.Tx) error { return repos.CreateSetting(ctx, tx, st) })
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("setting %+v accepted: %v", st, err)
		}
	}
}

func TestEqualIgnoresTimestampsAndDetectsChanges(t *testing.T) {
	s := openMigrated(t, Options{Path: newPath(t), Keyring: map[string][]byte{"k1": testKey()}})
	defer s.Close()
	base := testConnection(t, s)
	other := base
	other.CreatedAt, other.UpdatedAt = "2020-01-01T00:00:00Z", "2021-01-01T00:00:00Z"
	if !base.Equal(other) {
		t.Fatal("timestamps changed equality")
	}
	changed := base
	changed.Priority = 11
	if base.Equal(changed) {
		t.Fatal("priority change not detected")
	}
	changed = base
	changed.Models = []ConnectionModel{{Model: "fixture/a", UpstreamModel: "a", Enabled: true}}
	if base.Equal(changed) {
		t.Fatal("model change not detected")
	}
	changed = base
	changed.Secret.Ciphertext = append([]byte(nil), base.Secret.Ciphertext...)
	changed.Secret.Ciphertext[0] ^= 0xff
	if base.Equal(changed) {
		t.Fatal("secret change not detected")
	}
}
