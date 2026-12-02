package clip

import (
	"context"
	"testing"

	"golang.org/x/sys/windows"
)

// The host has no console, so a clipboard tool started without
// CREATE_NO_WINDOW opens a terminal window on the remote screen each time
// text is copied across.
func TestHelperHasNoWindow(t *testing.T) {
	cmd := helper{}.command(context.Background(), "powershell.exe", "-NoProfile")
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 || !cmd.SysProcAttr.HideWindow {
		t.Fatalf("SysProcAttr = %+v", cmd.SysProcAttr)
	}
}
