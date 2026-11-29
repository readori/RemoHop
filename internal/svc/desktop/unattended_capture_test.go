package desktop

import (
	"testing"

	"github.com/readori/RemoHop/internal/config"
)

func TestUnattendedCaptureMode(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	t.Setenv(UnattendedCaptureEnv, "")
	if m := unattendedCaptureMode(); m != "gdi" {
		t.Errorf("default = %q, want gdi", m)
	}
	if err := config.Set(SettingUnattendedCapture, "auto"); err != nil {
		t.Fatal(err)
	}
	if m := unattendedCaptureMode(); m != "auto" {
		t.Errorf("setting auto = %q", m)
	}
	t.Setenv(UnattendedCaptureEnv, "GDI")
	if m := unattendedCaptureMode(); m != "gdi" {
		t.Errorf("environment GDI over setting auto = %q", m)
	}
	t.Setenv(UnattendedCaptureEnv, "ddagrab")
	if m := unattendedCaptureMode(); m != "gdi" {
		t.Errorf("unknown value = %q, want gdi", m)
	}
	if validUnattendedCapture("x") == nil {
		t.Error("x accepted")
	}
}
