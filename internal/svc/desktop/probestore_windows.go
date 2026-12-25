package desktop

import (
	"fmt"
	"sort"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// graphicsDrivers names the display adapters' drivers and their versions,
// from the registry's list of display adapters, and the build of Windows:
// what a GPU encoder's test run depends on.
func graphicsDrivers() string {
	major, minor, build := windows.RtlGetNtVersionNumbers()
	return fmt.Sprintf("Windows %d.%d.%d; %s", major, minor, build, displayDrivers())
}

// displayDrivers is graphicsDrivers' list from the registry, "" where it
// cannot be read.
func displayDrivers() string {
	const class = `SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}`
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, class, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return ""
	}
	defer k.Close()
	names, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return ""
	}
	var out []string
	for _, n := range names {
		if len(n) != 4 { // the adapters are 0000, 0001...; the other keys are not adapters
			continue
		}
		a, err := registry.OpenKey(k, n, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		desc, _, _ := a.GetStringValue("DriverDesc")
		ver, _, _ := a.GetStringValue("DriverVersion")
		a.Close()
		if desc != "" {
			out = append(out, desc+" "+ver)
		}
	}
	sort.Strings(out)
	return strings.Join(out, "; ")
}

// probeContext says where the test runs are made: a service makes them in
// session 0 and as another account, where a GPU encoder can answer
// differently (Quick Sync is known to hang there on some PCs).
func probeContext() string {
	var session uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) == nil && session == 0 {
		return "service"
	}
	return "user"
}
