package desktop

import (
	"fmt"
	"os"
	"strings"

	"github.com/readori/RemoHop/internal/config"
)

// SettingUnattendedCapture chooses how the Windows unattended-access
// service captures the screen (capture_session_windows.go).
const SettingUnattendedCapture = "unattended-capture"

// UnattendedCaptureEnv overrides SettingUnattendedCapture.
const UnattendedCaptureEnv = "REMOHOP_UNATTENDED_CAPTURE"

func init() {
	config.RegisterSetting(config.Setting{Key: SettingUnattendedCapture, Default: "gdi", Validate: validUnattendedCapture,
		Help: "how the Windows unattended-access service captures the screen: gdi (through its helper in the console session) " +
			"or auto (Desktop Duplication into a GPU encoder in the console session where that works, gdi where not); " +
			UnattendedCaptureEnv + " wins"})
}

func validUnattendedCapture(v string) error {
	switch strings.ToLower(v) {
	case "gdi", "auto":
		return nil
	}
	return fmt.Errorf("%q: use gdi or auto", v)
}

// unattendedCaptureMode is "gdi" or "auto" (SettingUnattendedCapture).
func unattendedCaptureMode() string {
	v := os.Getenv(UnattendedCaptureEnv)
	if v == "" {
		v, _ = config.Get(SettingUnattendedCapture)
	}
	if v = strings.ToLower(v); validUnattendedCapture(v) != nil {
		return "gdi"
	}
	return v
}
