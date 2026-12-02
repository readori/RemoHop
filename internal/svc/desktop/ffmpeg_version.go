package desktop

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/ffmpeg"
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
	ok := inputQueueOption(ffmpegVersion(path))
	inputQueueCache.Store(key, ok)
	return ok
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
