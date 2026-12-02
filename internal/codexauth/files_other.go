//go:build !linux && !darwin

package codexauth

import (
	"context"
	"os"
)

func openDirectory(context.Context, string, os.FileInfo) (*privateDirectory, error) {
	return nil, ErrUnsupported
}

func readPrivate(*privateDirectory, string) ([]byte, error) { return nil, ErrUnsupported }

func writePrivate(context.Context, *privateDirectory, string, diskRecord, bool) error {
	return ErrUnsupported
}
