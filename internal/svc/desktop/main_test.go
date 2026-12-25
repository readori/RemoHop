package desktop

import (
	"io"
	"log"
	"os"
	"testing"

	"github.com/jezek/xgb"
)

func TestMain(m *testing.M) {
	// xgb complains about the missing ~/.Xauthority on every connection to
	// the test's private Xvfb.
	xgb.Logger = log.New(io.Discard, "", 0)
	// The tests keep no test results of encoders from one run to the
	// next, and write nothing into the developer's own settings; the
	// tests of that file name one themselves (keepProbesIn).
	probeStoreFile = func() string { return "" }
	os.Exit(m.Run())
}
