package store

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// SecretAlgAESGCM is the only sealing algorithm this package accepts.
const SecretAlgAESGCM = "aes-256-gcm"

// maxSecretBytes bounds one sealed secret so a malformed caller cannot push
// unbounded ciphertext into the database.
const maxSecretBytes = 64 << 10

var (
	// ErrSecretKey means the key material is missing or the wrong size.
	ErrSecretKey = errors.New("store: invalid secret key")
	// ErrSealedSecret means a sealed secret is malformed or does not open.
	ErrSealedSecret = errors.New("store: invalid sealed secret")
	// ErrSecretFreeJSON means a JSON document carries a secret-shaped key.
	ErrSecretFreeJSON = errors.New("store: secret-shaped JSON key")
)

// SealedSecret is the only secret representation the schema accepts. The
// ciphertext is AES-256-GCM output bound to Alg and KeyID; plaintext never
// reaches a column, a log line or a query argument.
type SealedSecret struct {
	Alg        string
	KeyID      string
	Ciphertext []byte
}

// Valid reports whether the triple is internally consistent.
func (s SealedSecret) Valid() error {
	if s.Alg != SecretAlgAESGCM {
		return fmt.Errorf("%w: algorithm %q", ErrSealedSecret, s.Alg)
	}
	if s.KeyID == "" {
		return fmt.Errorf("%w: empty key id", ErrSealedSecret)
	}
	if len(s.Ciphertext) == 0 {
		return fmt.Errorf("%w: empty ciphertext", ErrSealedSecret)
	}
	if len(s.Ciphertext) > maxSecretBytes {
		return fmt.Errorf("%w: ciphertext of %d bytes", ErrSealedSecret, len(s.Ciphertext))
	}
	return nil
}

// Seal encrypts plaintext with a 32-byte key and binds the result to keyID so
// a ciphertext cannot be replayed under another key identity.
func Seal(keyID string, key, plaintext []byte) (SealedSecret, error) {
	if keyID == "" {
		return SealedSecret{}, fmt.Errorf("%w: empty key id", ErrSecretKey)
	}
	if len(key) != 32 {
		return SealedSecret{}, fmt.Errorf("%w: %d bytes, want 32", ErrSecretKey, len(key))
	}
	if len(plaintext) == 0 {
		return SealedSecret{}, fmt.Errorf("%w: empty plaintext", ErrSealedSecret)
	}
	if len(plaintext) > maxSecretBytes {
		return SealedSecret{}, fmt.Errorf("%w: plaintext of %d bytes", ErrSealedSecret, len(plaintext))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return SealedSecret{}, fmt.Errorf("store: cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return SealedSecret{}, fmt.Errorf("store: gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return SealedSecret{}, fmt.Errorf("store: nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, secretAAD(SecretAlgAESGCM, keyID))
	return SealedSecret{Alg: SecretAlgAESGCM, KeyID: keyID, Ciphertext: sealed}, nil
}

// Open decrypts a sealed secret. A wrong key, a tampered ciphertext or a
// changed KeyID all fail; none of them degrade to plaintext.
func (s SealedSecret) Open(key []byte) ([]byte, error) {
	if err := s.Valid(); err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("%w: %d bytes, want 32", ErrSecretKey, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("store: cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("store: gcm: %w", err)
	}
	if len(s.Ciphertext) < gcm.NonceSize() {
		return nil, fmt.Errorf("%w: ciphertext shorter than nonce", ErrSealedSecret)
	}
	nonce, body := s.Ciphertext[:gcm.NonceSize()], s.Ciphertext[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, body, secretAAD(s.Alg, s.KeyID))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSealedSecret, err)
	}
	return plaintext, nil
}

func secretAAD(alg, keyID string) []byte {
	return []byte(alg + "|" + keyID)
}

// SealSecret seals plaintext with a key from the store keyring.
func (s *Store) SealSecret(keyID string, plaintext []byte) (SealedSecret, error) {
	key, ok := s.keyring[keyID]
	if !ok {
		return SealedSecret{}, fmt.Errorf("%w: unknown key id %q", ErrSecretKey, keyID)
	}
	return Seal(keyID, key, plaintext)
}

// OpenSecret opens a sealed secret with a key from the store keyring.
func (s *Store) OpenSecret(sealed SealedSecret) ([]byte, error) {
	key, ok := s.keyring[sealed.KeyID]
	if !ok {
		return nil, fmt.Errorf("%w: unknown key id %q", ErrSecretKey, sealed.KeyID)
	}
	return sealed.Open(key)
}

// secretishKeyParts are the normalized substrings that mark a JSON key as a
// probable credential. The check is a guardrail for metadata documents, not a
// secret scanner: values are never inspected.
var secretishKeyParts = []string{
	"apikey",
	"authorization",
	"cookie",
	"credential",
	"passwd",
	"password",
	"privatekey",
	"secret",
	"sessionkey",
	"token",
}

func normalizeKey(key string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		if r == '_' || r == '-' || r == '.' || r == ' ' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func secretishKey(key string) bool {
	normalized := normalizeKey(key)
	for _, part := range secretishKeyParts {
		if strings.Contains(normalized, part) {
			return true
		}
	}
	return false
}

// SecretShapedKey reports whether a key name looks like a credential. Importers
// and repositories use it to drop or refuse such keys; it never inspects
// values.
func SecretShapedKey(key string) bool { return secretishKey(key) }

// ValidateSecretFreeJSON rejects a JSON object that carries a secret-shaped
// key at any depth. Repositories that write metadata or settings columns must
// call it before writing; the schema only guarantees the column is JSON.
func ValidateSecretFreeJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Errorf("store: not JSON: %w", err)
	}
	if dec.More() {
		return errors.New("store: trailing JSON content")
	}
	if _, ok := value.(map[string]any); !ok {
		return errors.New("store: document must be a JSON object")
	}
	return checkSecretFree(value, "")
}

func checkSecretFree(value any, path string) error {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			if secretishKey(key) {
				return fmt.Errorf("%w: %s", ErrSecretFreeJSON, childPath)
			}
			if err := checkSecretFree(child, childPath); err != nil {
				return err
			}
		}
	case []any:
		for i, child := range typed {
			if err := checkSecretFree(child, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}
