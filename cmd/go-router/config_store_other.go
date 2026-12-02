//go:build !linux

package main

import "errors"

func openManagedConfig(string) (managedConfigStore, error) {
	return nil, errors.New("managed configuration writes currently require Linux")
}
