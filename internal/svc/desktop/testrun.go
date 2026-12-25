package desktop

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// A host finds out what works on its machine with test runs: of every
// encoder, of Desktop Duplication, of each chain between the two, of the
// socket that asks for key frames. One takes from a fraction of a second
// to a few seconds (a GPU encoder opens its driver, and Windows scans the
// program it runs in), and a session that comes before the host's start
// has made them (warmEncoders) waits for them one after the other. On a
// PC with Quick Sync a first session waited 18 s for its first picture,
// and nothing in the log said which run took them.
//
// testRan logs one test run: which, how long it took and what came of it.
// The first time a test runs in the process it is logged for everyone,
// and with debug logging after that: a test that failed is made again
// every failedProbeLife, in the background, for as long as the host runs.

// testsLogged holds the names of the tests that have been logged once.
var testsLogged sync.Map

func testRan(of string, start time.Time, problem string) {
	level := slog.LevelDebug
	if _, seen := testsLogged.LoadOrStore(of, true); !seen {
		level = slog.LevelInfo
	}
	result := "works"
	if problem != "" {
		result = "does not work: " + problem
	}
	slog.Log(context.Background(), level, "desktop: test run", "of", of,
		"took", time.Since(start).Round(time.Millisecond).String(), "result", result)
}

// problemOf is err's text for testRan, "" for none.
func problemOf(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
