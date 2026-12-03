//go:build darwin || linux

package hostd

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/nowindow"
)

// restartCmdTimeout bounds a program the restart runs: the restart itself
// returns at once, a check (busctl) in well under a second.
const restartCmdTimeout = 30 * time.Second

// runRestartCmd runs a program and returns its trimmed output (both
// streams), and an error that carries that output when it fails.
func runRestartCmd(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), restartCmdTimeout)
	defer cancel()
	out, err := nowindow.Set(exec.CommandContext(ctx, name, args...)).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text != "" {
			return text, fmt.Errorf("%s: %w: %s", name, err, firstLine(text))
		}
		return text, fmt.Errorf("%s: %w", name, err)
	}
	return text, nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
