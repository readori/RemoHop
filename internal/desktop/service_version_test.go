package desktop

import (
	"strings"
	"testing"
)

// Whether the service is offered an update: a release older than the app,
// and anything that is not a release (a test build said
// "1.0.10-test+4f68ddd" and was taken for up to date), unless it is the
// app's own version exactly.
func TestServiceBehind(t *testing.T) {
	for _, c := range []struct {
		current, svc string
		want         bool
	}{
		{"v1.0.12", "v1.0.12", false},
		{"v1.0.12", "v1.0.11", true},
		{"v1.0.12", "v1.0.13", false},
		{"v1.0.12", "v1.0.12-rc.1", true},
		{"v1.0.12-rc.2", "v1.0.12-rc.1", true},
		{"v1.0.12-rc.1", "v1.0.12", false},
		{"v1.0.12", "1.0.10-test+4f68ddd", true},
		{"v1.0.12", "v1.0.12-3-gabc1234", true},
		{"v1.0.12", "v1.0.12-dirty", true},
		{"v1.0.12", "dev", true},
		{"v1.0.12", "garbage!", true},
		{"v1.0.12", "", false}, // the service could not be asked
		// A test or development app: nothing known to be newer to update to.
		{"1.0.10-test+4f68ddd", "1.0.10-test+4f68ddd", false},
		{"1.0.10-test+4f68ddd", "v1.0.9", false},
		{"dev", "garbage", false},
	} {
		if got := serviceBehind(c.current, c.svc); got != c.want {
			t.Errorf("serviceBehind(%q, %q) = %v, want %v", c.current, c.svc, got, c.want)
		}
	}
}

// The state the app shows: the service's test build is offered an update
// (the case seen on a Windows 10 PC), once; a service that runs but does not
// answer this app shows as an older version.
func TestOutdatedVersion(t *testing.T) {
	var u unattendedCache
	svc := parseVersionOutput("remohop 1.0.10-test+4f68ddd\r\n")
	if got := u.outdatedVersion(nil, "v1.0.12", svc); got != "1.0.10-test+4f68ddd" {
		t.Fatalf("a test-build service: outdated %q", got)
	}
	if got := u.outdatedVersion(nil, "v1.0.12", "v1.0.11"); got != "v1.0.11" {
		t.Fatalf("an older release: outdated %q", got)
	}
	if got := u.outdatedVersion(nil, "v1.0.12", "v1.0.12"); got != "" {
		t.Fatalf("the same release: outdated %q", got)
	}
	// Updated, and the service still says the same test build: not
	// offered again.
	u.svcTried = svc
	if got := u.outdatedVersion(nil, "v1.0.12", svc); got != "" {
		t.Fatalf("after an update that left the version as it was: outdated %q", got)
	}
	// But an older release still is (the update did not happen).
	u.svcTried = "v1.0.11"
	if got := u.outdatedVersion(nil, "v1.0.12", "v1.0.11"); got != "v1.0.11" {
		t.Fatalf("an older release after a failed update: outdated %q", got)
	}
	// Running but not answering this app.
	u = unattendedCache{svcStale: true}
	if got := u.outdatedVersion(nil, "v1.0.12", "v1.0.12"); got != "?" {
		t.Fatalf("a service that does not answer: outdated %q", got)
	}
	if got := u.outdatedVersion(nil, "v1.0.12", svc); got != svc {
		t.Fatalf("a test build that does not answer: outdated %q", got)
	}
}

// What the administrator step says when no host answers on the service's
// control channel.
func TestNotAnsweringMessage(t *testing.T) {
	for _, c := range []struct {
		installed, running, oldSocket bool
		code                          string
		has                           string
	}{
		{true, true, false, codeServiceOutdated, "older version"},
		{true, true, true, codeServiceOutdated, "host.sock"},
		{true, false, true, "", ""},
		{false, false, false, "", ""},
	} {
		code, msg := notAnsweringMessage(c.installed, c.running, c.oldSocket)
		if code != c.code || !strings.Contains(msg, c.has) || strings.Contains(msg, "no host is running") {
			t.Errorf("installed %v running %v old socket %v: %q %q", c.installed, c.running, c.oldSocket, code, msg)
		}
	}
}

// TestServiceUpdatedOnlyOnSuccess: the loop guard is set by a finished
// update, which also clears "does not answer".
func TestServiceUpdatedOnlyOnSuccess(t *testing.T) {
	unattended.mu.Lock()
	tried, stale := unattended.svcTried, unattended.svcStale
	unattended.svcTried, unattended.svcStale = "", true
	unattended.mu.Unlock()
	defer func() {
		unattended.mu.Lock()
		unattended.svcTried, unattended.svcStale = tried, stale
		unattended.mu.Unlock()
	}()
	serviceUpdated("1.0.10-test+4f68ddd")
	unattended.mu.Lock()
	defer unattended.mu.Unlock()
	if unattended.svcTried != "1.0.10-test+4f68ddd" || unattended.svcStale {
		t.Fatalf("after a finished update: tried %q, stale %v", unattended.svcTried, unattended.svcStale)
	}
}
