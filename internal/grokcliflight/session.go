package grokcliflight

import (
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

const sessionTurnMax = 5000
const sessionTurnTTL = 2 * time.Hour

// SessionTurns owns an optional bounded, in-memory continuity snapshot for
// trusted, already authorized handlers. Create one per embedding process.
// It owns no credentials or replay/memoization decisions.
type SessionTurns struct {
	nonce  [32]byte
	now    func() time.Time
	mu     sync.Mutex
	active map[string]struct{}
	turns  map[string]*list.Element
	order  list.List
}

type sessionEntry struct {
	id   string
	turn uint64
	at   time.Time
}

func NewSessionTurns() *SessionTurns {
	s := &SessionTurns{now: time.Now, active: make(map[string]struct{}), turns: make(map[string]*list.Element)}
	rand.Read(s.nonce[:])
	return s
}

// WithSessionTurns returns a new binding without changing the original
// handler or registering a route. Only the protocol's four continuity headers
// are added. It does not implement client, user, agent or device identity.
func (h *Handler) WithSessionTurns(s *SessionTurns) (*Handler, error) {
	if h == nil || h.newID == nil || s == nil || s.now == nil {
		return nil, ErrBinding
	}
	copy := *h
	copy.sessions = s
	return &copy, nil
}

func sessionHint(fields map[string]json.RawMessage) string {
	for _, k := range []string{"prompt_cache_key", "session_id", "conversation_id"} {
		var v string
		if json.Unmarshal(fields[k], &v) != nil {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" || len(v) > 256 {
			continue
		}
		safe := true
		for _, c := range v {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') || strings.ContainsRune("-_.:", c)) {
				safe = false
				break
			}
		}
		if safe {
			return v
		}
	}
	return ""
}

func uuid(b [16]byte) string {
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	s := hex.EncodeToString(b[:])
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

func requestID() string {
	var b [16]byte
	rand.Read(b[:])
	return uuid(b)
}

func (s *SessionTurns) session(scope, hint string) string {
	tuple, _ := json.Marshal([3]string{"grok-session:v1", scope, hint})
	mac := hmac.New(sha256.New, s.nonce[:])
	_, _ = mac.Write(tuple)
	return uuid([16]byte(mac.Sum(nil)[:16]))
}

// At most one in-flight attempt per scoped conversation. Reserve before
// journal/credential I/O, but do not consume a turn until ready to dispatch.
func (s *SessionTurns) reserve(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.active[id]; busy || len(s.active) >= sessionTurnMax {
		return false
	}
	s.active[id] = struct{}{}
	return true
}

func (s *SessionTurns) release(id string) {
	s.mu.Lock()
	delete(s.active, id)
	s.mu.Unlock()
}

func (s *SessionTurns) next(id string, fromInput uint64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if prev := s.turns[id]; prev != nil {
		entry := prev.Value.(sessionEntry)
		age := now.Sub(entry.at)
		if age >= 0 && age <= sessionTurnTTL {
			fromInput = max(fromInput, entry.turn+1)
		}
		s.order.Remove(prev)
		delete(s.turns, id)
	}
	if len(s.turns) >= sessionTurnMax {
		old := s.order.Front()
		delete(s.turns, old.Value.(sessionEntry).id)
		s.order.Remove(old)
	}
	s.turns[id] = s.order.PushBack(sessionEntry{id: id, turn: fromInput, at: now})
	return fromInput
}
