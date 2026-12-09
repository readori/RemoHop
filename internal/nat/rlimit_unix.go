//go:build unix

package nat

import "golang.org/x/sys/unix"

// openFileLimit returns the soft limit on open files, or 0 if there is
// none worth heeding.
func openFileLimit() int {
	var rl unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &rl); err != nil {
		return 0
	}
	if cur := uint64(rl.Cur); cur < 1<<20 {
		return int(cur)
	}
	return 0
}
