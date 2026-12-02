//go:build linux || darwin

package codexauth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Walk one validated directory at a time, pinning its identity. A fresh open
// description of the final directory provides a lock shared across processes
// and unaffected by atomic replacement of either lane's file.
func openDirectory(ctx context.Context, path string, identity os.FileInfo) (*privateDirectory, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, ErrConfiguration
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return nil, ErrConfiguration
	}
	uid := uint32(os.Geteuid())
	for _, part := range strings.Split(path[1:], "/") {
		st, err := root.Stat(".")
		if err != nil || !trustedParent(st, uid) {
			_ = root.Close()
			return nil, ErrConfiguration
		}
		child, err := root.Lstat(part)
		if err != nil || !child.IsDir() {
			_ = root.Close()
			return nil, ErrConfiguration
		}
		next, err := root.OpenRoot(part)
		_ = root.Close()
		if err != nil {
			return nil, ErrConfiguration
		}
		actual, err := next.Stat(".")
		if err != nil || !os.SameFile(child, actual) {
			_ = next.Close()
			return nil, ErrConfiguration
		}
		root = next
	}
	f, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		return nil, ErrConfiguration
	}
	dir := &privateDirectory{File: f, root: root}
	st, err := dir.Stat()
	if err != nil || !privateInode(st, syscall.S_IFDIR, 0700) || identity != nil && !os.SameFile(st, identity) {
		_ = dir.Close()
		return nil, ErrConfiguration
	}
	if err := lockDirectory(ctx, f); err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

func trustedParent(st os.FileInfo, uid uint32) bool {
	x, ok := st.Sys().(*syscall.Stat_t)
	return ok && (x.Uid == 0 || x.Uid == uid) && (st.Mode().Perm()&0022 == 0 || st.Mode()&os.ModeSticky != 0)
}

func privateInode(st os.FileInfo, typ, perms uint32) bool {
	x, ok := st.Sys().(*syscall.Stat_t)
	return ok && x.Uid == uint32(os.Geteuid()) && uint32(x.Mode)&syscall.S_IFMT == typ &&
		uint32(x.Mode)&07777 == perms && (typ != syscall.S_IFREG || x.Nlink == 1)
}

func lockDirectory(ctx context.Context, dir *os.File) error {
	for ctx.Err() == nil {
		err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			// Resolve a previous ambiguous publication before trusting any record.
			if syncDirectory(dir) != nil {
				return ErrConfiguration
			}
			return ctx.Err()
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return ErrConfiguration
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Millisecond):
		}
	}
	return ctx.Err()
}

func syncDirectory(dir *os.File) error {
	err := dir.Sync()
	if runtime.GOOS != "darwin" || !errors.Is(err, syscall.EINVAL) {
		return err
	}
	// Go tries F_FULLFSYNC on macOS. Some volumes reject that operation on
	// directory descriptors; ordinary fsync must still succeed on the directory.
	for {
		err := syscall.Fsync(int(dir.Fd()))
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func readPrivate(dir *privateDirectory, name string) ([]byte, error) {
	st, err := dir.root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	if err != nil || !privateInode(st, syscall.S_IFREG, 0600) || st.Size() <= 0 || st.Size() > fileLimit {
		return nil, ErrConfiguration
	}
	f, err := dir.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrConfiguration
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) || !privateInode(actual, syscall.S_IFREG, 0600) {
		return nil, ErrConfiguration
	}
	data, err := io.ReadAll(io.LimitReader(f, fileLimit+1))
	if err != nil || int64(len(data)) != st.Size() {
		clear(data)
		return nil, ErrConfiguration
	}
	return data, nil
}

func writePrivate(ctx context.Context, dir *privateDirectory, name string, r diskRecord, create bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil || len(data) > fileLimit {
		return ErrConfiguration
	}
	defer clear(data)
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ErrConfiguration
	}
	tmp := ".codex-oauth-" + hex.EncodeToString(random[:])
	f, err := dir.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return ErrConfiguration
	}
	defer dir.root.Remove(tmp)
	if f.Chmod(0600) != nil {
		_ = f.Close()
		return ErrConfiguration
	}
	if n, err := f.Write(data); err != nil || n != len(data) || f.Sync() != nil {
		_ = f.Close()
		return ErrConfiguration
	}
	if f.Close() != nil {
		return ErrConfiguration
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if create {
		// Publish only a fully written file and never replace an existing name.
		if err := dir.root.Link(tmp, name); err != nil {
			if errors.Is(err, os.ErrExist) {
				return ErrLaneExists
			}
			return ErrConfiguration
		}
		if dir.root.Remove(tmp) != nil {
			return ErrConfiguration
		}
	} else if dir.root.Rename(tmp, name) != nil {
		return ErrConfiguration
	}
	if syncDirectory(dir.File) != nil {
		return ErrConfiguration
	}
	return ctx.Err()
}
