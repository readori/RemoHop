package desktop

import (
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
)

// A background service runs an older program when it started before the
// app upgraded itself, or when it says another version: v1.0.9 upgraded
// the app without recording when, and its service ran on as v1.0.9.
func TestServiceOutdated(t *testing.T) {
	up := time.Date(2026, 12, 1, 21, 4, 31, 0, time.UTC)
	before, after := up.Add(-5*time.Hour), up.Add(time.Minute)
	for _, c := range []struct {
		name    string
		started time.Time
		version string
		at      time.Time
		current string
		want    bool
	}{
		{"v1.0.9's upgrade: no time, a service without a version", before, "", time.Time{}, "v1.0.11", true},
		{"started before the upgrade", before, "v1.0.11", up, "v1.0.11", true},
		{"another version", after, "v1.0.10", up, "v1.0.11", true},
		{"this version, started after", after, "v1.0.11", up, "v1.0.11", false},
		{"this version, no time", before, "v1.0.11", time.Time{}, "v1.0.11", false},
		{"a development build", before, "", time.Time{}, "dev", false},
	} {
		hs := &hostd.Status{Started: c.started, Version: c.version}
		if got := serviceOutdated(hs, c.at, c.current); got != c.want {
			t.Errorf("%s: outdated %v, want %v", c.name, got, c.want)
		}
	}
}
