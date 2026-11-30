package desktop

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestKeyForceKinds: a command reaches ffmpeg's zmq filter through every
// kind of socket kfMakers offers here, the loopback TCP port included (the
// fallback for a Windows PC where no Unix socket works), and a forcer that
// cannot reach its encoder fails a probe at once, not when ffmpeg ends.
func TestKeyForceKinds(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	if out, _ := exec.Command(ffmpeg, "-hide_banner", "-filters").Output(); !strings.Contains(string(out), " zmq ") {
		t.Skip("this ffmpeg has no zmq filter")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	names := kfKindNames()
	makers := kfMakers()
	if len(names) != len(makers) {
		t.Fatalf("%d names for %d kinds", len(names), len(makers))
	}
	for i, m := range makers {
		if names[i] != "loopback TCP" && names[i] != "temporary directory" {
			continue // Windows only
		}
		start := time.Now()
		if err := kfProbe(ctx, ffmpeg, m); err != nil {
			t.Errorf("%s: %v", names[i], err)
		} else {
			t.Logf("%s: a command reached the filter in %v", names[i], time.Since(start).Round(time.Millisecond))
		}
	}

	// A socket nothing binds: the forcer gives up after its dial wait.
	start := time.Now()
	err = kfProbe(ctx, ffmpeg, func() (*keyForcer, error) {
		k, err := newKeyForcer()
		if err == nil {
			k.sock += "-nobody"
		}
		return k, err
	})
	if err == nil {
		t.Fatal("a probe whose forcer dials a socket nobody binds passed")
	}
	if d := time.Since(start); d > kfProbeDial+3*time.Second {
		t.Errorf("the failing probe took %v (ffmpeg's -t is 15 s): %v", d, err)
	}
}

// TestKeyForceSweep: socket directories an earlier run left are removed
// when old, a fresh one (another encoder's) is kept, and close removes
// the forcer's directory with a file named like its socket in it.
func TestKeyForceSweep(t *testing.T) {
	base := t.TempDir()
	old := filepath.Join(base, "remohop-kf-old")
	fresh := filepath.Join(base, "remohop-kf-fresh")
	other := filepath.Join(base, "unrelated")
	for _, d := range []string{old, fresh, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(d, "s"), nil, 0o600)
	}
	past := time.Now().Add(-kfStale - time.Hour)
	os.Chtimes(old, past, past)
	os.Chtimes(other, past, past)
	k, err := newKeyForcerIn(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("an old socket directory is still there: %v", err)
	}
	for _, d := range []string{fresh, other} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s went: %v", d, err)
		}
	}
	os.WriteFile(k.sock, nil, 0o600)
	k.close()
	if _, err := os.Stat(k.dir); !os.IsNotExist(err) {
		t.Errorf("close left %s: %v", k.dir, err)
	}
}
