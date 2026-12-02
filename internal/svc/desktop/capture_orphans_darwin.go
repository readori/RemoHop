package desktop

import (
	"log/slog"
	"os/exec"
	"syscall"
)

// reapHubOrphans kills the shared captures that a host of this user left
// behind when it died (hubOrphans), before this process starts its own.
func reapHubOrphans() {
	out, err := exec.Command("ps", "-xo", "pid=,ppid=,command=").Output()
	if err != nil {
		return
	}
	for _, pid := range hubOrphans(string(out)) {
		syscall.Kill(-pid, syscall.SIGKILL) // its group, as killGroup does
		syscall.Kill(pid, syscall.SIGKILL)
		slog.Info("desktop: stopped a screen capture left behind by an earlier host", "pid", pid)
	}
}
