//go:build linux

package oauthconnection

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func fileTestKey() []byte { return bytes.Repeat([]byte{0x29}, 32) }

func fileTestStore(t *testing.T) (*FileStore, string) {
	t.Helper()
	path := t.TempDir()
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := InitializeFileStore(t.Context(), path, fileTestKey())
	if errors.Is(err, ErrFileStoreUnsupported) {
		t.Skip("real FS tests require TMPDIR on ext, XFS, Btrfs or F2FS")
	}
	if err != nil {
		t.Fatal(err)
	}
	return s, path
}

func TestFileStorePersistenceRotationAndFence(t *testing.T) {
	s, path := fileTestStore(t)
	ctx := t.Context()
	k := testKey
	prev := creds(k, "disk-old", -time.Minute)
	next := creds(k, "disk-rotated", time.Hour)
	if err := s.Initialize(ctx, prev); err != nil {
		t.Fatal(err)
	}
	if err := s.Initialize(ctx, next); !errors.Is(err, ErrFileStoreConflict) {
		t.Fatal("refreshed creation overwrote record", err)
	}
	reopen := func() *FileStore {
		t.Helper()
		again, err := OpenFileStore(ctx, path, fileTestKey())
		if err != nil {
			t.Fatal(err)
		}
		return again
	}
	await := func(again *FileStore, want Credentials, revision uint64, pending bool) {
		t.Helper()
		got, err := again.Load(ctx, k)
		if err != nil || got.Key != k || got.Access != want.Access || got.Refresh != want.Refresh ||
			!got.ExpiresAt.Equal(want.ExpiresAt) || got.Revision != revision || got.Pending != pending || !got.Active {
			t.Fatalf("unexpected persisted state (revision %d, pending=%t, error=%v)", got.Revision, got.Pending, err)
		}
	}
	await(reopen(), prev, 1, false)
	if _, err := s.Claim(ctx, k, 7); !errors.Is(err, ErrFileStoreConflict) {
		t.Fatal("stale compare-and-swap", err)
	}
	if rev, err := s.Claim(ctx, k, 1); err != nil || rev != 2 {
		t.Fatal("cannot persist claim", err)
	}
	s = reopen()
	await(s, prev, 2, true)
	denied(t, mgr(t, s, noExchange), t.Context(), k, ErrReconcile)
	if _, err := s.Claim(ctx, k, 2); !errors.Is(err, ErrFileStoreConflict) {
		t.Fatal("existing pending fence was not enforced", err)
	}
	cross := next
	cross.Key.Account = "another"
	if err := s.Commit(ctx, k, 2, cross); !errors.Is(err, ErrBinding) {
		t.Fatal("cross-account commit was not rejected", err)
	}
	if err := s.Commit(ctx, k, 1, next); !errors.Is(err, ErrFileStoreConflict) {
		t.Fatal("stale commit was not rejected", err)
	}
	await(reopen(), prev, 2, true)
	if err := s.Commit(ctx, k, 2, next); err != nil {
		t.Fatal(err)
	}
	await(reopen(), next, 3, false)

	entries, err := os.ReadDir(path)
	if err != nil || len(entries) != 2 {
		t.Fatal("expected marker and one encrypted record")
	}
	for _, e := range entries {
		info, err := e.Info()
		b, re := os.ReadFile(filepath.Join(path, e.Name()))
		if err != nil || re != nil || info.Mode().Perm() != 0600 {
			t.Fatal("unsafe on-disk file")
		}
		for _, forbidden := range []string{k.Account, k.Provider, k.Connection, prev.Access.value, prev.Refresh.value, next.Access.value, next.Refresh.value} {
			if strings.Contains(e.Name(), forbidden) || bytes.Contains(b, []byte(forbidden)) {
				t.Fatal("plaintext credential or binding was persisted")
			}
		}
	}
	if strings.Contains(fmt.Sprintf("%#v", s), path) {
		t.Fatal("unsafe formatted file store")
	}
}

func TestFileStoreManagedRefreshSingleWinner(t *testing.T) {
	s, path := fileTestStore(t)
	k := testKey
	if err := s.Initialize(t.Context(), creds(k, "before-provider", -time.Minute)); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenFileStore(t.Context(), path, fileTestKey())
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	at, gate := make(chan struct{}), make(chan struct{})
	target := creds(k, "next-provider", time.Hour)
	x := func(ctx context.Context, _ Key, _ Secret) (Credentials, error) {
		if n.Add(1) != 1 {
			return Credentials{}, privateErr
		}
		close(at)
		select {
		case <-ctx.Done():
			return Credentials{}, ctx.Err()
		case <-gate:
			return target, nil
		}
	}
	m1, m2 := mgr(t, s, x), mgr(t, s2, x)
	res := make(chan error, 1)
	go func() {
		access, err := m1.Access(t.Context(), k)
		if err == nil && access != target.Access {
			err = errors.New("manager adopted wrong credentials")
		}
		res <- err
	}()
	select {
	case <-at:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh never started")
	}
	denied(t, m2, t.Context(), k, ErrReconcile)
	close(gate)
	if err := <-res; err != nil || n.Load() != 1 {
		t.Fatal("expected one durable refresh", err)
	}
	if tok, err := m2.Access(t.Context(), k); err != nil || tok != target.Access || n.Load() != 1 {
		t.Fatal("fresh snapshot not visible")
	}
}

func TestFileStoreProvisioningAndUnsafeInputs(t *testing.T) {
	for _, name := range []string{"uninitialized", "nonempty", "relative", "wrong-key", "lost-marker", "public-dir", "parent-symlink", "dir-symlink", "writable-ancestor", "replace-dir"} {
		t.Run(name, func(t *testing.T) {
			s, path := fileTestStore(t)
			ctx := t.Context()
			parent := filepath.Dir(path)
			key := fileTestKey()
			want := ErrFileStoreUnavailable
			var got error
			switch name {
			case "uninitialized":
				fresh := t.TempDir()
				if err := os.Chmod(fresh, 0700); err != nil {
					t.Fatal(err)
				}
				_, got = OpenFileStore(ctx, fresh, key)
			case "nonempty":
				_, got = InitializeFileStore(ctx, path, key)
				want = ErrFileStoreConflict
			case "relative":
				_, got = OpenFileStore(ctx, filepath.Base(path), key)
			case "wrong-key":
				key[0] ^= 1
				_, got = OpenFileStore(ctx, path, key)
			case "lost-marker":
				if err := os.Remove(filepath.Join(path, markerFile)); err != nil {
					t.Fatal(err)
				}
				got = s.Initialize(ctx, creds(testKey, "not-adopted", time.Hour))
			case "public-dir":
				if err := os.Chmod(path, 0755); err != nil {
					t.Fatal(err)
				}
				_, got = OpenFileStore(ctx, path, key)
			case "parent-symlink":
				link := filepath.Join(t.TempDir(), "parent-link")
				if err := os.Symlink(parent, link); err != nil {
					t.Fatal(err)
				}
				_, got = OpenFileStore(ctx, filepath.Join(link, filepath.Base(path)), key)
			case "dir-symlink":
				link := filepath.Join(parent, "root-link")
				if err := os.Symlink(path, link); err != nil {
					t.Fatal(err)
				}
				_, got = OpenFileStore(ctx, link, key)
			case "writable-ancestor":
				if err := os.Chmod(parent, 0777); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(parent, 0700)
				_, got = OpenFileStore(ctx, path, key)
			case "replace-dir":
				moved := filepath.Join(parent, "moved")
				if err := os.Rename(path, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				got = s.Initialize(ctx, creds(testKey, "not-adopted", time.Hour))
			}
			if !errors.Is(got, want) || strings.Contains(got.Error(), path) {
				t.Fatal("unsafe directory boundary", got)
			}
		})
	}
}

func TestFileStoreDamagedRecordNeverReinitialized(t *testing.T) {
	for _, kind := range []string{"tamper", "symlink", "hardlink", "public", "fifo", "foreign-key", "foreign-store", "oversize", "unknown-schema", "truncated"} {
		t.Run(kind, func(t *testing.T) {
			s, root := fileTestStore(t)
			ctx := t.Context()
			k := testKey
			v := creds(k, "untouched", time.Hour)
			if err := s.Initialize(ctx, v); err != nil {
				t.Fatal(err)
			}
			name, _ := s.codec.filename(k)
			record := filepath.Join(root, name)
			b, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "tamper":
				b[len(b)-1] ^= 1
				err = os.WriteFile(record, b, 0600)
			case "symlink":
				moved := record + ".gold"
				if err = os.Rename(record, moved); err == nil {
					err = os.Symlink(moved, record)
				}
			case "hardlink":
				err = os.Link(record, record+".link")
			case "public":
				err = os.Chmod(record, 0640)
			case "fifo":
				if err = os.Remove(record); err == nil {
					err = syscall.Mkfifo(record, 0600)
				}
			case "foreign-key":
				q := k
				q.Account = "other"
				ciphertext, _ := s.codec.seal(q, Record{Credentials: creds(q, "other", time.Hour), Revision: 1, Active: true})
				err = os.WriteFile(record, ciphertext, 0600)
			case "foreign-store":
				other, _ := fileTestStore(t)
				ciphertext, _ := other.codec.seal(k, Record{Credentials: v, Revision: 1, Active: true})
				err = os.WriteFile(record, ciphertext, 0600)
			case "oversize":
				err = os.Truncate(record, int64(maxSealedRecord)+1)
			case "unknown-schema":
				b[len(fileMagic)-1]++
				err = os.WriteFile(record, b, 0600)
			case "truncated":
				err = os.Truncate(record, int64(len(b)-1))
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.Load(ctx, k); !errors.Is(err, ErrFileStoreUnavailable) {
				t.Fatal("accepted unsafe record:", err)
			}
			if err = s.Initialize(ctx, v); !errors.Is(err, ErrFileStoreUnavailable) {
				t.Fatal("overwrote unsafe record:", err)
			}
		})
	}
}

func TestFileStoreCrossProcessLockReleasedAfterDeath(t *testing.T) {
	if path := os.Getenv("GO_ROUTER_OAUTH_TEST_LOCK_DIR"); path != "" {
		s, err := OpenFileStore(context.Background(), path, fileTestKey())
		if err != nil {
			t.Fatal(err)
		}
		if rev, err := s.Claim(context.Background(), testKey, 1); err != nil || rev != 2 {
			t.Fatal("helper failed to make pending claim", err)
		}
		d, err := s.pinned(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		fmt.Println("lock-ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	s, path := fileTestStore(t)
	k := testKey
	blocked := Key{k.Provider, k.Account, "blocked-by-lock"}
	if err := s.Initialize(t.Context(), creds(blocked, "not-claimed", time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.Initialize(t.Context(), creds(k, "fenced", time.Hour)); err != nil {
		t.Fatal(err)
	}
	execCtx, cancelExec := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelExec()
	cmd := exec.CommandContext(execCtx, os.Args[0], "-test.run=^TestFileStoreCrossProcessLockReleasedAfterDeath$")
	cmd.Env = append(os.Environ(), "GO_ROUTER_OAUTH_TEST_LOCK_DIR="+path)
	o, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	i, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	b := make([]byte, len("lock-ready\n"))
	if _, err := io.ReadFull(o, b); err != nil || string(b) != "lock-ready\n" {
		t.Fatal("helper did not acquire lock", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := s.Claim(ctx, blocked, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("blocked operation ignored deadline", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	readyCtx, cancelReady := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelReady()
	if r, err := s.Load(readyCtx, blocked); err != nil || r.Pending || r.Revision != 1 {
		t.Fatal("timed-out claim persisted or the kernel lock was not released", err)
	}
	if r, err := s.Load(readyCtx, k); err != nil || !r.Pending || r.Revision != 2 {
		t.Fatal("first process's durable claim did not survive process death", err)
	}
	denied(t, mgr(t, s, noExchange), readyCtx, k, ErrReconcile)
}

func TestFileStoreConcurrentCASIndependentHandles(t *testing.T) {
	s, path := fileTestStore(t)
	k := testKey
	if err := s.Initialize(t.Context(), creds(k, "before-cas", time.Hour)); err != nil {
		t.Fatal(err)
	}
	const n = 16
	handles := make([]*FileStore, n)
	for i := range handles {
		h, err := OpenFileStore(t.Context(), path, fileTestKey())
		if err != nil {
			t.Fatal(err)
		}
		handles[i] = h
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for _, h := range handles {
		wg.Go(func() {
			rev, err := h.Claim(t.Context(), k, 1)
			if err == nil && rev == 2 {
				wins.Add(1)
			} else if !errors.Is(err, ErrFileStoreConflict) {
				t.Error("unexpected claim result", err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatal("non-atomic claim")
	}
}
