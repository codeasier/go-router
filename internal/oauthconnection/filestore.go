package oauthconnection

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"time"
)

var (
	ErrFileStoreUnavailable = errors.New("OAuth file store unavailable")
	ErrFileStoreUnsupported = errors.New("OAuth file store unsupported on this platform or filesystem")
	ErrFileStoreConflict    = errors.New("OAuth file store revision conflict")
)

const (
	fileMagic       = "GROAUTH\x01"
	recordHeader    = 1 + 8 + 8 + 4 + 4 + 4
	tokenLimit      = 65536
	maxSealedRecord = len(fileMagic) + recordHeader + 2*tokenLimit + 28 // GCM nonce and tag
)

const markerMagic = "GROAUTH-STORE\x01"
const markerSize = len(markerMagic) + 32 + 28

type fileCodec struct {
	scope [32]byte
	aead  cipher.AEAD
	names [32]byte
}

func newFileCodec(key []byte) (fileCodec, error) {
	// Separate encryption and filename keys without retaining/buffering key.
	// A caller-provided key must be an independently generated 256-bit secret.
	if len(key) != 32 || hmac.Equal(key, make([]byte, 32)) {
		return fileCodec{}, ErrFileStoreUnavailable
	}
	derive := func(label string) []byte {
		m := hmac.New(sha256.New, key)
		_, _ = m.Write([]byte(label))
		return m.Sum(nil)
	}
	aesKey := derive("go-router/oauth-file/v1/encryption")
	defer clear(aesKey)
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return fileCodec{}, ErrFileStoreUnavailable
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return fileCodec{}, ErrFileStoreUnavailable
	}
	return fileCodec{aead: aead, names: [32]byte(derive("go-router/oauth-file/v1/identifier"))}, nil
}

func (c fileCodec) marker() []byte {
	return c.aead.Seal([]byte(markerMagic), nil, c.scope[:], []byte(markerMagic))
}

func (c fileCodec) readMarker(b []byte) ([32]byte, error) {
	if len(b) != markerSize || string(b[:len(markerMagic)]) != markerMagic {
		return [32]byte{}, ErrFileStoreUnavailable
	}
	p, err := c.aead.Open(nil, nil, b[len(markerMagic):], []byte(markerMagic))
	if err != nil || len(p) != 32 {
		return [32]byte{}, ErrFileStoreUnavailable
	}
	return [32]byte(p), nil
}

func (c fileCodec) filename(k Key) (string, error) {
	if !idOK(k.Provider) || !idOK(k.Account) || !idOK(k.Connection) {
		return "", ErrBinding
	}
	m := hmac.New(sha256.New, c.names[:])
	_, _ = m.Write(c.scope[:])
	// IDs are validated to exclude NUL, so neither delimiter ambiguity nor
	// caller-controlled filesystem paths can cross a connection boundary.
	_, _ = m.Write([]byte(k.Provider + "\x00" + k.Account + "\x00" + k.Connection))
	return hex.EncodeToString(m.Sum(nil)) + ".cred", nil
}

func (c fileCodec) seal(k Key, r Record) ([]byte, error) {
	name, err := c.filename(k)
	if err != nil || r.Key != k {
		return nil, ErrBinding
	}
	// An inactive record is a terminal tombstone: it stores neither secrets
	// nor expiry. Pending records retain only their unresolved-claim flag.
	// Older readers reject these zero-length credentials and cannot reuse them.
	if !r.Active {
		if r.Revision < 2 || r.Credentials != (Credentials{Key: k}) {
			return nil, ErrFileStoreUnavailable
		}
		var p [recordHeader]byte
		if r.Pending {
			p[0] = 2
		}
		binary.BigEndian.PutUint64(p[1:9], r.Revision)
		return c.aead.Seal([]byte(fileMagic), nil, p[:], []byte(fileMagic+name)), nil
	}
	if r.Revision == 0 || r.Access.value == "" || r.Refresh.value == "" || !fileExpiryOK(r.ExpiresAt) || len(r.Access.value) > tokenLimit || len(r.Refresh.value) > tokenLimit {
		return nil, ErrFileStoreUnavailable
	}
	p := make([]byte, recordHeader, recordHeader+len(r.Access.value)+len(r.Refresh.value))
	p[0] = 1
	if r.Pending {
		p[0] |= 2
	}
	binary.BigEndian.PutUint64(p[1:9], r.Revision)
	binary.BigEndian.PutUint64(p[9:17], uint64(r.ExpiresAt.Unix()))
	binary.BigEndian.PutUint32(p[17:21], uint32(r.ExpiresAt.Nanosecond()))
	binary.BigEndian.PutUint32(p[21:25], uint32(len(r.Access.value)))
	binary.BigEndian.PutUint32(p[25:29], uint32(len(r.Refresh.value)))
	p = append(p, r.Access.value...)
	p = append(p, r.Refresh.value...)
	defer clear(p)
	return c.aead.Seal([]byte(fileMagic), nil, p, []byte(fileMagic+name)), nil
}

func (c fileCodec) open(k Key, b []byte) (Record, error) {
	name, err := c.filename(k)
	if err != nil {
		return Record{}, err
	}
	if len(b) < len(fileMagic)+c.aead.Overhead()+recordHeader || len(b) > maxSealedRecord || string(b[:len(fileMagic)]) != fileMagic {
		return Record{}, ErrFileStoreUnavailable
	}
	p, err := c.aead.Open(nil, nil, b[len(fileMagic):], []byte(fileMagic+name))
	if err != nil || len(p) < recordHeader {
		return Record{}, ErrFileStoreUnavailable
	}
	defer clear(p)
	rev := binary.BigEndian.Uint64(p[1:9])
	if p[0] == 0 || p[0] == 2 {
		// The entire expiry/length region must be zero, with no token bytes.
		var empty [recordHeader - 9]byte
		if rev < 2 || !bytes.Equal(p[9:], empty[:]) {
			return Record{}, ErrFileStoreUnavailable
		}
		return Record{Credentials: Credentials{Key: k}, Revision: rev, Pending: p[0] == 2}, nil
	}
	ns := binary.BigEndian.Uint32(p[17:21])
	a := binary.BigEndian.Uint32(p[21:25])
	r := binary.BigEndian.Uint32(p[25:29])
	if p[0] > 3 || rev == 0 || ns >= 1e9 || a > tokenLimit || r > tokenLimit || int(a+r) != len(p)-recordHeader {
		return Record{}, ErrFileStoreUnavailable
	}
	expiry := time.Unix(int64(binary.BigEndian.Uint64(p[9:17])), int64(ns)).UTC()
	access, ae := NewSecret(string(p[recordHeader : recordHeader+int(a)]))
	refresh, re := NewSecret(string(p[recordHeader+int(a):]))
	if ae != nil || re != nil || !fileExpiryOK(expiry) {
		return Record{}, ErrFileStoreUnavailable
	}
	return Record{Credentials: Credentials{Key: k, Access: access, Refresh: refresh, ExpiresAt: expiry}, Revision: rev, Active: true, Pending: p[0]&2 != 0}, nil
}

func fileExpiryOK(t time.Time) bool {
	return !t.IsZero() && t.Unix() >= -62135596800 && t.Unix() <= 253402300799
}
