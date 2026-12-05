package ingress

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeasier/go-router/internal/observability"
)

const (
	keyOne = "ingress-fixture-key-one-0123456789abcdef"
	keyTwo = "ingress-fixture-key-two-0123456789abcdef"
)

func TestNewValidatesTheKeySet(t *testing.T) {
	if _, err := New(nil); err != ErrNoKeys {
		t.Fatalf("empty set = %v, want ErrNoKeys", err)
	}
	if _, err := New([]string{}); err != ErrNoKeys {
		t.Fatalf("empty slice = %v, want ErrNoKeys", err)
	}
	for _, key := range []string{
		"short",
		strings.Repeat("a", MinKeyLength-1),
		strings.Repeat("a", MaxKeyLength+1),
		"has spaces in it and is long enough to pass length",
		"has\nnewline-in-it-and-is-long-enough-to-pass",
		strings.Repeat("a", MinKeyLength) + "é",
	} {
		if _, err := New([]string{key}); err != ErrInvalidKey {
			t.Fatalf("key of length %d = %v, want ErrInvalidKey", len(key), err)
		}
	}
	if _, err := New([]string{keyOne, keyOne}); err == nil {
		t.Fatal("duplicate keys accepted")
	}
	many := make([]string, 0, MaxKeys+1)
	for i := range MaxKeys + 1 {
		many = append(many, strings.Repeat("k", MinKeyLength-4)+string(rune('a'+i%26))+string(rune('a'+i/26))+"-0123456789")
	}
	if _, err := New(many); err == nil {
		t.Fatal("an unbounded key set was accepted")
	}
	a, err := New([]string{keyOne, keyTwo})
	if err != nil {
		t.Fatal(err)
	}
	if a.Len() != 2 {
		t.Fatalf("Len = %d, want 2", a.Len())
	}
	for _, formatted := range []string{a.String(), a.GoString(), strings.TrimSpace(strings.Join([]string{a.String(), a.GoString()}, " "))} {
		if strings.Contains(formatted, keyOne) || strings.Contains(formatted, keyTwo) || !strings.Contains(formatted, "redacted") {
			t.Fatalf("formatted authenticator leaked or lost its redaction: %q", formatted)
		}
	}
	var nilAuth *Authenticator
	if nilAuth.Len() != 0 || nilAuth.String() == "" {
		t.Fatal("a nil authenticator must report no keys and still redact")
	}
}

func TestWrapRefusesEveryUnauthorizedShape(t *testing.T) {
	a, err := New([]string{keyOne, keyTwo})
	if err != nil {
		t.Fatal(err)
	}
	called := 0
	handler := a.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	}))

	for name, build := range map[string]func() *http.Request{
		"no header": func() *http.Request {
			return httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		},
		"empty header": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
			r.Header.Set("Authorization", "")
			return r
		},
		"wrong scheme": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
			r.Header.Set("Authorization", "Basic "+keyOne)
			return r
		},
		"token scheme": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
			r.Header.Set("Authorization", "Token "+keyOne)
			return r
		},
		"empty token": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
			r.Header.Set("Authorization", "Bearer ")
			return r
		},
		"unknown key": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
			r.Header.Set("Authorization", "Bearer "+strings.Repeat("z", MinKeyLength))
			return r
		},
		"query credential": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/chat/completions?api_key="+keyOne, strings.NewReader("{}"))
			return r
		},
		"cookie credential": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
			r.Header.Set("Cookie", "api_key="+keyOne)
			return r
		},
		"duplicate headers": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
			r.Header.Add("Authorization", "Bearer "+keyOne)
			r.Header.Add("Authorization", "Bearer "+keyTwo)
			return r
		},
		"over-long token": func() *http.Request {
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
			r.Header.Set("Authorization", "Bearer "+strings.Repeat("z", MaxKeyLength+1))
			return r
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, build())
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", w.Code)
			}
			if called != 0 {
				t.Fatal("an unauthorized request reached the handler")
			}
			if got := w.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Fatalf("WWW-Authenticate = %q", got)
			}
			if got := w.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q", got)
			}
			if got := w.Header().Get("Content-Type"); got != "application/json" {
				t.Fatalf("Content-Type = %q", got)
			}
			body := w.Body.String()
			var envelope struct {
				Error map[string]string `json:"error"`
			}
			if err := json.Unmarshal([]byte(body), &envelope); err != nil {
				t.Fatalf("unreadable envelope %q: %v", body, err)
			}
			if envelope.Error["message"] != "unauthorized" {
				t.Fatalf("message = %q", envelope.Error["message"])
			}
			if _, present := envelope.Error["request_id"]; present {
				t.Fatal("a refusal without an allocated identifier carried request_id")
			}
			for _, secret := range []string{keyOne, keyTwo, "/v1/chat/completions", "api_key"} {
				if strings.Contains(body, secret) {
					t.Fatalf("refusal echoed %q: %s", secret, body)
				}
			}
		})
	}
}

func TestWrapAcceptsEveryConfiguredKeyAndSchemeCase(t *testing.T) {
	a, err := New([]string{keyOne, keyTwo})
	if err != nil {
		t.Fatal(err)
	}
	called := 0
	handler := a.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		if got := r.Header.Get("Authorization"); got == "" {
			t.Error("the authorized request lost its credential before the handler")
		}
		w.WriteHeader(http.StatusOK)
	}))
	for _, header := range []string{"Bearer " + keyOne, "bearer " + keyTwo, "BEARER " + keyOne} {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
		r.Header.Set("Authorization", header)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("authorized request with %q returned %d", header, w.Code)
		}
	}
	if called != 3 {
		t.Fatalf("handler calls = %d, want 3", called)
	}
}

func TestProbeRoutesStayUnauthenticated(t *testing.T) {
	a, err := New([]string{keyOne})
	if err != nil {
		t.Fatal(err)
	}
	called := 0
	handler := a.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	}))
	for _, path := range []string{"/healthz", "/readyz"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusOK || w.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("probe %s returned %d %q", path, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}
	if called != 2 {
		t.Fatalf("probe calls = %d, want 2", called)
	}
	// A probe-shaped path with a different method is still a probe path.
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", "/readyz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("probe path with another method returned %d", w.Code)
	}
}

func TestRefusalCarriesTheAllocatedRequestID(t *testing.T) {
	a, err := New([]string{keyOne})
	if err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef0123456789abcdef"
	handler := a.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("an unauthorized request reached the handler")
	}))
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r = r.WithContext(observability.WithRequestID(context.Background(), id))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", w.Code)
	}
	var envelope struct {
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Error["request_id"] != id {
		t.Fatalf("request_id = %q, want %q", envelope.Error["request_id"], id)
	}
}

func TestRejectedUploadIsClosed(t *testing.T) {
	a, err := New([]string{keyOne})
	if err != nil {
		t.Fatal(err)
	}
	handler := a.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("an unauthorized request reached the handler")
	}))
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(strings.Repeat("x", 64)))
	r.ContentLength = 64
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Header().Get("Connection") != "close" {
		t.Fatalf("Connection = %q, want close", w.Header().Get("Connection"))
	}
	// A bodiless request must not claim a close.
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/v1/models", nil))
	if w.Header().Get("Connection") != "" {
		t.Fatalf("Connection = %q, want empty", w.Header().Get("Connection"))
	}
}

func TestNilAuthenticatorIsUnchangedBehaviour(t *testing.T) {
	var a *Authenticator
	called := 0
	handler := a.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusTeapot)
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", nil))
	if w.Code != http.StatusTeapot || called != 1 {
		t.Fatalf("a nil authenticator changed behaviour: %d %d", w.Code, called)
	}
}
