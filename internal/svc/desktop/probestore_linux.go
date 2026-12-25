package desktop

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// graphicsDrivers names the kernel, the graphics cards with their kernel
// drivers, and NVIDIA's driver version: what a GPU encoder's test run
// depends on, as far as it can be read without running anything. A
// user-space driver that changes alone (Mesa, a VA-API driver) is not in
// it: a session finds that (forgetStoredProbe), or storedProbeLife does.
func graphicsDrivers() string {
	var out []string
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		out = append(out, strings.TrimSpace(string(b)))
	}
	if b, err := os.ReadFile("/proc/driver/nvidia/version"); err == nil {
		line, _, _ := strings.Cut(string(b), "\n")
		out = append(out, strings.TrimSpace(line))
	}
	cards, _ := filepath.Glob("/sys/class/drm/card[0-9]*/device/uevent")
	var ids []string
	for _, c := range cards {
		b, err := os.ReadFile(c)
		if err != nil {
			continue
		}
		var driver, id string
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "DRIVER="); ok {
				driver = v
			}
			if v, ok := strings.CutPrefix(line, "PCI_ID="); ok {
				id = v
			}
		}
		ids = append(ids, driver+" "+id)
	}
	sort.Strings(ids)
	return strings.Join(append(out, ids...), "; ")
}

func probeContext() string { return "" }
