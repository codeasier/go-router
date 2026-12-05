package ratelimit

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/observability"
)

const requestID = "0123456789abcdef0123456789abcdef"

// clock is a monotonic stand-in for time.Now.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestLimiter(t *testing.T, rate float64, burst int) (*Limiter, *clock) {
	t.Helper()
	l, err := New(rate, burst)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{now: time.Unix(1_700_000_000, 0)}
	l.now = c.Now
	l.last = c.Now()
	return l, c
}

func TestNewRejectsAMalformedConfiguration(t *testing.T) {
	for name, tc := range map[string]struct {
		rate  float64
		burst int
		want  error
	}{
		"zero rate":       {0, 1, ErrInvalidRate},
		"negative rate":   {-1, 1, ErrInvalidRate},
		"nan rate":        {math.NaN(), 1, ErrInvalidRate},
		"infinite rate":   {math.Inf(1), 1, ErrInvalidRate},
		"absurd rate":     {MaxRate + 1, 1, ErrInvalidRate},
		"zero burst":      {1, 0, ErrInvalidBurst},
		"negative burst":  {1, -1, ErrInvalidBurst},
		"absurd burst":    {1, MaxBurst + 1, ErrInvalidBurst},
		"boundary rate":   {MaxRate, MaxBurst, nil},
		"smallest usable": {0.5, 1, nil},
	} {
		t.Run(name, func(t *testing.T) {
			l, err := New(tc.rate, tc.burst)
			if tc.want == nil {
				if err != nil || l == nil {
					t.Fatalf("New(%v, %d) = %v, %v", tc.rate, tc.burst, l, err)
				}
				return
			}
			if err != tc.want || l != nil {
				t.Fatalf("New(%v, %d) = %v, %v, want %v", tc.rate, tc.burst, l, err, tc.want)
			}
		})
	}
}

func TestBucketStartsFullAndRefillsAtTheConfiguredRate(t *testing.T) {
	l, c := newTestLimiter(t, 2, 3)
	for i := 0; i < 3; i++ {
		if allowed, _ := l.Allow(); !allowed {
			t.Fatalf("request %d refused inside the burst", i)
		}
	}
	allowed, wait := l.Allow()
	if allowed || wait != 500*time.Millisecond {
		t.Fatalf("exhausted bucket = %v, %v, want false, 500ms", allowed, wait)
	}
	// Half a second of refill is exactly one token at two per second.
	c.Advance(500 * time.Millisecond)
	if allowed, _ := l.Allow(); !allowed {
		t.Fatal("refilled token was refused")
	}
	if allowed, _ := l.Allow(); allowed {
		t.Fatal("an empty bucket allowed a second request")
	}
	// Refill never exceeds the burst capacity.
	c.Advance(time.Hour)
	for i := 0; i < 3; i++ {
		if allowed, _ := l.Allow(); !allowed {
			t.Fatalf("request %d refused after a long idle period", i)
		}
	}
	if allowed, _ := l.Allow(); allowed {
		t.Fatal("burst capacity was exceeded after a long idle period")
	}
}

func TestWaitIsAtLeastOneSecondAndRoundsUp(t *testing.T) {
	l, _ := newTestLimiter(t, 0.25, 1)
	if allowed, _ := l.Allow(); !allowed {
		t.Fatal("first request refused")
	}
	// One token at 0.25 per second takes four seconds.
	allowed, wait := l.Allow()
	if allowed || wait != 4*time.Second {
		t.Fatalf("wait = %v, want 4s", wait)
	}
	if got := retryAfterSeconds(wait); got != 4 {
		t.Fatalf("Retry-After = %d, want 4", got)
	}
	if got := retryAfterSeconds(time.Millisecond); got != 1 {
		t.Fatalf("Retry-After for a sub-second wait = %d, want 1", got)
	}
	if got := retryAfterSeconds(1500 * time.Millisecond); got != 2 {
		t.Fatalf("Retry-After must round up = %d, want 2", got)
	}
}

func TestAllowIsSafeUnderConcurrency(t *testing.T) {
	l, _ := newTestLimiter(t, 1, 50)
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := l.Allow(); ok {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != 50 {
		t.Fatalf("allowed = %d, want exactly the burst of 50", allowed)
	}
}

func TestWrapRefusesWithAFixedIdentifiedEnvelope(t *testing.T) {
	l, _ := newTestLimiter(t, 1, 1)
	called := 0
	handler := l.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	}), nil)

	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)))
	if first.Code != http.StatusOK || called != 1 {
		t.Fatalf("first request = %d, called = %d", first.Code, called)
	}

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	r = r.WithContext(observability.WithRequestID(r.Context(), requestID))
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, r)
	if second.Code != http.StatusTooManyRequests || called != 1 {
		t.Fatalf("second request = %d, called = %d, want 429 and no handler call", second.Code, called)
	}
	if second.Header().Get("Retry-After") != "1" || second.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers = %v", second.Header())
	}
	if second.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("content type = %q", second.Header().Get("Content-Type"))
	}
	// A refused upload is closed rather than drained.
	if second.Header().Get("Connection") != "close" {
		t.Fatalf("connection = %q, want close", second.Header().Get("Connection"))
	}
	var envelope struct {
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("unreadable envelope %q: %v", second.Body.String(), err)
	}
	if envelope.Error["message"] != "rate limit exceeded" || envelope.Error["request_id"] != requestID {
		t.Fatalf("envelope = %v", envelope.Error)
	}
	if strings.Contains(second.Body.String(), "/v1/chat/completions") {
		t.Fatalf("refusal echoed the path: %s", second.Body.String())
	}

	// Without an identifier the envelope gains no member.
	third := httptest.NewRecorder()
	handler.ServeHTTP(third, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var bare struct {
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal(third.Body.Bytes(), &bare); err != nil {
		t.Fatalf("unreadable envelope %q: %v", third.Body.String(), err)
	}
	if _, present := bare.Error["request_id"]; present {
		t.Fatalf("unidentified envelope gained a member: %s", third.Body.String())
	}
}

func TestExemptRoutesNeverSpendAToken(t *testing.T) {
	l, _ := newTestLimiter(t, 1, 1)
	called := 0
	handler := l.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	}), func(path string) bool { return path == "/healthz" || path == "/readyz" })

	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("probe %d = %d", i, w.Code)
		}
	}
	if called != 5 {
		t.Fatalf("probes served = %d, want 5", called)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if w.Code != http.StatusOK || called != 6 {
		t.Fatalf("first inference request = %d, called = %d", w.Code, called)
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if w.Code != http.StatusTooManyRequests || called != 6 {
		t.Fatalf("second inference request = %d, called = %d", w.Code, called)
	}
}

func TestNilLimiterLeavesTheHandlerUnchanged(t *testing.T) {
	var l *Limiter
	called := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	})
	handler := l.Wrap(next, nil)
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("request %d = %d", i, w.Code)
		}
	}
	if called != 3 {
		t.Fatalf("served = %d, want 3", called)
	}
	if allowed, wait := l.Allow(); !allowed || wait != 0 {
		t.Fatalf("nil limiter = %v, %v, want true, 0", allowed, wait)
	}
}
