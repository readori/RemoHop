//go:build !windows

package clip

import (
	"context"
	"io"
)

// runAtDesktop: only a Windows service is kept away from the desktop's
// clipboard.
func runAtDesktop(context.Context, []byte, io.Writer, io.Writer, string, ...string) (bool, error) {
	return false, nil
}

// shareStage: the user who pastes is the one this process runs as.
func shareStage(string) error { return nil }
