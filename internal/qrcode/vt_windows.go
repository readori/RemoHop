package qrcode

import (
	"os"

	"golang.org/x/sys/windows"
)

// EnableColors makes the console behind f understand the colour sequences
// Terminal uses. Windows Terminal does already; the classic console needs
// the program to ask.
func EnableColors(f *os.File) {
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) == nil {
		windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
	}
}
