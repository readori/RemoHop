package desktop

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
)

// The host's recording of a desktop session on a grant that records
// (grant.Grant.Record, `remohop host grant --record`). The host writes the
// video it sends this session's viewer, as it sends it, to a fragmented
// MP4 with Recorder: no re-encoding, and a new file when the codec or the
// size changes. What the viewer is sent is what the recording holds: the
// part of the screen the viewer zoomed into (roi.go), the quality and
// monitor it chose. The pointer is kept in the video while the recording
// runs, as the viewer's own recording does. Audio is not recorded.
//
// The host daemon says where the file goes, writes the audit log and
// tells the people at the computer and the recording sinks
// (hostd.Session.StartRecording). Writing to the disk happens on a
// goroutine of its own: the session never waits for it.

// maxHostRecording bounds the host's recording of one desktop session,
// all its files together. Past it the recording stops and the session
// goes on unrecorded, as a terminal's recording does at grant.MaxCast.
const maxHostRecording int64 = 2 << 30

// hostRecLimitExit is how a recording that reached its size limit ended
// (the words a terminal recording writes in the same case).
const hostRecLimitExit = "recording stopped: size limit reached"

// hostRecQueue and hostRecQueueBytes are how many frames, and how many
// bytes of them, may wait for the disk. When it falls further behind,
// frames are left out of the recording up to the next key frame.
const (
	hostRecQueue      = 256
	hostRecQueueBytes = 64 << 20
)

// hostRecSlack is room kept under the size limit for the MP4 boxes around
// a frame and the header of a new file.
const hostRecSlack = 16 << 10

// hostRec is a running recording. Its methods other than the writer's
// are called on the session's goroutine; a nil *hostRec records nothing.
type hostRec struct {
	path string
	// ended tells the host the recording ended (FileRecording.End).
	ended func(files []string, exit string)
	rec   *Recorder
	max   int64
	q     chan hostRecItem
	done  chan struct{}
	once  sync.Once

	// The session's goroutine.
	hello  *Hello // the stream the last Hello announced
	gap    bool   // frames were left out: go on at a key frame
	closed bool

	over   atomic.Bool   // the recording ended early (size limit, an error)
	left   atomic.Uint64 // frames left out because the disk fell behind
	queued atomic.Int64  // bytes of frames waiting for the disk
}

type hostRecItem struct {
	hello *Hello // a new stream; or a frame:
	key   bool
	pts   time.Duration
	data  []byte
}

// startHostRec starts recording the session on c if it stands on a grant
// that records; otherwise it returns nil.
func startHostRec(c *peer.Conn, title string) *hostRec {
	sess := hostd.SessionOf(c)
	if sess == nil {
		return nil
	}
	fr := sess.StartRecording("desktop", title, hostd.FormatMP4, ".mp4")
	if fr == nil {
		return nil
	}
	return newHostRec(fr.Path, fr.End, hostRecMax)
}

// hostRecMax is maxHostRecording; tests lower it.
var hostRecMax = maxHostRecording

// newHostRec records to path, at most max bytes, and calls ended once
// when the recording is over.
func newHostRec(path string, ended func(files []string, exit string), max int64) *hostRec {
	rec, err := NewRecorder(path, false)
	if err != nil {
		slog.Warn("desktop: could not start the session's recording", "file", path, "err", err)
		ended(nil, "recording failed: "+err.Error())
		return nil
	}
	slog.Info("desktop: recording the session for its grant", "file", path)
	r := &hostRec{path: path, ended: ended, rec: rec, max: max, q: make(chan hostRecItem, hostRecQueue), done: make(chan struct{})}
	go r.write()
	return r
}

// active says the recording runs: the pointer stays in the video.
func (r *hostRec) active() bool { return r != nil && !r.closed && !r.over.Load() }

// stream records the stream parameters of a Hello the viewer was sent.
func (r *hostRec) stream(h Hello) {
	if !r.active() {
		return
	}
	// Only what Recorder uses, with a copy of the codec configuration:
	// the session keeps its own.
	r.hello = &Hello{Codec: h.Codec, Width: h.Width, Height: h.Height, FPS: h.FPS, CodecConfig: bytes.Clone(h.CodecConfig)}
	if !r.gap {
		r.put(hostRecItem{hello: r.hello})
	}
}

// frame records a frame the viewer was sent. pts is its presentation
// time (frameHeader.pts, microseconds); data is not changed afterwards.
func (r *hostRec) frame(key bool, pts int64, data []byte) {
	if !r.active() {
		return
	}
	if r.gap {
		// Go on at a key frame, after the stream it belongs to.
		if !key || r.hello == nil || cap(r.q)-len(r.q) < 2 {
			r.left.Add(1)
			return
		}
		r.gap = false
		r.put(hostRecItem{hello: r.hello})
	}
	r.put(hostRecItem{key: key, pts: time.Duration(pts) * time.Microsecond, data: data})
}

func (r *hostRec) put(it hostRecItem) {
	n := int64(len(it.data))
	if r.queued.Load()+n > hostRecQueueBytes {
		r.gap = true
		r.left.Add(1)
		return
	}
	r.queued.Add(n)
	select {
	case r.q <- it:
	default:
		r.queued.Add(-n)
		r.gap = true
		r.left.Add(1)
	}
}

// write is the recording's goroutine.
func (r *hostRec) write() {
	defer close(r.done)
	for it := range r.q {
		r.queued.Add(-int64(len(it.data)))
		if r.over.Load() {
			continue
		}
		var err error
		switch {
		case it.hello != nil:
			err = r.rec.SetStream(*it.hello)
		case r.rec.Size()+int64(len(it.data))+hostRecSlack > r.max:
			slog.Warn("desktop: the session's recording reached its size limit and stopped; the session goes on", "file", r.path, "limit", r.max)
			r.finish(hostRecLimitExit)
			continue
		default:
			err = r.rec.WriteFrame(&Frame{Key: it.key, PTS: it.pts, Data: it.data})
		}
		if err != nil {
			slog.Warn("desktop: the session's recording failed; the session goes on", "file", r.path, "err", err)
			r.finish("recording stopped: " + err.Error())
		}
	}
}

// finish closes the recording's files and tells the host it ended.
func (r *hostRec) finish(exit string) {
	r.once.Do(func() {
		r.over.Store(true)
		if err := r.rec.Close(); err != nil && !strings.HasPrefix(exit, "recording ") {
			exit = "recording stopped: " + err.Error()
		}
		if n := r.left.Load(); n > 0 {
			slog.Info("desktop: frames left out of the session's recording while the disk was behind", "file", r.path, "frames", n)
		}
		r.ended(r.rec.Files(), exit)
	})
}

// end ends the recording with the session; err is how the session ended.
func (r *hostRec) end(err error) {
	if r == nil || r.closed {
		return
	}
	r.closed = true
	close(r.q)
	<-r.done
	exit := "the session ended"
	if err != nil {
		exit += ": " + err.Error()
	}
	r.finish(exit)
}
