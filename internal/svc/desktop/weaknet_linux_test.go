package desktop

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// The weak-network benchmark: whole sessions (an Xvfb screen of scrolling
// text, x11grab, libx264, QUIC, the Go client standing in for the viewer)
// over links that are narrow, lossy, jittery or change their bandwidth
// under the session (shapednet_test.go), and what the viewer gets from
// each: frames a second, how late they are, how often and how long the
// picture stands still, and what the host did about it (restarts, key
// frames, the bitrate it chose).
//
//	REMOHOP_WEAKNET_REPORT=1 go test ./internal/svc/desktop -run TestWeakNetReportXvfb -v -count=1 -timeout 30m
//
// REMOHOP_WEAKNET_REPORT=/some/dir also writes one JSON file per profile
// there (the per-second timeline included). REMOHOP_WEAKNET_PROFILES=a,b
// runs only those, REMOHOP_WEAKNET_DEBUG=1 logs the host's reasoning,
// REMOHOP_WEAKNET_COLD=1 measures a host's first session (see weakSession),
// REMOHOP_WEAKNET_SIZE=1920x1080 and REMOHOP_WEAKNET_FPS
// change the stream (1280x720 at 60 fps: 3.3 Mbit/s of automatic bitrate
// off a fast path, which a 4-core machine encodes with room to spare, so
// that the numbers are the network's and not the encoder's).

// weakFreeze is the gap between two frames counted as a freeze: the
// picture visibly stands still.
const weakFreeze = 200 * time.Millisecond

// linkStep changes a link's bandwidth while a session runs.
type linkStep struct {
	after time.Duration // since the session's first frame
	rate  int64
}

// weakProfile is one network a session is measured over.
type weakProfile struct {
	name  string
	link  linkParams
	steps []linkStep
	d     time.Duration // measured from the first frame
}

// weakProfiles are the networks of the report. All but the two of the
// narrow link and the link that changes have bandwidth to spare (20 Mbit/s
// for a 3.3 Mbit/s stream), so that each shows one impairment. The "far"
// ones are a path between continents: 300 ms there and back, alone and
// with the loss such paths have at busy hours.
func weakProfiles() []weakProfile {
	const ms = time.Millisecond
	return []weakProfile{
		{name: "far-clean-20m-300ms", link: linkParams{rate: 20e6, delay: 150 * ms}, d: 40 * time.Second},
		{name: "far-loss1-20m-300ms", link: linkParams{rate: 20e6, delay: 150 * ms, loss: 0.01}, d: 40 * time.Second},
		{name: "far-loss3-20m-300ms", link: linkParams{rate: 20e6, delay: 150 * ms, loss: 0.03}, d: 40 * time.Second},
		{name: "far-shallow-5m-300ms", link: linkParams{rate: 5e6, delay: 150 * ms, queue: 40 * ms}, d: 40 * time.Second},
		{name: "far-shallow-4m-300ms", link: linkParams{rate: 4e6, delay: 150 * ms, queue: 40 * ms}, d: 40 * time.Second},
		{name: "far-shallow15-5m-300ms", link: linkParams{rate: 5e6, delay: 150 * ms, queue: 15 * ms}, d: 40 * time.Second},
		{name: "far-jitter-loss1-20m-300ms", link: linkParams{rate: 20e6, delay: 120 * ms, jitter: 60 * ms, loss: 0.01}, d: 40 * time.Second},
		{name: "clean-20m-40ms", link: linkParams{rate: 20e6, delay: 20 * ms}, d: 30 * time.Second},
		{name: "loss1-20m-40ms", link: linkParams{rate: 20e6, delay: 20 * ms, loss: 0.01}, d: 30 * time.Second},
		{name: "loss5-20m-40ms", link: linkParams{rate: 20e6, delay: 20 * ms, loss: 0.05}, d: 30 * time.Second},
		{name: "jitter30-20m-40ms", link: linkParams{rate: 20e6, delay: 20 * ms, jitter: 30 * ms}, d: 30 * time.Second},
		{name: "narrow-2m-100ms", link: linkParams{rate: 2e6, delay: 50 * ms}, d: 40 * time.Second},
		{name: "step-20m-3m-20m", link: linkParams{rate: 20e6, delay: 20 * ms}, d: 70 * time.Second,
			steps: []linkStep{{15 * time.Second, 3e6}, {40 * time.Second, 20e6}}},
	}
}

// weakSecond is one second of a measured session.
type weakSecond struct {
	Frames   int     `json:"frames"`
	LatP50   float64 `json:"lat_p50_ms"`
	LatMax   float64 `json:"lat_max_ms"`
	Mbps     float64 `json:"mbps"`
	Target   float64 `json:"target_mbps"` // the host's bitrate target
	Restarts int     `json:"restarts"`
	LinkMbps float64 `json:"link_mbps"`
}

// weakRun is what one session delivered.
type weakRun struct {
	Profile string `json:"profile"`
	Encoder string `json:"encoder"`
	Size    string `json:"size"`
	// FirstFrameMS is from opening the session to its first frame.
	FirstFrameMS float64 `json:"first_frame_ms"`
	Seconds      float64 `json:"seconds"`
	FPS          float64 `json:"fps"`
	Mbps         float64 `json:"mbps"`
	// Latency is from the frame's capture to its arrival at the client.
	Latency Latency `json:"latency_capture_to_received"`
	// Freezes are the gaps over weakFreeze between frames, FrozenMS their
	// sum, MaxGapMS the longest gap.
	Freezes  int     `json:"freezes"`
	FrozenMS float64 `json:"frozen_ms"`
	MaxGapMS float64 `json:"max_gap_ms"`
	// Restarts and their causes, from the host's stats; KeyFrames and
	// Hellos as the client saw them.
	Restarts int `json:"restarts"`
	// RateChanges are the changes of frame rate the host made without a
	// restart (rate.go).
	RateChanges   int            `json:"rate_changes"`
	RestartCounts map[string]int `json:"restart_counts,omitempty"`
	KeyFrames     int            `json:"key_frames"`
	Hellos        int            `json:"hellos"`
	HostDropped   uint64         `json:"host_dropped"`
	Lost          uint64         `json:"lost"`      // frames lost on the way
	Recovered     uint64         `json:"recovered"` // frames parity rebuilt
	Transport     string         `json:"transport"`
	// The host's bitrate target: its lowest, its mean and where it ended.
	MinTargetMbps  float64 `json:"min_target_mbps"`
	MeanTargetMbps float64 `json:"mean_target_mbps"`
	EndTargetMbps  float64 `json:"end_target_mbps"`
	// For a link whose bandwidth drops and comes back: RecoverDownMS is
	// how long after the drop frames were last late (weakLate over the
	// latency before it) or the picture last froze, -1 if it never
	// settled before the bandwidth came back; RecoverUpMS how long after
	// it came back the host's target was within a tenth of what it was
	// before, -1 if it was not by the end.
	RecoverDownMS float64      `json:"recover_down_ms,omitempty"`
	RecoverUpMS   float64      `json:"recover_up_ms,omitempty"`
	PerSecond     []weakSecond `json:"per_second"`
}

// weakLate: a frame this much later than those before the bandwidth
// dropped counts as late (see RecoverDownMS).
const weakLate = 150 * time.Millisecond

func (r weakRun) String() string {
	s := fmt.Sprintf("%-18s %5.1f fps %5.2f Mbit/s | latency p50 %4.0f p95 %4.0f max %5.0f ms | freezes %2d (%5.0f ms, longest %4.0f) | restarts %2d (%3d in place) keys %2d dropped %3d lost %3d | target min %5.2f mean %5.2f end %5.2f | first frame %4.0f ms",
		r.Profile, r.FPS, r.Mbps, r.Latency.P50, r.Latency.P95, r.Latency.Max, r.Freezes, r.FrozenMS, r.MaxGapMS,
		r.Restarts, r.RateChanges, r.KeyFrames, r.HostDropped, r.Lost, r.MinTargetMbps, r.MeanTargetMbps, r.EndTargetMbps, r.FirstFrameMS)
	if r.RecoverDownMS != 0 || r.RecoverUpMS != 0 {
		s += fmt.Sprintf(" | recovered %.0f ms after the drop, %.0f ms after the return", r.RecoverDownMS, r.RecoverUpMS)
	}
	return s
}

// timeline renders the per-second numbers, for the log.
func (r weakRun) timeline() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%3s %4s %6s %6s %6s %6s %5s %4s\n", "s", "fps", "p50", "max", "Mbit", "target", "link", "rst")
	for i, s := range r.PerSecond {
		fmt.Fprintf(&b, "%3d %4d %6.0f %6.0f %6.2f %6.2f %5.1f %4d\n", i, s.Frames, s.LatP50, s.LatMax, s.Mbps, s.Target, s.LinkMbps, s.Restarts)
	}
	return b.String()
}

// weakSession runs one session of the screen at fps over p and measures it
// for p.d from its first frame.
func weakSession(t *testing.T, w, h, fps int, p weakProfile) weakRun {
	t.Helper()
	x := startXvfb(t, w, h)
	scrollText(t, x, w, h)
	// As on a host that has run a session before: its first session tests
	// the encoder's chain for the frame rate in place (rateprobe.go;
	// TestRateProbeXvfb runs that test on this chain), and every session
	// after it starts with the result.
	if ffmpeg, err := ffmpegPath(); err == nil && os.Getenv("REMOHOP_WEAKNET_COLD") == "" {
		chain := rateChain{ffmpeg: ffmpeg, encoder: "libx264", backend: "x11grab"}
		if _, known := rateProbed(chain); !known {
			rateProbeSet(chain, nil, "taken as tested, for the benchmark")
		}
	}
	client, link := shapedPair(t, p.link)
	ctx, cancel := context.WithTimeout(context.Background(), p.d+60*time.Second)
	defer cancel()
	opened := time.Now()
	sess, err := Open(ctx, client, Options{FPS: fps, Codec: codecH264})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	hello := sess.Hello()
	run := weakRun{Profile: p.name, Encoder: hello.Encoder, Size: fmt.Sprintf("%dx%d@%d", hello.Width, hello.Height, fps), Seconds: p.d.Seconds()}

	type arrival struct {
		at  time.Time
		lat time.Duration
		n   int
	}
	type target struct {
		at       time.Time
		bitrate  int64
		restarts int
	}
	var frames []arrival
	var targets []target
	var stats HostStats
	var start, end time.Time
	steps := slices.Clone(p.steps)
	rateAt := []struct {
		at   time.Time
		rate int64
	}{{opened, p.link.rate}}
	for {
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatalf("%s: after %v: %v", p.name, time.Since(opened).Round(time.Millisecond), err)
		}
		now := time.Now()
		if !start.IsZero() {
			for len(steps) > 0 && now.Sub(start) >= steps[0].after {
				link.down.rate.Store(steps[0].rate)
				link.up.rate.Store(steps[0].rate)
				rateAt = append(rateAt, struct {
					at   time.Time
					rate int64
				}{now, steps[0].rate})
				steps = steps[1:]
			}
			if now.After(end) {
				break
			}
		}
		switch {
		case ev.Hello != nil:
			run.Hellos++
		case ev.Stats != nil:
			stats = *ev.Stats
			targets = append(targets, target{now, stats.Bitrate, stats.Restarts})
		case ev.Frame != nil:
			f := ev.Frame
			if start.IsZero() {
				start, end = f.Received, f.Received.Add(p.d)
				run.FirstFrameMS = float64(f.Received.Sub(opened).Microseconds()) / 1000
			}
			if f.Key {
				run.KeyFrames++
			}
			// Host and client share this machine's clock.
			frames = append(frames, arrival{f.Received, f.Received.Sub(f.Capture), len(f.Data)})
		}
	}
	rt := sess.Realtime()
	run.Transport, run.Lost, run.Recovered = rt.Transport, rt.Lost, rt.Recovered
	run.Restarts, run.RestartCounts, run.HostDropped = stats.Restarts, stats.RestartCounts, stats.Dropped
	run.RateChanges = stats.RateChanges

	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	var lat []float64
	bytes := 0
	prev := start
	for _, f := range frames {
		lat = append(lat, ms(f.lat))
		bytes += f.n
		if g := f.at.Sub(prev); g > weakFreeze {
			run.Freezes++
			run.FrozenMS += ms(g)
		}
		run.MaxGapMS = max(run.MaxGapMS, ms(f.at.Sub(prev)))
		prev = f.at
	}
	if g := end.Sub(prev); g > weakFreeze {
		run.Freezes++
		run.FrozenMS += ms(g)
		run.MaxGapMS = max(run.MaxGapMS, ms(g))
	}
	run.FPS = float64(len(frames)) / p.d.Seconds()
	run.Mbps = float64(bytes) * 8 / p.d.Seconds() / 1e6
	run.Latency = summarize(lat)
	if len(targets) > 0 {
		lo, sum := targets[0].bitrate, int64(0)
		for _, tg := range targets {
			lo = min(lo, tg.bitrate)
			sum += tg.bitrate
		}
		run.MinTargetMbps = float64(lo) / 1e6
		run.MeanTargetMbps = float64(sum) / float64(len(targets)) / 1e6
		run.EndTargetMbps = float64(targets[len(targets)-1].bitrate) / 1e6
	}

	// The timeline.
	n := int(p.d / time.Second)
	run.PerSecond = make([]weakSecond, n)
	perLat := make([][]float64, n)
	for _, f := range frames {
		if i := int(f.at.Sub(start) / time.Second); i >= 0 && i < n {
			s := &run.PerSecond[i]
			s.Frames++
			s.Mbps += float64(f.n) * 8 / 1e6
			s.LatMax = max(s.LatMax, ms(f.lat))
			perLat[i] = append(perLat[i], ms(f.lat))
		}
	}
	for i := range run.PerSecond {
		s := &run.PerSecond[i]
		s.LatP50 = summarize(perLat[i]).P50
		at := start.Add(time.Duration(i+1) * time.Second)
		for _, tg := range targets {
			if !tg.at.After(at) {
				s.Target, s.Restarts = float64(tg.bitrate)/1e6, tg.restarts
			}
		}
		for _, r := range rateAt {
			if !r.at.After(at.Add(-time.Second / 2)) {
				s.LinkMbps = float64(r.rate) / 1e6
			}
		}
	}

	// Recovery from a drop of the bandwidth and from its return.
	if len(p.steps) == 2 && len(rateAt) == 3 {
		down, up := rateAt[1].at, rateAt[2].at
		var before []float64
		for _, f := range frames {
			if f.at.Before(down) && f.at.After(down.Add(-5*time.Second)) {
				before = append(before, ms(f.lat))
			}
		}
		base := time.Duration(summarize(before).P50 * float64(time.Millisecond))
		bad := down
		prev := down
		for _, f := range frames {
			if f.at.Before(down) || !f.at.Before(up) {
				continue
			}
			if f.lat > base+weakLate || f.at.Sub(prev) > weakFreeze {
				bad = f.at
			}
			prev = f.at
		}
		run.RecoverDownMS = ms(bad.Sub(down))
		if up.Sub(bad) < 2*time.Second {
			run.RecoverDownMS = -1 // still late when the bandwidth came back
		}
		var want int64
		for _, tg := range targets {
			if tg.at.Before(down) {
				want = tg.bitrate
			}
		}
		run.RecoverUpMS = -1
		for _, tg := range targets {
			if tg.at.After(up) && tg.bitrate*10 >= want*9 {
				run.RecoverUpMS = ms(tg.at.Sub(up))
				break
			}
		}
	}
	return run
}

// weakStream is the stream the benchmark runs: REMOHOP_WEAKNET_SIZE and
// REMOHOP_WEAKNET_FPS, or 1280x720 at 60 fps.
func weakStream() (w, h, fps int) {
	w, h, fps = 1280, 720, 60
	if v := os.Getenv("REMOHOP_WEAKNET_SIZE"); v != "" {
		fmt.Sscanf(v, "%dx%d", &w, &h)
	}
	if v := os.Getenv("REMOHOP_WEAKNET_FPS"); v != "" {
		fmt.Sscan(v, &fps)
	}
	return w, h, fps
}

// TestWeakNetReportXvfb prints the weak-network benchmark. It prints
// numbers, it does not assert targets.
func TestWeakNetReportXvfb(t *testing.T) {
	dir := os.Getenv("REMOHOP_WEAKNET_REPORT")
	if dir == "" {
		t.Skip("set REMOHOP_WEAKNET_REPORT=1 (or to a directory for JSON) to measure sessions over weak networks")
	}
	if dir == "1" {
		dir = ""
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("REMOHOP_WEAKNET_DEBUG") != "" {
		// The host's reasoning, in the log.
		defer slog.SetLogLoggerLevel(slog.SetLogLoggerLevel(slog.LevelDebug))
	}
	only := os.Getenv("REMOHOP_WEAKNET_PROFILES")
	w, h, fps := weakStream()
	var runs []weakRun
	for _, p := range weakProfiles() {
		if only != "" && !slices.Contains(strings.Split(only, ","), p.name) {
			continue
		}
		t.Run(p.name, func(t *testing.T) {
			r := weakSession(t, w, h, fps, p)
			runs = append(runs, r)
			t.Logf("%s\nrestarts by cause: %v\n%s", r, r.RestartCounts, r.timeline())
			if dir != "" {
				b, _ := json.MarshalIndent(r, "", " ")
				if err := os.WriteFile(dir+"/"+p.name+".json", b, 0o644); err != nil {
					t.Error(err)
				}
			}
		})
	}
	var b strings.Builder
	for _, r := range runs {
		b.WriteString(r.String() + "\n")
	}
	t.Logf("%dx%d at %d fps\n%s", w, h, fps, b.String())
}
