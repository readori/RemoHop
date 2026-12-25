package desktop

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// testRunSink collects the "test run" log lines: their level and what they
// say.
type testRunSink struct {
	slog.Handler
	mu   *sync.Mutex
	seen *[]string
}

func (testRunSink) Enabled(context.Context, slog.Level) bool { return true }

func (s testRunSink) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "desktop: test run" {
		return nil
	}
	line := r.Level.String()
	r.Attrs(func(a slog.Attr) bool {
		line += " " + a.Key + "=" + a.Value.String()
		return true
	})
	s.mu.Lock()
	*s.seen = append(*s.seen, line)
	s.mu.Unlock()
	return nil
}

func sinkTestRuns(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	old := slog.Default()
	slog.SetDefault(slog.New(testRunSink{Handler: slog.NewTextHandler(io.Discard, nil), mu: &mu, seen: &seen}))
	t.Cleanup(func() { slog.SetDefault(old) })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// A test run is logged for everyone the first time, with what it tested,
// the time it took and what came of it, and with debug logging after that:
// failed ones are made again every two minutes for as long as the host runs.
func TestTestRanLogsOnceForEveryone(t *testing.T) {
	lines := sinkTestRuns(t)
	name := "the test of testRan " + t.Name()
	testRan(name, time.Now().Add(-1500*time.Millisecond), "")
	testRan(name, time.Now(), "no such device")
	got := lines()
	if len(got) != 2 {
		t.Fatalf("%d lines: %q", len(got), got)
	}
	if !strings.HasPrefix(got[0], "INFO ") || !strings.Contains(got[0], "of="+name) ||
		!strings.Contains(got[0], "took=1.5") || !strings.Contains(got[0], "result=works") {
		t.Errorf("first run: %q", got[0])
	}
	if !strings.HasPrefix(got[1], "DEBUG ") || !strings.Contains(got[1], "result=does not work: no such device") {
		t.Errorf("second run: %q", got[1])
	}
}

// The host's start makes every test run that a session's start waits for:
// a session of each kind of viewer that comes after it runs ffmpeg for
// none, and each run was logged with its time. The host here has a GPU
// encoder for AV1 only, so a viewer without AV1 gets another encoder than
// a current one does, after test runs of its own.
func TestWarmEncodersLeavesASessionNoTestRuns(t *testing.T) {
	lines := sinkTestRuns(t)
	dir := t.TempDir()
	ffmpeg, runs := countingFFmpeg(t, dir, []string{"av1_nvenc", "hevc_nvenc", "h264_nvenc", "libx264"}, []string{"av1_nvenc", "libx264"})
	t.Setenv("REMOHOP_FFMPEG", ffmpeg)
	defer warming.Store(warming.Swap(false))
	ctx := context.Background()
	warmEncoders(ctx)
	warmed := countRuns(runs)
	if warmed == 0 {
		t.Fatal("the host's start ran no test")
	}

	// What newHostSession asks, for every kind of viewer.
	for _, v := range []struct {
		decode []string
		want   string
	}{
		{[]string{codecAV1, codecHEVC, codecH264}, "av1_nvenc"},
		{[]string{codecAV1, codecH264}, "av1_nvenc"},
		{[]string{codecHEVC, codecH264}, "libx264"},
		{[]string{codecH264}, "libx264"},
	} {
		before := countRuns(runs)
		e, err := selectEncoder(ctx, ffmpeg, encRequest{decode: v.decode})
		if err != nil || e.name != v.want {
			t.Fatalf("viewer that decodes %v: %v %v, want %s", v.decode, e, err, v.want)
		}
		if n := countRuns(runs); n != before {
			t.Errorf("viewer that decodes %v: its session ran ffmpeg %d times for the choice of encoder", v.decode, n-before)
		}
	}
	keyForceWorks(ctx, ffmpeg)
	encStatsWorks(ctx, ffmpeg)
	if n := countRuns(runs); n != warmed {
		t.Errorf("a session after the host's start ran ffmpeg %d more times", n-warmed)
	}

	said := strings.Join(lines(), "\n")
	for _, want := range []string{"of=ffmpeg's list of encoders", "of=encoder av1_nvenc", "of=encoder hevc_nvenc", "of=encoder libx264",
		"of=key frames on demand", "of=the time each frame reaches the encoder"} {
		if !strings.Contains(said, want) {
			t.Errorf("no line for %q in:\n%s", want, said)
		}
	}
}
