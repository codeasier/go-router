// Package codexauth binds static operator OAuth credentials to two independent
// Codex Responses lanes. Model selection and the durable inference fence belong
// to the caller (normally codexflight).
package codexauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"time"

	"github.com/codeasier/go-router/internal/oauthconnection"
)

type LaneID string

const (
	Primary LaneID = "codex"
	Backup  LaneID = "codex-backup"
)

const (
	refreshLead = 10 * time.Minute
	refreshAge  = 8 * 24 * time.Hour
	fileLimit   = 256 << 10
)

var (
	ErrConfiguration = errors.New("invalid or unavailable Codex OAuth configuration")
	ErrUnsupported   = errors.New("Codex OAuth file storage requires Linux or macOS")
	ErrLaneExists    = errors.New("Codex OAuth lane already exists")
)

type privateDirectory struct {
	*os.File
	root *os.Root
}

func (d *privateDirectory) Close() error {
	return errors.Join(d.File.Close(), d.root.Close())
}

type Store struct {
	path     string
	identity os.FileInfo
	lanes    map[LaneID]Lane
}

// Lane is a fixed, operator-selected account binding. It is safe to copy.
type Lane struct {
	key     oauthconnection.Key
	manager *oauthconnection.Manager
	store   *laneStore
}

func (*Store) String() string   { return "[Codex OAuth store]" }
func (*Store) GoString() string { return "[Codex OAuth store]" }
func (Lane) String() string     { return "[Codex OAuth lane]" }
func (Lane) GoString() string   { return "[Codex OAuth lane]" }

// Open reads the fixed lane files in an existing private directory. A
// missing lane is not configured. Open neither authorizes nor refreshes tokens.
func Open(directory string) (*Store, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir, err := openDirectory(ctx, directory, nil)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	identity, err := dir.Stat()
	if err != nil {
		return nil, ErrConfiguration
	}
	s := &Store{path: directory, identity: identity, lanes: make(map[LaneID]Lane, 2)}
	var previous diskRecord
	for _, id := range [...]LaneID{Primary, Backup} {
		name := string(id) + ".json"
		r, err := readRecord(dir, name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || r.RefreshToken == previous.RefreshToken {
			return nil, ErrConfiguration
		}
		previous = r
		account := sha256.Sum256([]byte(r.AccountID))
		key := oauthconnection.Key{Provider: string(id), Account: "cx_" + hex.EncodeToString(account[:]), Connection: "operator"}
		ls := &laneStore{owner: s, key: key, accountID: r.AccountID, name: name}
		manager, err := oauthconnection.New(key.Provider, ls, ls.exchange, time.Now, refreshLead)
		if err != nil {
			return nil, ErrConfiguration
		}
		s.lanes[id] = Lane{key: key, manager: manager, store: ls}
	}
	if len(s.lanes) == 0 {
		return nil, ErrConfiguration
	}
	return s, nil
}

func (s *Store) Lane(id LaneID) (Lane, error) {
	if s != nil {
		if lane, ok := s.lanes[id]; ok {
			return lane, nil
		}
	}
	return Lane{}, oauthconnection.ErrUnavailable
}

func (l Lane) Key() oauthconnection.Key          { return l.key }
func (l Lane) Manager() *oauthconnection.Manager { return l.manager }

// expiry is an operator-provided or issuer-provided timestamp, never inferred
// from an unsigned JWT claim. Provisioning leaves the state fields unset.
type diskRecord struct {
	AccountID      string     `json:"account_id"`
	AccessToken    string     `json:"access_token,omitempty"`
	RefreshToken   string     `json:"refresh_token"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	LastRefresh    *time.Time `json:"last_refresh,omitempty"`
	Revision       uint64     `json:"revision,omitempty"`
	RefreshPending bool       `json:"refresh_pending,omitempty"`
}

func accountIDOK(s string) bool {
	if len(s) == 0 || len(s) > 256 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func readRecord(dir *privateDirectory, name string) (diskRecord, error) {
	data, err := readPrivate(dir, name)
	if err != nil {
		return diskRecord{}, err
	}
	defer clear(data)
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	var r diskRecord
	if d.Decode(&r) != nil || d.Decode(new(json.RawMessage)) != io.EOF || !accountIDOK(r.AccountID) ||
		(r.AccessToken == "") != (r.ExpiresAt == nil) || r.ExpiresAt != nil && r.ExpiresAt.IsZero() ||
		r.LastRefresh != nil && r.LastRefresh.IsZero() || r.RefreshPending && r.Revision < 2 {
		return diskRecord{}, ErrConfiguration
	}
	if r.Revision == 0 {
		r.Revision = 1
	}
	if _, err := r.credentials(oauthconnection.Key{}); err != nil {
		return diskRecord{}, ErrConfiguration
	}
	return r, nil
}

func (r diskRecord) credentials(k oauthconnection.Key) (oauthconnection.Credentials, error) {
	refresh, err := oauthconnection.NewSecret(r.RefreshToken)
	if err != nil {
		return oauthconnection.Credentials{}, err
	}
	c := oauthconnection.Credentials{Key: k, Refresh: refresh}
	if r.AccessToken != "" {
		c.Access, err = oauthconnection.NewSecret(r.AccessToken)
		if err != nil {
			return oauthconnection.Credentials{}, err
		}
		c.ExpiresAt = *r.ExpiresAt
		// Manager subtracts refreshLead from this deadline. When last_refresh
		// is known, also cause an exchange when it reaches the age limit.
		if r.LastRefresh != nil {
			c.ExpiresAt = earlier(c.ExpiresAt, r.LastRefresh.Add(refreshAge+refreshLead))
		}
	}
	return c, nil
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

type laneStore struct {
	owner           *Store
	key             oauthconnection.Key
	accountID, name string
}

var _ oauthconnection.Store = (*laneStore)(nil)

func (s *laneStore) open(ctx context.Context, k oauthconnection.Key) (*privateDirectory, diskRecord, error) {
	if k != s.key {
		return nil, diskRecord{}, oauthconnection.ErrBinding
	}
	dir, err := openDirectory(ctx, s.owner.path, s.owner.identity)
	if err != nil {
		return nil, diskRecord{}, err
	}
	r, err := readRecord(dir, s.name)
	if err != nil || r.AccountID != s.accountID || ctx.Err() != nil {
		_ = dir.Close()
		if ctx.Err() != nil {
			return nil, diskRecord{}, ctx.Err()
		}
		return nil, diskRecord{}, ErrConfiguration
	}
	return dir, r, nil
}

func (s *laneStore) Load(ctx context.Context, k oauthconnection.Key) (oauthconnection.Record, error) {
	dir, r, err := s.open(ctx, k)
	if err != nil {
		return oauthconnection.Record{}, err
	}
	defer dir.Close()
	c, err := r.credentials(k)
	if err != nil {
		return oauthconnection.Record{}, err
	}
	return oauthconnection.Record{Credentials: c, Revision: r.Revision, Active: true, Pending: r.RefreshPending}, nil
}

func (s *laneStore) Claim(ctx context.Context, k oauthconnection.Key, prev uint64) (uint64, error) {
	dir, r, err := s.open(ctx, k)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	if r.Revision != prev || r.RefreshPending || prev >= math.MaxUint64-1 {
		return 0, oauthconnection.ErrReconcile
	}
	r.Revision++
	r.RefreshPending = true
	if err := writePrivate(ctx, dir, s.name, r, false); err != nil {
		return 0, err
	}
	return r.Revision, nil
}

func (s *laneStore) Commit(ctx context.Context, k oauthconnection.Key, claim uint64, c oauthconnection.Credentials) error {
	if c.Key != k || c.Access.Reveal() == "" || c.Refresh.Reveal() == "" || c.ExpiresAt.IsZero() {
		return oauthconnection.ErrBinding
	}
	dir, r, err := s.open(ctx, k)
	if err != nil {
		return err
	}
	defer dir.Close()
	if r.Revision != claim || !r.RefreshPending || claim == math.MaxUint64 {
		return oauthconnection.ErrReconcile
	}
	now, expiry := time.Now().UTC(), c.ExpiresAt.UTC()
	r.AccessToken, r.RefreshToken = c.Access.Reveal(), c.Refresh.Reveal()
	r.ExpiresAt, r.LastRefresh = &expiry, &now
	r.Revision++
	r.RefreshPending = false
	return writePrivate(ctx, dir, s.name, r, false)
}

// Invalidate only the credential confirmed rejected by the provider. Any
// concurrent refresh wins. The next request may refresh; this never resends.
func (s *laneStore) invalidate(ctx context.Context, k oauthconnection.Key, rejected oauthconnection.Record) error {
	dir, r, err := s.open(ctx, k)
	if err != nil {
		return err
	}
	defer dir.Close()
	if r.RefreshPending || r.Revision != rejected.Revision || r.AccessToken != rejected.Access.Reveal() || r.Revision >= math.MaxUint64-2 {
		return oauthconnection.ErrReconcile
	}
	r.AccessToken, r.ExpiresAt = "", nil
	r.Revision++
	return writePrivate(ctx, dir, s.name, r, false)
}
