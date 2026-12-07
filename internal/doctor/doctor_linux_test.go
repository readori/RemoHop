package doctor

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/readori/RemoHop/internal/wayland/waylandtest"
)

// TestDoctorWaylandPortal: on a desktop with the portal, the report says
// the backend and that a permission is stored, without starting a portal
// session (which would show the dialog) and without the token itself.
func TestDoctorWaylandPortal(t *testing.T) {
	d := waylandtest.StartBus(t)
	f := &waylandtest.FakePortal{Node: 4, Width: 800, Height: 600}
	f.Serve(t, d)
	d.Setenv(t)
	dir := t.TempDir()
	t.Setenv("REMOHOP_CONFIG_DIR", dir)
	t.Setenv("REMOHOP_TAILSCALE", "off")
	t.Setenv("REMOHOP_WAYLAND", "portal")
	const token = "not-to-be-printed"
	if err := os.WriteFile(filepath.Join(dir, "wayland-portal-token"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := Collect(context.Background(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if r.Screen.Wayland != "portal" || r.Screen.WaylandSetting != "portal" || !r.Screen.PortalToken {
		t.Fatalf("screen report %+v", r.Screen)
	}
	if !strings.Contains(r.Screen.Display, "desktop portal") || !strings.Contains(r.Screen.Warning, "view only") {
		t.Errorf("screen %q, note %q", r.Screen.Display, r.Screen.Warning)
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Errorf("doctor called the portal: %q", calls)
	}
	var out bytes.Buffer
	Print(&out, r)
	if !strings.Contains(out.String(), "wayland:") || !strings.Contains(out.String(), "permission is stored") {
		t.Errorf("report lacks the Wayland line")
	}
	if strings.Contains(out.String(), token) {
		t.Error("the report shows the restore token")
	}
}
