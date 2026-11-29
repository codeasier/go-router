//go:build linux

package oauthconnection

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// FileStore is an explicitly provisioned local Linux store. Use a unique key
// per store and do not edit or restore a live directory. Provision the directory
// and all its ancestors durably before opening; this store only syncs entries
// inside its directory. Rollback by an actor
// controlling the filesystem (or restoring a stale snapshot) is out of scope.
// Kernel flock, atomic rename and fsync must be honored by the volume.
type FileStore struct {
	dir      string
	identity os.FileInfo
	codec    fileCodec
}

var _ Store = (*FileStore)(nil)

func (*FileStore) String() string   { return "[OAuth file store]" }
func (*FileStore) GoString() string { return "[OAuth file store]" }

// OpenFileStore opens an existing dedicated 0700 directory (owned by the
// effective user), on supported host-local Linux storage. The encryptionKey
// is a unique, externally managed 32-byte random key, not a password. The key
// must be retired before 2^32 AES-GCM writes. Nothing
// is created or rewritten by opening. Missing/corrupt records must not be
// reinitialized automatically. All file-store errors are intentionally generic.
func OpenFileStore(ctx context.Context, dir string, encryptionKey []byte) (*FileStore, error) {
	return openFileStore(ctx, dir, encryptionKey, false)
}

// InitializeFileStore adds an authenticated marker to an existing, empty
// dedicated directory. This is an explicit one-time provisioning step. It
// never treats a missing or damaged marker in a nonempty directory as new.
func InitializeFileStore(ctx context.Context, dir string, encryptionKey []byte) (*FileStore, error) {
	return openFileStore(ctx, dir, encryptionKey, true)
}

const markerFile = ".store-v1"

func openFileStore(ctx context.Context, dir string, encryptionKey []byte, initialize bool) (*FileStore, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	codec, err := newFileCodec(encryptionKey)
	if err != nil {
		return nil, err
	}
	d, st, err := openPrivateDir(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	var fs syscall.Statfs_t
	if syscall.Fstatfs(int(d.Fd()), &fs) != nil {
		return nil, ErrFileStoreUnavailable
	}
	switch fs.Type {
	case 0xef53, 0x58465342, 0x9123683e, 0xf2f52010: // ext*, XFS, Btrfs, F2FS
	default:
		return nil, ErrFileStoreUnsupported
	}
	if err := lockDirectory(ctx, d); err != nil {
		return nil, err
	}
	if initialize {
		names, err := d.Readdirnames(1)
		if !errors.Is(err, io.EOF) || len(names) != 0 {
			return nil, ErrFileStoreConflict
		}
		rand.Read(codec.scope[:])
		if err := writePrivateFile(ctx, d, markerFile, codec.marker()); err != nil {
			return nil, err
		}
	} else {
		raw, exists, err := readPrivateFile(d, markerFile, markerSize)
		if err != nil || !exists {
			return nil, ErrFileStoreUnavailable
		}
		codec.scope, err = codec.readMarker(raw)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &FileStore{dir: dir, identity: st, codec: codec}, nil
}

func openPrivateDir(path string) (*os.File, os.FileInfo, error) {
	if !filepath.IsAbs(path) || path == "/" || filepath.Clean(path) != path {
		return nil, nil, ErrFileStoreUnavailable
	}
	const flags = syscall.O_RDONLY | syscall.O_CLOEXEC | syscall.O_NOFOLLOW | syscall.O_DIRECTORY
	fd, err := syscall.Open("/", flags, 0)
	if err != nil {
		return nil, nil, ErrFileStoreUnavailable
	}
	parts := strings.Split(path[1:], "/")
	for i, part := range parts {
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) != nil || (st.Uid != 0 && st.Uid != uint32(os.Geteuid())) ||
			st.Mode&0022 != 0 && st.Mode&01000 == 0 {
			_ = syscall.Close(fd)
			return nil, nil, ErrFileStoreUnavailable
		}
		next, err := syscall.Openat(fd, part, flags, 0)
		_ = syscall.Close(fd)
		if err != nil {
			return nil, nil, ErrFileStoreUnavailable
		}
		fd = next
		if i == len(parts)-1 {
			d := os.NewFile(uintptr(fd), "oauth-store-directory")
			st, err := d.Stat()
			if err != nil || !privateInode(st, syscall.S_IFDIR, 0700, false) {
				_ = d.Close()
				return nil, nil, ErrFileStoreUnavailable
			}
			return d, st, nil
		}
	}
	panic("validated absolute path has no components")
}

func privateInode(st os.FileInfo, typ uint32, perms uint32, oneLink bool) bool {
	x, ok := st.Sys().(*syscall.Stat_t)
	return ok && x.Mode&syscall.S_IFMT == typ && x.Mode&07777 == perms &&
		x.Uid == uint32(os.Geteuid()) && (!oneLink || x.Nlink == 1)
}

// pinned locks a fresh open description of the original directory, not a
// replaceable lock-file inode. Directory identity checks also reject a new
// directory substituted at the original path after this store was opened.
func (s *FileStore) pinned(ctx context.Context) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d, st, err := openPrivateDir(s.dir)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(st, s.identity) {
		_ = d.Close()
		return nil, ErrFileStoreUnavailable
	}
	if err := lockDirectory(ctx, d); err != nil {
		_ = d.Close()
		return nil, err
	}
	raw, exists, err := readPrivateFile(d, markerFile, markerSize)
	if err != nil || !exists {
		_ = d.Close()
		return nil, ErrFileStoreUnavailable
	}
	scope, err := s.codec.readMarker(raw)
	if err != nil || scope != s.codec.scope {
		_ = d.Close()
		return nil, ErrFileStoreUnavailable
	}
	return d, nil
}

func lockDirectory(ctx context.Context, d *os.File) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Resolve an earlier rename whose directory fsync failed before
			// exposing any record or permitting a new credential exchange.
			if d.Sync() != nil {
				return ErrFileStoreUnavailable
			}
			return ctx.Err()
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return ErrFileStoreUnavailable
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func readRecord(s *FileStore, d *os.File, k Key, name string) (Record, bool, error) {
	b, exists, err := readPrivateFile(d, name, maxSealedRecord)
	if err != nil || !exists {
		return Record{}, exists, err
	}
	r, err := s.codec.open(k, b)
	return r, true, err
}

func readPrivateFile(d *os.File, name string, limit int) ([]byte, bool, error) {
	const flags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
	const oPath = 0x200000 // Linux O_PATH: stat inode without opening a device or FIFO.
	fd, err := syscall.Openat(int(d.Fd()), name, oPath|flags, 0)
	if errors.Is(err, syscall.ENOENT) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, ErrFileStoreUnavailable
	}
	pin := os.NewFile(uintptr(fd), "oauth-store-inode")
	defer pin.Close()
	st, err := pin.Stat()
	if err != nil || !privateInode(st, syscall.S_IFREG, 0600, true) || st.Size() <= 0 || st.Size() > int64(limit) {
		return nil, false, ErrFileStoreUnavailable
	}
	fd, err = syscall.Openat(int(d.Fd()), name, syscall.O_RDONLY|flags, 0)
	if err != nil {
		return nil, false, ErrFileStoreUnavailable
	}
	f := os.NewFile(uintptr(fd), "oauth-store-record")
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(st, opened) || !privateInode(opened, syscall.S_IFREG, 0600, true) {
		return nil, false, ErrFileStoreUnavailable
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || int64(len(b)) != st.Size() {
		return nil, false, ErrFileStoreUnavailable
	}
	return b, true, nil
}

func (s *FileStore) write(ctx context.Context, d *os.File, k Key, name string, r Record) error {
	body, err := s.codec.seal(k, r)
	if err != nil {
		return err
	}
	return writePrivateFile(ctx, d, name, body)
}

func writePrivateFile(ctx context.Context, d *os.File, name string, body []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := make([]byte, 16)
	rand.Read(id)
	tmp := ".new-" + hex.EncodeToString(id)
	fd, err := syscall.Openat(int(d.Fd()), tmp, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return ErrFileStoreUnavailable
	}
	defer syscall.Unlinkat(int(d.Fd()), tmp)
	f := os.NewFile(uintptr(fd), "oauth-store-new")
	// Explicit mode makes the file usable even with an unusually strict umask.
	// Until Chmod the temp was at least as restrictive and its name is exclusive.
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		return ErrFileStoreUnavailable
	}
	n, err := f.Write(body)
	if err != nil || n != len(body) || f.Sync() != nil {
		_ = f.Close()
		return ErrFileStoreUnavailable
	}
	if f.Close() != nil {
		return ErrFileStoreUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if syscall.Renameat(int(d.Fd()), tmp, int(d.Fd()), name) != nil {
		return ErrFileStoreUnavailable
	}
	// Beyond the rename, always try to make publication durable, even if the
	// context was canceled. If this sync fails, no caller may use that update.
	if d.Sync() != nil {
		return ErrFileStoreUnavailable
	}
	return ctx.Err()
}

func (s *FileStore) Load(ctx context.Context, k Key) (Record, error) {
	name, err := s.codec.filename(k)
	if err != nil {
		return Record{}, err
	}
	d, err := s.pinned(ctx)
	if err != nil {
		return Record{}, err
	}
	defer d.Close()
	r, exists, err := readRecord(s, d, k, name)
	if ctx.Err() != nil {
		return Record{}, ctx.Err()
	}
	if err != nil {
		return Record{}, err
	}
	if !exists {
		return Record{}, ErrFileStoreUnavailable
	}
	return r, nil
}

// Initialize provisions one independent connection at revision 1. Use only
// with freshly authorized credentials. It never replaces any existing record,
// including an unreadable, corrupt, or pending record.
func (s *FileStore) Initialize(ctx context.Context, c Credentials) error {
	return s.update(ctx, c.Key, func(_ Record, exists bool) (Record, error) {
		if exists {
			return Record{}, ErrFileStoreConflict
		}
		return Record{Credentials: c, Revision: 1, Active: true}, nil
	})
}

// Disable permanently disables exactly one local binding at the expected
// revision. It is a local fence, not provider revocation. The durable
// tombstone prevents both late Commit and later Initialize from resurrecting
// this key. It retains the fact of a pending exchange, never its credentials.
// As for other writes, read back if the result was ambiguous; never reapply
// the operation using a newly observed revision without a new decision.
func (s *FileStore) Disable(ctx context.Context, k Key, expected uint64) error {
	return s.update(ctx, k, func(r Record, exists bool) (Record, error) {
		if !exists || !r.Active || r.Revision != expected || expected == math.MaxUint64 {
			return Record{}, ErrFileStoreConflict
		}
		return Record{Credentials: Credentials{Key: k}, Revision: expected + 1, Pending: r.Pending}, nil
	})
}

func (s *FileStore) Claim(ctx context.Context, k Key, prev uint64) (uint64, error) {
	err := s.update(ctx, k, func(r Record, exists bool) (Record, error) {
		// Reserve room for claim, commit, and a subsequent terminal disable.
		if !exists || !r.Active || r.Pending || r.Revision != prev || prev >= math.MaxUint64-2 {
			return Record{}, ErrFileStoreConflict
		}
		r.Revision++
		r.Pending = true
		return r, nil
	})
	if err != nil {
		return 0, err
	}
	return prev + 1, nil
}

func (s *FileStore) Commit(ctx context.Context, k Key, claim uint64, c Credentials) error {
	if c.Key != k {
		return ErrBinding
	}
	return s.update(ctx, k, func(r Record, exists bool) (Record, error) {
		if !exists || !r.Active || !r.Pending || r.Revision != claim || claim >= math.MaxUint64-1 {
			return Record{}, ErrFileStoreConflict
		}
		return Record{Credentials: c, Revision: r.Revision + 1, Active: true}, nil
	})
}

func (s *FileStore) update(ctx context.Context, k Key, change func(Record, bool) (Record, error)) error {
	name, err := s.codec.filename(k)
	if err != nil {
		return err
	}
	d, err := s.pinned(ctx)
	if err != nil {
		return err
	}
	defer d.Close()
	r, exists, err := readRecord(s, d, k, name)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	next, err := change(r, exists)
	if err != nil {
		return err
	}
	return s.write(ctx, d, k, name, next)
}
