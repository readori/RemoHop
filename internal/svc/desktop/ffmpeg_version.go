package desktop

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/ffmpeg"
	"github.com/readori/RemoHop/internal/nowindow"
)

// inputQueueOption reports whether ffmpeg accepts -thread_queue_size as an
// input option, given the first line of its -version output (or just the
// version). ffmpeg 9.1 and later reject it; unknown versions (git builds,
// empty or unparseable text) are treated as not accepting it.
func inputQueueOption(version string) bool {
	s := strings.TrimSpace(version)
	if rest, ok := strings.CutPrefix(s, "ffmpeg version"); ok {
		s = strings.TrimSpace(rest)
	}
	if len(s) > 1 && (s[0] == 'n' || s[0] == 'N') && s[1] >= '0' && s[1] <= '9' {
		s = s[1:]
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return false
	}
	major, err := strconv.Atoi(s[:i])
	if err != nil {
		return false
	}
	if major != 9 {
		return major < 9
	}
	// Major 9: only 9.0 (or a bare 9) still accepts it.
	rest := s[i:]
	if !strings.HasPrefix(rest, ".") {
		return true
	}
	rest = rest[1:]
	j := 0
	for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
		j++
	}
	if j == 0 {
		return true
	}
	minor, err := strconv.Atoi(rest[:j])
	if err != nil {
		return false
	}
	return minor == 0
}

// ffmpegVersion looks up the version line of an ffmpeg binary; a variable so
// tests can replace it.
var ffmpegVersion = func(path string) string {
	return ffmpeg.Version(context.Background(), path)
}

// inputQueueKey names one ffmpeg binary: its path, size and modification
// time (of the file a symlink points to). A host daemon runs for weeks, and
// an upgrade in place (brew upgrade, apt) from 9.0 to 9.1 must not keep the
// old answer.
type inputQueueKey struct {
	path  string
	size  int64
	mtime time.Time
}

var inputQueueCache sync.Map // inputQueueKey -> bool

// inputQueueOptionFor is inputQueueOption for the ffmpeg at path, running
// ffmpeg -version at most once per binary.
func inputQueueOptionFor(path string) bool {
	key := inputQueueKey{path: path}
	if fi, err := os.Stat(path); err == nil {
		key.size, key.mtime = fi.Size(), fi.ModTime()
	}
	if v, ok := inputQueueCache.Load(key); ok {
		return v.(bool)
	}
	ok, known := ffmpegQueueProbe(path)
	if !known {
		ok = inputQueueOption(ffmpegVersion(path))
	}
	inputQueueCache.Store(key, ok)
	return ok
}

// ffmpegQueueProbe asks the ffmpeg at path itself whether it takes
// -thread_queue_size as an input option, by running it with one on a
// second of a synthetic source: accepts if it ran, not if it said that the
// option belongs to an output. known is false when the run tells neither
// (it failed for another reason); the version then decides. The version
// alone was not enough: a host with ffmpeg 9.1 still passed the option,
// and could not capture the screen. A variable so tests can replace it.
var ffmpegQueueProbe = func(path string) (accepts, known bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := nowindow.Set(exec.CommandContext(ctx, path, "-hide_banner", "-nostdin", "-loglevel", "error",
		"-thread_queue_size", "2", "-f", "lavfi", "-i", "nullsrc=s=16x16:r=1:d=1", "-frames:v", "1", "-f", "null", "-")).CombinedOutput()
	if err == nil {
		return true, true
	}
	if ctx.Err() == nil && queueOptionRefused(string(out)) {
		return false, true
	}
	return false, false
}

// queueOptionRefused reports whether ffmpeg's error output says it does
// not take -thread_queue_size as an input option.
func queueOptionRefused(stderr string) bool {
	return strings.Contains(stderr, "thread_queue_size") && strings.Contains(stderr, "cannot be applied to input")
}

// captureQueueOption is inputQueueOptionFor the ffmpeg that will run; false
// when there is none.
func captureQueueOption() bool {
	p, err := ffmpegPath()
	if err != nil {
		return false
	}
	return inputQueueOptionFor(p)
}
