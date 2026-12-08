//go:build !windows

package printq

import "os"

func processElevated() bool { return os.Geteuid() == 0 }
