//go:build darwin || linux

package hostd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/nowindow"
)

// restartCmdTimeout bounds a program the restart runs: the restart itself
// returns at once, a check (busctl) in well under a second.
const restartCmdTimeout = 30 * time.Second

// runRestartCmd runs a program and returns its trimmed output (both
// streams), and an error that carries that output when it fails. ctx can
// stop it early (the host stopping while a permission prompt waits); a
// restart command proper runs on context.Background.
func runRestartCmd(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, restartCmdTimeout)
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

// systemProgram is the absolute path of a system program: never looked up
// in the host's PATH, which its user controls.
func systemProgram(name string) (string, bool) {
	for _, dir := range []string{"/usr/bin/", "/bin/", "/usr/sbin/", "/sbin/"} {
		if st, err := os.Stat(dir + name); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return dir + name, true
		}
	}
	return "", false
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
