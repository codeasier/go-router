package main

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"

	"github.com/codeasier/go-router/internal/ingress"
)

// maxIngressKeyFileBytes bounds a service-key file. It is a list of keys, not a
// configuration document.
const maxIngressKeyFileBytes = 64 << 10

var errIngressKeyFile = errors.New("invalid ingress service key file")

// ingressAuthenticator builds the inference authenticator from the environment.
// Authentication is opt-in: with neither variable set the inference plane is
// unauthenticated and must stay on loopback. An explicitly set variable is a
// configuration statement, so a present-but-empty value is an error rather
// than a silent fallback to no authentication.
//
// Keys come from GO_ROUTER_INGRESS_KEYS (comma separated) and/or
// GO_ROUTER_INGRESS_KEYS_FILE (one key per line; blank lines and lines starting
// with # are ignored). Both sources may be combined to rotate a key without a
// restart window. No error message ever contains a key.
func ingressAuthenticator() (*ingress.Authenticator, error) {
	var keys []string
	envSet, fileSet := false, false
	if raw, ok := os.LookupEnv("GO_ROUTER_INGRESS_KEYS"); ok {
		envSet = true
		// Empty entries are kept so validation rejects them: a trailing comma
		// is a mistake, not a silently ignored key.
		keys = append(keys, strings.Split(raw, ",")...)
	}
	if path, ok := os.LookupEnv("GO_ROUTER_INGRESS_KEYS_FILE"); ok {
		fileSet = true
		fromFile, err := readIngressKeyFile(path)
		if err != nil {
			return nil, err
		}
		keys = append(keys, fromFile...)
	}
	if !envSet && !fileSet {
		return nil, nil
	}
	return ingress.New(keys)
}

// readIngressKeyFile reads an owner-only regular file of service keys. The path
// must be absolute, the file must not be a symlink and must not be readable by
// group or other, and the content is bounded.
func readIngressKeyFile(path string) ([]string, error) {
	if path == "" || !strings.HasPrefix(path, "/") {
		return nil, errIngressKeyFile
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errIngressKeyFile
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errIngressKeyFile
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Mode().Perm()&0077 != 0 {
		return nil, errIngressKeyFile
	}
	data, err := io.ReadAll(io.LimitReader(f, maxIngressKeyFileBytes+1))
	if err != nil || len(data) > maxIngressKeyFileBytes {
		return nil, errIngressKeyFile
	}
	var keys []string
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		keys = append(keys, trimmed)
	}
	return keys, nil
}

// loopbackListen reports whether a listen address is a numeric loopback address.
// An address without a host listens on every interface.
func loopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}
