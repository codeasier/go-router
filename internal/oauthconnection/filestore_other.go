//go:build !linux

package oauthconnection

import "context"

// FileStore has no durability and ownership contract on non-Linux platforms.
type FileStore struct{}

var _ Store = (*FileStore)(nil)

func OpenFileStore(context.Context, string, []byte) (*FileStore, error) {
	return nil, ErrFileStoreUnsupported
}
func (*FileStore) Initialize(context.Context, Credentials) error { return ErrFileStoreUnsupported }
func (*FileStore) Disable(context.Context, Key, uint64) error    { return ErrFileStoreUnsupported }
func (*FileStore) Load(context.Context, Key) (Record, error) {
	return Record{}, ErrFileStoreUnsupported
}
func (*FileStore) Claim(context.Context, Key, uint64) (uint64, error) {
	return 0, ErrFileStoreUnsupported
}
func (*FileStore) Commit(context.Context, Key, uint64, Credentials) error {
	return ErrFileStoreUnsupported
}

func InitializeFileStore(context.Context, string, []byte) (*FileStore, error) {
	return nil, ErrFileStoreUnsupported
}
