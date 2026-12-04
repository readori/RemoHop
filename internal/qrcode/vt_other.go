//go:build !windows

package qrcode

import "os"

// EnableColors makes the console behind f understand the colour sequences
// Terminal uses; terminals on this system already do.
func EnableColors(*os.File) {}
