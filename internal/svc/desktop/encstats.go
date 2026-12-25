package desktop

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/nowindow"
)

// Capture and encode times.
//
// The host knows when each frame was captured (the capture device's
// wall-clock timestamp, see onFrame) and when it came out of the encoder,
// and reports the difference as HostStats.PipelineMS. To tell which half
// is slow, the encoder also writes a line to its standard error for every
// frame just before encoding it (ffmpeg's -stats_enc_pre, ffmpeg 6.1 and
// newer), with the frame's timestamp: the time that line arrives splits
// the pipeline into capture (capture, colour conversion, scaling and any
// copy between GPU and CPU, up to the encoder's input) and encode (the
// encoder and the pipe to the host). The line is flushed as it is
// written, so it arrives within a fraction of a millisecond. An ffmpeg
// without the option (encStatsWorks) reports the total only.

// encStatsPrefix starts the lines the encoder writes for the host.
const encStatsPrefix = "remohop-enc "

// encStatsArgs make ffmpeg write a line with the timestamp (in the
// encoder's time base, milliseconds) of every frame it is about to encode
// to its standard error.
func encStatsArgs() []string {
	return []string{"-stats_enc_pre", "pipe:2", "-stats_enc_pre_fmt", encStatsPrefix + "{pts}"}
}

// encTimes splits an encoder's standard error: the lines encStatsArgs asks
// for are noted with the time they arrive, everything else goes to rest.
type encTimes struct {
	rest io.Writer
	now  func() time.Time // a variable for tests

	mu   sync.Mutex
	line []byte
	// ring holds the latest frames' timestamps (milliseconds) and arrival
	// times; frames come out of the encoder in order and a few frames
	// behind at most.
	ring [64]encTime
	next int
}

type encTime struct {
	ms int64
	at time.Time
}

func newEncTimes(rest io.Writer) *encTimes { return &encTimes{rest: rest, now: time.Now} }

func (e *encTimes) Write(p []byte) (int, error) {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if len(e.line) < 4096 {
				e.line = append(e.line, p...)
			}
			break
		}
		l := p[:i+1]
		if len(e.line) > 0 {
			l = append(e.line, l...)
			e.line = e.line[:0]
		}
		p = p[i+1:]
		if rest, ok := bytes.CutPrefix(l, []byte(encStatsPrefix)); ok {
			if ms, err := strconv.ParseInt(string(bytes.TrimSpace(rest)), 10, 64); err == nil {
				e.ring[e.next%len(e.ring)] = encTime{ms: ms, at: now}
				e.next++
				continue
			}
		}
		e.rest.Write(l)
	}
	return n, nil
}

// at is when the frame with timestamp ptsUS (microseconds) went into the
// encoder, if it was noted.
func (e *encTimes) at(ptsUS int64) (time.Time, bool) {
	if ptsUS%1000 != 0 {
		return time.Time{}, false
	}
	ms := ptsUS / 1000
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := 1; i <= len(e.ring) && i <= e.next; i++ {
		if t := e.ring[(e.next-i)%len(e.ring)]; t.ms == ms {
			return t.at, true
		}
	}
	return time.Time{}, false
}

var (
	encStatsMu    sync.Mutex
	encStatsCache = map[string]probed{}
)

// encStatsWorks reports whether ffmpeg takes encStatsArgs (6.1 and newer
// do). The answer is kept while the binary stays the same.
func encStatsWorks(ctx context.Context, ffmpeg string) bool {
	if ffmpeg == "" {
		return false
	}
	encStatsMu.Lock()
	defer encStatsMu.Unlock()
	bin := stampOf(ffmpeg)
	if p, ok := encStatsCache[ffmpeg]; ok && p.bin.current(bin, p.at, failedProbeLife) {
		return p.err == nil
	}
	start := time.Now()
	err := encStatsProbe(ctx, ffmpeg)
	if ctx.Err() != nil {
		return false
	}
	testRan("the time each frame reaches the encoder", start, problemOf(err))
	if err != nil {
		// Once per ffmpeg program (the answer is kept): without it the
		// HUD shows capture and encoding as one number ("采集+编码"), and
		// a slow capture cannot be told from a slow encoder. Worth seeing
		// in the service log, not only with debug logging.
		slog.Info("desktop: ffmpeg cannot report when frames reach the encoder; stats show capture and encoding as one", "ffmpeg", ffmpeg, "err", err)
	}
	encStatsCache[ffmpeg] = probed{err: err, at: time.Now(), bin: bin}
	return err == nil
}

func encStatsProbe(ctx context.Context, ffmpeg string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	args := append([]string{"-hide_banner", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=gray:s=64x64:r=10", "-frames:v", "2", "-enc_time_base", "1:1000"}, encStatsArgs()...)
	args = append(args, "-f", "null", "-")
	var stderr bytes.Buffer
	cmd := nowindow.Set(exec.CommandContext(ctx, ffmpeg, args...))
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return errors.New(lastLine(stderr.String(), err.Error()))
	}
	if !bytes.Contains(stderr.Bytes(), []byte(encStatsPrefix+"100")) {
		return errors.New("no per-frame lines on standard error")
	}
	return nil
}
