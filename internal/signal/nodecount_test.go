package signal

import (
	"testing"
	"time"
)

// TestNodeCountIsBoundedForTheSession: what a relay node may have a
// session count for is bounded over the session's whole life, however
// many times it reports. Bounded for each report, a megabyte was allowed
// every time, and one report may name the same session many times.
func TestNodeCountIsBoundedForTheSession(t *testing.T) {
	const rate = 10_000 // bytes a second
	start := time.Unix(1_800_000_000, 0)
	sess := &nodeSession{rate: rate, start: start, heard: start}

	// A node that counts honestly is believed in full.
	now := start
	var counted int64
	for i := 1; i <= 60; i++ {
		now = start.Add(time.Duration(i) * time.Second)
		counted += sess.countLocked(int64(i)*rate, now)
	}
	if counted != 60*rate || sess.bytes != counted {
		t.Fatalf("an honest node's %d bytes were counted as %d", 60*rate, counted)
	}

	// One that names the session 128 times in a report, a megabyte more
	// each time, gets no further than the session's rate allows.
	limit := int64(rate)*2*61 + 1<<20
	for i := 1; i <= 128; i++ {
		counted += sess.countLocked(60*rate+int64(i)<<20, now)
	}
	if counted > limit {
		t.Errorf("a session of 60 s at %d B/s was counted for %d bytes, over the %d its rate allows", rate, counted, limit)
	}
	// A count that goes down changes nothing.
	if d := sess.countLocked(1, now); d != 0 {
		t.Errorf("a count that went down added %d bytes", d)
	}
}
