package mobile

import (
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestZoneFor(t *testing.T) {
	when := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name    string
		offset  int
		wantOff int
		wantNm  string
	}{
		{"Asia/Shanghai", 8 * 3600, 8 * 3600, "CST"},
		{"Europe/Berlin", 3600, 2 * 3600, "CEST"}, // summer: the rules, not the offset given
		{"Nowhere/Atlantis", 5*3600 + 1800, 5*3600 + 1800, "Nowhere/Atlantis"},
		{"", -4 * 3600, -4 * 3600, "UTC-04:00"},
		{"UTC", 0, 0, "UTC"},
	} {
		loc := zoneFor(c.name, c.offset)
		nm, off := when.In(loc).Zone()
		if c.name == "Europe/Berlin" || c.name == "Asia/Shanghai" {
			if _, err := time.LoadLocation(c.name); err != nil {
				// No zone database here: the offset as given.
				if off != c.offset {
					t.Errorf("%s without zoneinfo: offset %d", c.name, off)
				}
				continue
			}
		}
		if off != c.wantOff || nm != c.wantNm {
			t.Errorf("zoneFor(%q, %d) at %v = %s %d, want %s %d", c.name, c.offset, when, nm, off, c.wantNm, c.wantOff)
		}
	}
}

// TestSetTimeZone runs SetTimeZone in a child process of the test binary:
// it sets time.Local, which the apps do before anything runs, but in this
// process goroutines left by other tests read the time meanwhile (a data
// race under -race).
func TestSetTimeZone(t *testing.T) {
	if os.Getenv("REMOHOP_TZ_CHILD") == "1" {
		SetTimeZone("", 9*3600)
		if _, off := time.Now().Zone(); off != 9*3600 {
			fmt.Printf("local offset %d after SetTimeZone\n", off)
			os.Exit(1)
		}
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSetTimeZone$")
	cmd.Env = append(os.Environ(), "REMOHOP_TZ_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
