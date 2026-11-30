//go:build !windows

package desktop

import (
	"errors"
	"io/fs"
	"os"
)

// removeSocketFile deletes a Unix socket's file (see the Windows one).
func removeSocketFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
