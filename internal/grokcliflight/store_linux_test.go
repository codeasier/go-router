//go:build linux

package grokcliflight

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeasier/go-router/internal/oauthconnection"
)

func TestEncryptedRotationBeforeSend(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if e := os.Chmod(dir, 0700); e != nil {
		t.Fatal(e)
	}
	fixtureKey := bytes.Repeat([]byte{0x5a}, 32)
	store, e := oauthconnection.InitializeFileStore(ctx, dir, fixtureKey)
	if errors.Is(e, oauthconnection.ErrFileStoreUnsupported) {
		t.Skip("use an owned TMPDIR on a supported local FS for encrypted-store test")
	}
	if e != nil {
		t.Fatal(e)
	}
	old := record(key).Credentials
	old.ExpiresAt = time.Now().Add(-time.Hour)
	old.Refresh, _ = oauthconnection.NewSecret("fixture-refresh")
	if e = store.Initialize(ctx, old); e != nil {
		t.Fatal(e)
	}
	next := record(key).Credentials
	next.Access, _ = oauthconnection.NewSecret("fixture-after")
	next.Refresh, _ = oauthconnection.NewSecret("fixture-rotated-refresh")
	j, _ := journal(t)
	read := func(ctx context.Context) oauthconnection.Record {
		again, err := oauthconnection.OpenFileStore(ctx, dir, fixtureKey)
		if err != nil {
			t.Error(err)
			return oauthconnection.Record{}
		}
		r, err := again.Load(ctx, key)
		if err != nil {
			t.Error(err)
		}
		return r
	}
	var exchangeCount, sends atomic.Int32
	m, e := oauthconnection.New(provider, store, func(ctx context.Context, k oauthconnection.Key, s oauthconnection.Secret) (oauthconnection.Credentials, error) {
		exchangeCount.Add(1)
		r := read(ctx)
		if k != key || s != old.Refresh || !r.Pending || r.Revision != 2 {
			t.Error("exchange not fenced")
		}
		if _, exists, err := j.Lookup("rotating"); !exists || err != nil {
			t.Error("no intent before refresh")
		}
		return next, nil
	}, time.Now, 0)
	if e != nil {
		t.Fatal(e)
	}
	h := bind(t, key, "grok-build", j, m, rt(func(req *http.Request) (*http.Response, error) {
		sends.Add(1)
		r := read(req.Context())
		if r.Pending || r.Revision != 3 || r.Access != next.Access || r.Refresh != next.Refresh || req.Header.Get("Authorization") != "Bearer fixture-after" {
			t.Error("send before rotation durable")
		}
		return response(200, "text/event-stream", io.NopCloser(strings.NewReader(terminal))), nil
	}))
	h.newID = func() string { return "rotating" }
	api := httptest.NewServer(h)
	defer api.Close()
	status, _, b := send(t, api.Client(), api.URL, []byte(input))
	if status != 200 || string(b) != finalJSON || exchangeCount.Load() != 1 || sends.Load() != 1 {
		t.Fatal(status)
	}
}
