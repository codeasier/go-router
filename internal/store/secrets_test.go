package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testKey() []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return key
}

func TestSealOpenRoundTrip(t *testing.T) {
	key := testKey()
	plaintext := []byte("store-plaintext-not-a-real-secret")
	sealed, err := Seal("k1", key, plaintext)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if err := sealed.Valid(); err != nil {
		t.Fatalf("valid: %v", err)
	}
	if bytes.Contains(sealed.Ciphertext, plaintext) {
		t.Fatal("ciphertext contains plaintext")
	}
	opened, err := sealed.Open(key)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !bytes.Equal(opened, plaintext) {
		t.Fatalf("opened = %q", opened)
	}
}

func TestSealRejectsBadInput(t *testing.T) {
	key := testKey()
	if _, err := Seal("", key, []byte("x")); !errors.Is(err, ErrSecretKey) {
		t.Fatalf("empty key id = %v", err)
	}
	if _, err := Seal("k1", key[:16], []byte("x")); !errors.Is(err, ErrSecretKey) {
		t.Fatalf("short key = %v", err)
	}
	if _, err := Seal("k1", key, nil); !errors.Is(err, ErrSealedSecret) {
		t.Fatalf("empty plaintext = %v", err)
	}
	if _, err := Seal("k1", key, make([]byte, maxSecretBytes+1)); !errors.Is(err, ErrSealedSecret) {
		t.Fatalf("oversized plaintext = %v", err)
	}
}

func TestOpenRejectsWrongKeyTamperingAndRebinding(t *testing.T) {
	key := testKey()
	sealed, err := Seal("k1", key, []byte("payload"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	wrong := testKey()
	wrong[0] ^= 0xff
	if _, err := sealed.Open(wrong); !errors.Is(err, ErrSealedSecret) {
		t.Fatalf("wrong key = %v", err)
	}

	tampered := sealed
	tampered.Ciphertext = append([]byte(nil), sealed.Ciphertext...)
	tampered.Ciphertext[len(tampered.Ciphertext)-1] ^= 0x01
	if _, err := tampered.Open(key); !errors.Is(err, ErrSealedSecret) {
		t.Fatalf("tampered ciphertext = %v", err)
	}

	rebound := sealed
	rebound.KeyID = "k2"
	if _, err := rebound.Open(key); !errors.Is(err, ErrSealedSecret) {
		t.Fatalf("rebound key id = %v", err)
	}

	unknownAlg := sealed
	unknownAlg.Alg = "aes-256-cbc"
	if _, err := unknownAlg.Open(key); !errors.Is(err, ErrSealedSecret) {
		t.Fatalf("unknown algorithm = %v", err)
	}

	if _, err := (SealedSecret{}).Open(key); !errors.Is(err, ErrSealedSecret) {
		t.Fatalf("empty sealed secret = %v", err)
	}
}

func TestStoreKeyring(t *testing.T) {
	ctx := context.Background()
	keyring := map[string][]byte{"k1": testKey()}
	s := openMigrated(t, Options{Path: newPath(t), Keyring: keyring})
	defer s.Close()

	sealed, err := s.SealSecret("k1", []byte("payload"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	opened, err := s.OpenSecret(sealed)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if string(opened) != "payload" {
		t.Fatalf("opened = %q", opened)
	}
	if _, err := s.SealSecret("missing", []byte("payload")); !errors.Is(err, ErrSecretKey) {
		t.Fatalf("unknown key id = %v", err)
	}

	// The store copies the keyring: later caller mutation must not matter.
	keyring["k1"][0] ^= 0xff
	if _, err := s.OpenSecret(sealed); err != nil {
		t.Fatalf("keyring was not copied: %v", err)
	}
	_ = ctx
}

func TestValidateSecretFreeJSON(t *testing.T) {
	rejected := []string{
		`{"api_key":"x"}`,
		`{"API-KEY":"x"}`,
		`{"nested":{"refresh_token":"x"}}`,
		`{"list":[{"password":"x"}]}`,
		`{"Authorization":"Bearer x"}`,
		`{"session_key":"x"}`,
		`{"credential":"x"}`,
	}
	for _, raw := range rejected {
		if err := ValidateSecretFreeJSON([]byte(raw)); !errors.Is(err, ErrSecretFreeJSON) {
			t.Fatalf("%s accepted: %v", raw, err)
		}
	}
	accepted := []string{
		`{}`,
		`{"region":"cn","priority":3,"models":["a","b"]}`,
		`{"nested":{"note":"tokenizer is not a credential"}}`,
	}
	for _, raw := range accepted {
		if err := ValidateSecretFreeJSON([]byte(raw)); err != nil {
			t.Fatalf("%s rejected: %v", raw, err)
		}
	}
	for _, raw := range []string{`not json`, `[]`, `"text"`, `{} {}`} {
		if err := ValidateSecretFreeJSON([]byte(raw)); err == nil {
			t.Fatalf("%s accepted as a secret-free object", raw)
		}
	}
}

func TestSchemaHasNoPlaintextSecretColumns(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t)})
	defer s.Close()

	allowed := map[string]bool{
		"credential_ref":    true,
		"secret_alg":        true,
		"secret_key_id":     true,
		"secret_ciphertext": true,
		"input_tokens":      true,
		"output_tokens":     true,
		"total_tokens":      true,
	}
	rows, err := s.reader.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table: %v", err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if len(tables) == 0 {
		t.Fatal("no tables found")
	}
	for _, table := range tables {
		columns, err := s.reader.QueryContext(ctx, "PRAGMA table_info("+table+")")
		if err != nil {
			t.Fatalf("table_info(%s): %v", table, err)
		}
		for columns.Next() {
			var (
				cid        int
				name       string
				columnType string
				notNull    int
				defaultVal sql.NullString
				primaryKey int
			)
			if err := columns.Scan(&cid, &name, &columnType, &notNull, &defaultVal, &primaryKey); err != nil {
				t.Fatalf("scan column: %v", err)
			}
			if !secretishKey(name) {
				continue
			}
			if !allowed[name] {
				t.Fatalf("table %s has secret-shaped column %s", table, name)
			}
		}
		columns.Close()
	}
}

func TestConnectionSecretColumnsAreSealed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "go-router.db")
	s := openMigrated(t, Options{Path: path, Keyring: map[string][]byte{"k1": testKey()}})

	plaintext := "store-plaintext-super-secret-value"
	sealed, err := s.SealSecret("k1", []byte(plaintext))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	metadata := `{"region":"cn","note":"no credentials here"}`
	if err := ValidateSecretFreeJSON([]byte(metadata)); err != nil {
		t.Fatalf("metadata: %v", err)
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO connections (id, provider, auth_type, display_name, account_identity, priority, enabled,
			 credential_ref, secret_alg, secret_key_id, secret_ciphertext, metadata, created_at, updated_at)
			 VALUES ('c1', 'fixture', 'api_key', 'Fixture', 'acct-1', 10, 1, '', ?, ?, ?, ?, ?, ?)`,
			sealed.Alg, sealed.KeyID, sealed.Ciphertext, metadata, now(), now())
		return err
	}); err != nil {
		t.Fatalf("insert connection: %v", err)
	}

	var (
		alg        string
		keyID      string
		ciphertext []byte
		storedMeta string
	)
	if err := s.reader.QueryRowContext(ctx,
		`SELECT secret_alg, secret_key_id, secret_ciphertext, metadata FROM connections WHERE id = 'c1'`).
		Scan(&alg, &keyID, &ciphertext, &storedMeta); err != nil {
		t.Fatalf("read connection: %v", err)
	}
	if alg != SecretAlgAESGCM || keyID != "k1" {
		t.Fatalf("stored seal = %s/%s", alg, keyID)
	}
	opened, err := s.OpenSecret(SealedSecret{Alg: alg, KeyID: keyID, Ciphertext: ciphertext})
	if err != nil {
		t.Fatalf("open stored secret: %v", err)
	}
	if string(opened) != plaintext {
		t.Fatalf("opened = %q", opened)
	}
	if storedMeta != metadata {
		t.Fatalf("metadata = %q", storedMeta)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		if bytes.Contains(data, []byte(plaintext)) {
			t.Fatalf("file %s contains the plaintext secret", entry.Name())
		}
	}
}

func TestConnectionConstraints(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t), Keyring: map[string][]byte{"k1": testKey()}})
	defer s.Close()

	sealed, err := s.SealSecret("k1", []byte("payload"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	insert := func(query string, args ...any) error {
		return s.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, query, args...)
			return err
		})
	}

	const base = `INSERT INTO connections (id, provider, auth_type, credential_ref, secret_alg, secret_key_id, secret_ciphertext, metadata, created_at, updated_at) VALUES `

	if err := insert(base+`('c1','p','api_key','',?,'',NULL,'{}',?,?)`, SecretAlgAESGCM, now(), now()); err == nil {
		t.Fatal("half-populated seal triple accepted")
	}
	if err := insert(base+`('c2','p','api_key','','','',NULL,'{}',?,?)`, now(), now()); err == nil {
		t.Fatal("api_key connection without a credential accepted")
	}
	if err := insert(base+`('c3','p','basic','ref','','',NULL,'{}',?,?)`, now(), now()); err == nil {
		t.Fatal("unknown auth_type accepted")
	}
	if err := insert(base+`('c4','p','none','','','',NULL,'not json',?,?)`, now(), now()); err == nil {
		t.Fatal("invalid metadata JSON accepted")
	}
	if err := insert(base+`('c5','p','api_key','ref','','',NULL,'{}',?,?)`, now(), now()); err != nil {
		t.Fatalf("credential_ref connection rejected: %v", err)
	}
	if err := insert(base+`('c6','p','oauth','',?,?,?,'{}',?,?)`, sealed.Alg, sealed.KeyID, sealed.Ciphertext, now(), now()); err != nil {
		t.Fatalf("sealed connection rejected: %v", err)
	}
	if err := insert(base+`('c7','p','none','','','',NULL,'{}',?,?)`, now(), now()); err != nil {
		t.Fatalf("credential-free connection rejected: %v", err)
	}

	var count int
	if err := s.reader.QueryRowContext(ctx, `SELECT count(*) FROM connections`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 3 {
		t.Fatalf("accepted rows = %d, want 3", count)
	}
}

func TestDispatchRecordsAreAppendOnly(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t)})
	defer s.Close()

	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO dispatch_records (attempt_id, request_id, occurred_at, execution, complete, created_at)
			 VALUES ('a1', 'r1', ?, 'UNKNOWN', 0, ?)`, now(), now())
		return err
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE dispatch_records SET execution = 'EXECUTED' WHERE attempt_id = 'a1'`)
		return err
	}); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("update = %v, want append-only refusal", err)
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM dispatch_records WHERE attempt_id = 'a1'`)
		return err
	}); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("delete = %v, want append-only refusal", err)
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO dispatch_records (attempt_id, request_id, occurred_at, execution, created_at)
			 VALUES ('a2', 'r1', ?, 'MAYBE', ?)`, now(), now())
		return err
	}); err == nil {
		t.Fatal("unknown execution class accepted")
	}
	var execution string
	if err := s.reader.QueryRowContext(ctx, `SELECT execution FROM dispatch_records WHERE attempt_id = 'a1'`).Scan(&execution); err != nil {
		t.Fatalf("read: %v", err)
	}
	if execution != "UNKNOWN" {
		t.Fatalf("execution = %q, want UNKNOWN", execution)
	}
}

func TestUsageEventCountersRejectNegatives(t *testing.T) {
	ctx := context.Background()
	s := openMigrated(t, Options{Path: newPath(t)})
	defer s.Close()
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO usage_events (id, occurred_at, input_tokens, created_at) VALUES ('u1', ?, -1, ?)`, now(), now())
		return err
	}); err == nil {
		t.Fatal("negative token counter accepted")
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO usage_events (id, occurred_at, input_tokens, usage_source, created_at)
			 VALUES ('u2', ?, NULL, 'responses', ?)`, now(), now())
		return err
	}); err != nil {
		t.Fatalf("unknown counter rejected: %v", err)
	}
}
