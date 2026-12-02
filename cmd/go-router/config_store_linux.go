package main

import (
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/codeasier/go-router/internal/nodeconfig"
)

type managedConfigFile struct {
	root *os.Root
	dir  *os.File
	name string
}

func openManagedConfig(path string) (managedConfigStore, error) {
	if !filepath.IsAbs(path) {
		return nil, errInvalidLocalConfig
	}
	parent, name := filepath.Split(filepath.Clean(path))
	if name == "" {
		return nil, errInvalidLocalConfig
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return nil, errInvalidLocalConfig
	}
	dir, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, errInvalidLocalConfig
	}
	s := &managedConfigFile{root: root, dir: dir, name: name}
	info, err := dir.Stat()
	if err != nil || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) ||
		syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil || s.sync() != nil {
		s.Close()
		return nil, errInvalidLocalConfig
	}
	return s, nil
}

func (s *managedConfigFile) Close() error {
	defer s.root.Close()
	return s.dir.Close()
}

func (s *managedConfigFile) load() (*nodeconfig.Snapshot, error) {
	f, err := s.root.OpenFile(s.name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errInvalidLocalConfig
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > nodeconfig.MaxConfigBytes {
		return nil, errInvalidLocalConfig
	}
	src, err := io.ReadAll(io.LimitReader(f, nodeconfig.MaxConfigBytes+1))
	if err != nil {
		return nil, errInvalidLocalConfig
	}
	return nodeconfig.Parse(src)
}

func (s *managedConfigFile) sync() error { return s.dir.Sync() }

func (s *managedConfigFile) replace(src []byte) (bool, error) {
	temp := ".go-router-config-" + rand.Text()
	f, err := s.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false, err
	}
	defer s.root.Remove(temp)
	_, err = f.Write(src)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return false, err
	}
	if closeErr != nil {
		return false, closeErr
	}
	if err := s.root.Rename(temp, s.name); err != nil {
		return false, err
	}
	return true, s.sync()
}
