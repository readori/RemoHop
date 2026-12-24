package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"maps"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/readori/RemoHop/internal/nowindow"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/inject"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/wire"
)

func init() {
	peer.Handle(ServiceName, serveDesktop)
	// Encoder detection runs once when a host starts, so that its first
	// session does not wait for it.
	hostd.RegisterExtension(func(ctx context.Context, _ *hostd.Host) { warmEncoders(ctx) })
}

// hostViewOnlyEnv makes a host refuse input on every desktop session (and
// in the input service).
const hostViewOnlyEnv = inject.ViewOnlyEnv

const (
	// keyframeSlack: a key frame request is served by the next scheduled
	// key frame if that is at most this far away, instead of restarting
	// the encoder.
	keyframeSlack = 400 * time.Millisecond
	// minRestartGap rate-limits encoder restarts (each costs a key frame
	// and ~100-300 ms of startup), whoever asks for them.
	minRestartGap = time.Second
	// statsEvery is the host stats period.
	statsEvery = time.Second
	// window is the least video, in time, that may be unacknowledged
	// before the host starts dropping; a longer path gets more (flow.go).
	// It bounds end-to-end queueing latency.
	window = 300 * time.Millisecond
	// minWindowFrames keeps very low frame rates workable on long RTTs.
	minWindowFrames = 4
	// bitrate adaptation for automatic bitrate
	backoffFactor  = 0.7
	recoverFactor  = 1.25
	recoverAfter   = 15 * time.Second
	minAutoBitrate = 500_000
	// lanRecoverAfter replaces recoverAfter on the local network, where
	// the automatic bitrate has further to climb back (autoBitrate) and
	// the key frame of each step's encoder restart takes a few
	// milliseconds on the wire: from the floor (floorBitrate) back to the
	// target at 1080p60 takes about 50 s instead of two and a half
	// minutes.
	lanRecoverAfter = 5 * time.Second
	// ceilHold is how long the bitrate stays just below the rate that last
	// caused congestion before probing past it; that rate is remembered for
	// ceilLife (see probeBitrate).
	ceilHold = time.Minute
	ceilLife = 10 * time.Minute
	// Two congestion events within congestionSpan lower the frame rate,
	// not below minAdaptFPS.
	congestionSpan = 10 * time.Second
	minAdaptFPS    = 10
	// dropMemory is how long a lowered rate counts towards the wait before
	// the next probe back up: every rate lowered in it (by congestion or
	// by fitRate) beyond the first doubles the wait, up to eight times
	// (see recoverWait).
	dropMemory = 2 * time.Minute
	// probeFailWindow: a frame rate that is lowered this soon after a
	// probe raised it counts as that probe failing (see noteFPSCeil).
	probeFailWindow = 20 * time.Second
	// keyRestartGap spaces out encoder restarts made only to get a key
	// frame; a request inside it is served when it ends (or by a key frame
	// that comes first), not dropped.
	keyRestartGap = 2 * time.Second
	// startupGrace is how long after the session starts congestion does
	// not lower the bitrate or frame rate.
	startupGrace = 3 * time.Second
	// The frame rate is fitted to what capture and encoder sustain: a
	// pipeline that cannot keep up with its source does not drop frames,
	// it queues them (ffmpeg 7 keeps up to eight frames before each of its
	// decoder, filter and encoder threads), and every queued frame is
	// latency. Measured on a 4-core box, libx264 at 1080p kept up with 47
	// of 60 fps and frames arrived 84 ms after capture; asked for 40 fps,
	// 17 ms. A pipeline whose frames come slower than asked (below
	// fitSlowRatio of the rate) and late (fitLate frame periods plus
	// fitLateMS) for fitHold, starting fitAfter after an encoder start, is
	// given a rate just under what it delivered; the rate is not raised
	// above that again for fitCeilingLife.
	fitAfter       = 3 * time.Second
	fitHold        = 2 * time.Second
	fitSlowRatio   = 0.92
	fitLate        = 2.5
	fitLateMS      = 20
	fitCeilingLife = 2 * time.Minute
	// firstFrameTimeout is how long a freshly started encoder may take to
	// deliver anything. A capture device or encoder that starts but never
	// produces a frame would otherwise leave the viewer waiting forever
	// without a reason.
	firstFrameTimeout = 15 * time.Second
)

func serveDesktop(ctx context.Context, c *peer.Conn, s peer.Stream, raw json.RawMessage) error {
	var opts Options
	err := peer.DecodeReq(raw, &opts)
	if err == nil {
		err = opts.normalize()
	}
	if err != nil {
		writeFatal(s, fmt.Errorf("bad request: %w", err))
		return err
	}
	// A host whose owner turned the input feature off still lets the
	// client watch; it just cannot drive.
	hostOff := !hostd.Allowed(c, perm.Input)
	if opts.Probe {
		return serveProbe(ctx, s, opts, hostOff)
	}
	// The displays stay on while the session runs (macOS and Windows; a
	// no-op elsewhere), and wake for it if they slept.
	defer keepDisplayOn()()
	h, err := newHostSession(ctx, s, opts, hostOff, pathSpeedOf(c))
	if err != nil {
		slog.Warn("desktop: the remote desktop did not open", "err", err)
		writeFatal(s, err)
		return err
	}
	h.conn = c
	// A grant that records has the host record what this viewer is sent
	// (hostrec.go).
	h.rec = startHostRec(c, "remote desktop")
	if q := peer.QUICConn(c); q != nil {
		h.netRTT = func() (time.Duration, time.Duration) {
			st := q.ConnectionStats()
			return st.SmoothedRTT, st.MinRTT
		}
	}
	h.startRealtime(opts)
	// The owner can switch input off (and on again) while the session
	// runs: it applies to this open stream at once, not just to the next.
	stop := watchInput(c, h.setHostInput)
	defer stop()
	h.setHostInput(hostd.Allowed(c, perm.Input)) // a change before the watch began
	refreshProbes(h.ffmpeg)                      // what failed long ago, for the next session
	err = h.run()
	h.rec.end(err)
	return err
}

// fastPathRTT is the largest smallest-round-trip of a path taken to have
// bandwidth to spare (a LAN, Wi-Fi included). Over such a path the
// automatic bitrate is doubled and the encoders get a larger rate-control
// buffer (see autoBitrate and vbv).
const fastPathRTT = 15 * time.Millisecond

// lanRTT is the largest smallest-round-trip of a path that is taken to be
// the local network whatever its addresses look like (a wired LAN or good
// Wi-Fi measures 0.2-5 ms; across a city it is 5 ms and more).
const lanRTT = 3 * time.Millisecond

// pathSpeed is what the host takes the session's path to carry.
type pathSpeed int

const (
	// pathWAN: the internet, a relay, or a path that is not known.
	pathWAN pathSpeed = iota
	// pathFast: a direct path with a LAN-like round trip (fastPathRTT).
	pathFast
	// pathLAN: a fast path that is the local network: the client's
	// address is a private one (hostd's "lan" path) or the round trip is
	// at most lanRTT, and QUIC has lost (next to) no packets. The
	// automatic bitrate may climb much higher here (autoBitrate).
	pathLAN
)

func (p pathSpeed) String() string {
	switch p {
	case pathFast:
		return "fast"
	case pathLAN:
		return "lan"
	}
	return "wan"
}

// pathSpeedOf classifies the session's connection: not relayed, not
// through a websocket bridge, and with a round trip of at most
// fastPathRTT it is a fast path; see pathLAN for the local network. A
// variable so tests can choose.
var pathSpeedOf = func(c *peer.Conn) pathSpeed {
	if c == nil {
		return pathWAN
	}
	kind := ""
	if s := hostd.SessionOf(c); s != nil {
		kind = s.Path()
	}
	if kind == "relayed" || strings.HasPrefix(kind, "relayed ") {
		return pathWAN
	}
	q := peer.QUICConn(c)
	if q == nil {
		return pathWAN
	}
	st := q.ConnectionStats()
	return classifyPath(kind, st.MinRTT, st.PacketsSent, st.PacketsLost)
}

// classifyPath is pathSpeedOf for a direct path of hostd's kind with
// that smallest round trip and QUIC's packet counts so far.
func classifyPath(kind string, minRTT time.Duration, sent, lost uint64) pathSpeed {
	if minRTT <= 0 || minRTT > fastPathRTT {
		return pathWAN
	}
	// More than one packet in a hundred lost is not a clean local link
	// (a weak Wi-Fi signal): it keeps the fast path's bitrate. A session
	// is classified when it starts, after a few dozen packets, so one
	// loss among those is allowed: it would otherwise count as several
	// in a hundred and keep the session off the local network's tier.
	if (kind == "lan" || minRTT <= lanRTT) && lost*100 <= max(sent, 100) {
		return pathLAN
	}
	return pathFast
}

// fastPath reports whether the session's connection runs over a fast
// path (pathFast or pathLAN).
func fastPath(c *peer.Conn) bool { return pathSpeedOf(c) >= pathFast }

// pathSpeed is the session's path as it was classified.
func (h *hostSession) pathSpeed() pathSpeed {
	switch {
	case h.lan:
		return pathLAN
	case h.fast:
		return pathFast
	}
	return pathWAN
}

// watchInput calls fn whenever the host's owner allows or stops allowing
// keyboard and mouse control for the session behind c, until stop is
// called. A variable so tests can drive it.
var watchInput = func(c *peer.Conn, fn func(allowed bool)) (stop func()) {
	return hostd.WatchFeature(c, perm.Input, fn)
}

// hostInputOff is the reason a session has no input when the host's owner
// switched the input feature off.
const hostInputOff = "the host's owner switched keyboard and mouse control off (feature \"input\")"

func writeFatal(s peer.Stream, err error) {
	s.SetWriteDeadline(time.Now().Add(2 * time.Second))
	body, _ := json.Marshal(errorMsg{Error: err.Error()})
	wire.WriteFrame(s, frameError, body)
}

// inputRefusal says why a session may not send input ("" if it may): the
// client asked for view-only, or the host's owner switched input off (with
// the input feature, hostOff, or for the whole host with hostViewOnlyEnv).
func inputRefusal(opts Options, hostOff bool) string {
	switch {
	case opts.ViewOnly:
		return "view-only session"
	case inject.ViewOnly():
		return "the host only allows viewing (" + hostViewOnlyEnv + ")"
	case hostOff:
		return hostInputOff
	}
	return ""
}

// serveProbe answers a probe: what the host would offer, without capturing.
func serveProbe(ctx context.Context, s peer.Stream, opts Options, hostOff bool) error {
	info := HostInfo{OS: runtime.GOOS, Encoders: map[string]string{}}
	ffmpeg, err := sessionFFmpeg()
	if err == nil {
		var spec captureSpec
		if spec, err = discoverCapture(0, opts.FPS); err == nil {
			info.ScreenWidth, info.ScreenHeight = spec.width, spec.height
			info.Displays, info.Warning = spec.displays, spec.warning
			info.InputError = inputRefusal(opts, hostOff)
			if info.InputError == "" {
				if inj, ierr := newInjector(spec); ierr != nil {
					info.InputError = ierr.Error()
				} else {
					inj.close()
				}
			}
			info.Input = info.InputError == ""
			info.Unsupported = unsupportedControls(info.InputError)
			var firstErr error
			for _, codec := range []string{codecAV1, codecHEVC, codecH264} {
				e, eerr := selectEncoder(ctx, ffmpeg, encRequest{codec: codec})
				if eerr == nil {
					info.Encoders[codec] = e.name
				} else if firstErr == nil {
					firstErr = eerr
				}
			}
			if len(info.Encoders) == 0 {
				err = firstErr
			}
		}
	}
	if err != nil {
		writeFatal(s, err)
		return err
	}
	body, _ := json.Marshal(info)
	s.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return wire.WriteFrame(s, frameInfo, body)
}

// encFrame is one frame read from an encoder process: an AV1 temporal unit
// or an H.264 or HEVC access unit, or (config) H.264's avcC or HEVC's hvcC
// record.
type encFrame struct {
	gen    int
	config bool
	data   []byte
	ptsUS  int64
	readAt time.Time
	// encAt is when the frame went into the encoder (encstats.go), zero
	// if that is not known.
	encAt time.Time
}

type encExit struct {
	gen    int
	err    error
	frames int
	// shared: the encoder read a capture shared between sessions, which
	// can end under it (and is started again by the next encoder).
	shared bool
	// gpu: the encoder was fed by the capture's GPU chain.
	gpu bool
	// kf: the encoder ran with the filters for key frames on demand.
	kf bool
	// stalled: the encoder delivered nothing within after of starting and
	// was killed for it (see stall.go); cfg is what it ran with.
	stalled bool
	after   time.Duration
	cfg     encConfig
	// fed is how many frames the capture put into the encoder (-1: not
	// known, the encoder captured itself). A stalled encoder that was
	// fed failed on its own; one that got nothing waited for the capture.
	fed int64
	// own: the encoder said it failed by itself (VideoToolbox in the
	// host could not make its session): the next encoder comes first.
	own bool
}

// encChild is an encoder's process: started here (cmdChild), or by the
// Windows service in the console session (stage 2).
type encChild interface {
	// Kill ends the process (and its group, where there is one).
	Kill()
	// Wait waits for it to end and releases it.
	Wait() error
	Pid() int
}

// cmdChild is an encoder this process started, in its own group.
type cmdChild struct{ cmd *exec.Cmd }

func (c cmdChild) Kill()       { killGroup(c.cmd) }
func (c cmdChild) Wait() error { return c.cmd.Wait() }
func (c cmdChild) Pid() int {
	if c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

// encProc is one running ffmpeg.
type encProc struct {
	gen     int
	cmd     encChild
	stderr  *tailBuffer
	bitrate int64
	fps     int
	// rate is the frame rate the encoder's filters pass now: fps for every
	// frame, less while the session holds it down in place (rate.go);
	// refused: they refused a frame rate, and the session has seen it.
	rate    int
	refused bool
	// rateOK: its filter chain has the filter that drops frames on command
	// (the chain is one where that is known to work, rateprobe.go).
	rateOK bool
	// flv: the encoder writes FLV (H.264, HEVC), not IVF (AV1).
	flv bool

	// release gives back what the process was started with (its place
	// at a shared capture).
	release func()
	// fed reports what an attached capture put into the pipe (see
	// captureSpec.attach); nil for an encoder that captures itself.
	fed    func() (int64, error)
	shared bool
	gpu    bool
	// kf asks the encoder for key frames (nil: it takes a restart).
	kf *keyForcer
	// region is the part of the screen the encoder's frames show now
	// (zero: the whole screen); roiCmd says its crop takes commands, and
	// roiSeen is the last region command whose key frame came (roi.go).
	region  Region
	roiCmd  bool
	roiSeen int64
	// times notes when frames go into the encoder (nil: not known).
	times *encTimes
	// vt is the encoder when it is VideoToolbox in this process
	// (vt_session_darwin.go): cmd is then vt, and its frames come from it
	// rather than from an ffmpeg's output.
	vt *vtRun
	// noCursor: the capture leaves the mouse pointer out, for a client
	// that draws it (cursor.go).
	noCursor bool
	// cfg is what the encoder runs with and args its command line (for
	// the log when it delivers nothing); started is when it started, and
	// stallAfter how long it may take to deliver (stall.go). good: it has
	// delivered a frame to send (noteGood).
	cfg        encConfig
	args       []string
	started    time.Time
	stallAfter time.Duration
	good       bool

	mu     sync.Mutex
	reaped bool
	killed bool          // kill was called: the session stopped it
	done   chan struct{} // closed once reaped
}

// kill takes down the encoder's process group, unless it has already been
// reaped (its PID, and so the group ID, could then belong to someone else).
func (p *encProc) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.killed = true
	if !p.reaped {
		p.cmd.Kill()
	}
	p.release()
	if p.kf != nil {
		p.kf.close()
	}
}

// reap kills and waits for the encoder. Holding mu across Wait is fine: the
// group was just killed, so Wait returns at once.
func (p *encProc) reap() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cmd.Kill()
	p.cmd.Wait()
	p.reaped = true
	p.release()
	if p.kf != nil {
		p.kf.close()
	}
	close(p.done)
}

// wait waits up to d for the process to be gone.
func (p *encProc) wait(d time.Duration) {
	select {
	case <-p.done:
	case <-time.After(d):
	}
}

type hostSession struct {
	ctx    context.Context
	cancel context.CancelFunc
	s      peer.Stream
	opts   Options

	ffmpeg string
	enc    *encoder
	spec   captureSpec
	start  time.Time
	// fast: the connection runs over a fast path (fastPath); lan: over
	// the local network (pathLAN).
	fast, lan bool
	// Real-time mode (realtime.go), owned by run's goroutine.
	rtHost
	// Regions of the screen (roi.go), owned by run's goroutine.
	roiHost

	// Input. The host's owner can take it away and give it back while
	// the session runs (setHostInput): injMu serialises every injection
	// with that and with teardown, and guards the fields below it.
	injMu sync.Mutex
	inj   injector // nil while the session has no input
	// ctlSpec is spec for readControl's goroutine (Lock needs the
	// captured display): run owns spec and copies it here (setSpec).
	ctlSpec captureSpec
	inErr   string // why inj is nil
	hostOff bool   // the owner switched input off
	// viewOnly is what the client asked for when it opened the session.
	viewOnly bool
	// privacyEnded is set, under injMu, once the session's teardown has
	// released its privacy cover: a "privacy" control that readControl
	// still delivers after that must not put it up again.
	privacyEnded bool
	// annotEnded is the same for the session's drawing (annotate.go): a
	// late "annotate" control must not draw again.
	annotEnded bool
	// privacyWatching says privacyWatch runs (under injMu); heard is
	// when the last message from the client arrived (Unix nanoseconds),
	// which the watchdog reads; privacyLost tells run that the watchdog
	// took the cover down, so that a Hello says so.
	privacyWatching bool
	heard           atomic.Int64
	// ctlBusy is set while readControl runs a host control inline
	// (typing a long text, locking): it reads nothing meanwhile, which
	// the watchdog must not take for a client gone quiet.
	ctlBusy     atomic.Bool
	privacyLost chan struct{}
	// privacyWhy is why the host ended privacy mode on its own, for the
	// next Hello (PrivacyEnded); taken by sendHello.
	privacyWhy atomic.Pointer[string]
	// inputOff mirrors hostOff without the lock, so that text being
	// typed stops between characters when input is switched off.
	inputOff atomic.Bool
	// inputChanged tells run to bring input back (an injector needs the
	// capture area, which run owns) and to announce the change.
	inputChanged chan struct{}

	// The pointer drawn by the client (cursor.go). cursorAt is the
	// captured area's top-left for the pointer loop; cursorFailed is how
	// the loop says it cannot read the pointer (true: it cannot even
	// start).
	cursorAt     atomic.Pointer[image.Point]
	cursorFailed chan bool

	frames chan encFrame
	exits  chan encExit
	ctl    chan Control
	out    chan []byte
	wdone  chan struct{}
	werr   error

	// Everything below is owned by run's goroutine.
	proc *encProc
	// next is an encoder started to replace proc (make before break, see
	// startEncoder): proc keeps streaming until next delivers its first
	// frame, a key frame. nextCfg is its avcC record, held until then.
	next            *encProc
	nextCfg         *encFrame
	noOverlap       bool // replacing while proc runs failed once: stop it first
	lastGen         int  // last generation handed out
	lastScreenCheck time.Time
	lastBetterCheck time.Time
	// keyOnly: the pending restart (restartAt) is only for a key frame,
	// so a key frame the encoder sends first makes it unnecessary.
	keyOnly     bool
	gen         int
	helloGen    int      // generation whose hello was sent
	seqHdr      []byte   // AV1: the sequence header OBU
	reduced     bool     // AV1: reduced_still_picture_header
	avc         *AVCInfo // H.264: from the avcC record
	avcC        []byte
	hvc         *HEVCInfo // HEVC: from the hvcC record
	hvcC        []byte
	seq         uint32 // last sequence number assigned
	acked       uint32
	acks        ackClock
	waitKey     bool
	lastKey     time.Time
	lastRestart time.Time
	restartAt   time.Time // pending deferred restart, zero if none
	lastDrop    time.Time
	bitrate     int64 // current target
	fps         int
	// failures are the encoder failures of the last slowFailWindow;
	// captureChanges when encoders exited because the captured screen
	// changed; hwFall the move off a hardware encoder that kept failing
	// (failures.go).
	failures       []encFailure
	captureChanges []time.Time
	hwFall         *hwFallback
	// qsvBoost multiplies Quick Sync's buffer after key frames did not
	// fit it (encParams.qsvBoost).
	qsvBoost int
	// ceilBitrate is the bitrate that last caused link congestion, at
	// ceilAt (see probeBitrate); ceilFails counts probes past it that
	// failed in a row, each doubling the wait before the next.
	ceilBitrate int64
	ceilAt      time.Time
	ceilFails   int
	congestion  []time.Time
	// drops are when a rate was lowered, for the last dropMemory (see
	// recoverWait).
	drops []time.Time
	// delivered: an encoder of this session has delivered a frame (the
	// screen can be captured here). While it cannot be for now (paused,
	// the reason), the session waits and retries (pause).
	delivered   bool
	paused      string
	pausedSince time.Time
	pauseTries  int
	// gpuSuspect: the GPU chain failed in this session; once the default
	// chain works, later sessions are kept off it too (gpuFailed).
	gpuSuspect bool
	// excluded are encoders that produced nothing in this session, and
	// encWarn says which one it uses instead.
	excluded []string
	encWarn  string
	// decode is what the viewer decodes (Options.decodable), less the
	// codecs it reported it cannot decode after all (decode_error).
	decode []string
	// 10-bit video: tenBitWant is what the viewer asks for, tenBitOK
	// whether the encoder and the viewer can do it (updateTenBit),
	// tenBitOff that a 10-bit stream failed in the viewer, and tenBitArgs
	// that the encoder whose arguments are being built encodes 10 bits.
	tenBitWant, tenBitOK, tenBitOff, tenBitArgs bool
	// capChoice: the client may choose the capture (captureChoice when
	// the session started; see Options.Capture).
	capChoice bool
	// lastKeyRestart is when a restart was last made to get a key frame.
	lastKeyRestart time.Time
	// Key frames on demand (keyforce.go): kfOK if ffmpeg can force them,
	// kfOff once they failed in this session; forceAsked is when the
	// running encoder was asked for one that has not come yet (request
	// forceSeq of its forcer), kfArgs the forcer of the encoder whose
	// arguments are being built.
	kfOK, kfOff bool
	// kfInband: no zmq filter, but the capture can carry key frames in its
	// timestamps (captureSpec.inbandKeys, mkvpipe.go).
	kfInband   bool
	forceAsked time.Time
	forceSeq   int64
	kfArgs     *keyForcer
	// encStatsOK: ffmpeg reports when frames go into the encoder
	// (encstats.go).
	encStatsOK bool
	// gpuChain: the next encoder is fed by the capture's GPU chain
	// (captureSpec.gpu); noGPU: that chain failed in this session.
	gpuChain, noGPU bool
	// cursorWant: the client draws the pointer (Options.Cursor, or the
	// cursor control); cursorBroken: the pointer could not be read in
	// this session, so it stays in the video; cursorArgs: the encoder
	// whose arguments are being built leaves it out. cursorRun is the
	// running pointer loop, cursor its tracker (which remembers the
	// shapes the client has across loops).
	cursorWant, cursorBroken, cursorArgs bool
	cursorRun                            *cursorRun
	cursor                               *cursorTracker

	// rec is the host's recording of the session, for a grant that
	// records (hostrec.go); nil if there is none.
	rec *hostRec

	// Encoders that deliver nothing (stall.go): good is the configuration
	// of the last encoder that delivered (goodTried: the session went
	// back to it since), tried what the session tried since, stallWarn
	// what the viewer is told about it. altCapture: the session captures
	// with the capture's fallback (captureSpec.fallback); captureSuspect
	// that it moved there in this session, primaryFailed what to call
	// once the fallback delivers. restartWhy is why the next encoder
	// starts, for its log line.
	good           *encConfig
	goodTried      bool
	tried          []string
	stallWarn      string
	altCapture     bool
	captureSuspect bool
	primaryFailed  func()
	restartWhy     []string

	// Throughput of the current encoder over the current second (see
	// fitAfter): frames, and the sum and count of capture-to-encoded
	// delays in milliseconds.
	encWinStart  time.Time
	encWinFrames int
	encWinPipe   float64
	encWinPipeN  int
	slowSince    time.Time
	// fpsCeil is the highest frame rate known to work (the pipeline
	// sustained it, or it lies just below one that met congestion), 0 if
	// none: probes back up stop there for fpsHold from fpsCeilAt, and go
	// past it a step at a time after that (fpsProbe). fpsFails counts the
	// probes past it that failed in a row, each doubling the hold;
	// fpsProbedAt is when a probe last raised the rate, fpsPast whether
	// that probe went past fpsCeil.
	fpsCeil     int
	fpsCeilAt   time.Time
	fpsHold     time.Duration
	fpsFails    int
	fpsProbedAt time.Time
	fpsPast     bool
	// The host's own pipeline's ceiling (adapt.go: notePipeCeil):
	// pipeCeil is the frame rate fitRate last lowered the session to, at
	// pipeAt, held for pipeHold; pipeFails counts the times it fell behind
	// soon after a probe raised the rate; fpsRaisedAt is when one last
	// did.
	pipeCeil    int
	pipeAt      time.Time
	pipeHold    time.Duration
	pipeFails   int
	fpsRaisedAt time.Time
	limitWarn   string // why the rate is below the one asked for
	// netRTT reports QUIC's smoothed and smallest round trip of the
	// session's connection (nil when it is not QUIC); with what waits on
	// the host to go out it tells a queue on the path from a viewer that
	// is slow to acknowledge (consumerLate).
	netRTT func() (smoothed, least time.Duration)
	// The writer's latest video frame: how long it waited on the host
	// before the stream took it, and when; and since when the writer has
	// been in the stream's Write (0: it is not). Unix microseconds.
	writeLagUS, writeDoneUS, writeBusyUS atomic.Int64
	// The frame rate in place (rate.go): rateOff if the host's owner turned
	// it off; rateOnly: the pending restart (restartAt) is only for the
	// adaptation's rates, so the running encoder may serve them in place
	// after all; rateChanges counts the changes made in place and rateWhy
	// is why the last one was made; argBitrate is the bitrate of the
	// encoder whose arguments are being built.
	rateOff, rateOnly bool
	rateChanges       int
	rateWhy           string
	argBitrate        int64
	// path follows the path with the bitrate where the encoder takes it in
	// place (pathctl.go); sentTotal and ackedTotal are the bytes of video
	// sent and acknowledged so far.
	path                  pathControl
	sentTotal, ackedTotal int64
	// pathKeyUntil: a queue on the path up to then is that of the key
	// frame sent last (pathKey). rateLogged is the bitrate of the last
	// in-place change that was logged.
	pathKeyUntil time.Time
	rateLogged   int64
	// rateProbeAt is when the session last looked into testing its
	// encoder's chain for the frame rate in place (rateprobe.go).
	rateProbeAt time.Time
	// queues are the last waits of video on the host to go out, one per
	// tick (recentQueue).
	queues   [6]time.Duration
	queuesAt [6]time.Time
	queueI   int
	// lastWhy is why the running encoder was started (HostStats), and
	// restartCounts the restarts by cause.
	lastWhy       string
	restartCounts map[string]int

	// stats
	sentFrames  int
	totalFrames uint64
	// encOut counts the frames the encoders coded; forceAskOut is encOut
	// when a key frame was last forced, forceOut when the encoder's
	// filter had taken that command (forceApplied), see checkForced.
	encOut, forceAskOut, forceOut uint64
	forceApplied                  bool
	// keyEchoes counts the viewer's key frame requests in a row that
	// came right after a restart's key frame (keyEcho).
	keyEchoes   int
	sentBytes   int64
	dropped     uint64
	restarts    int
	forcedKeys  int
	pipelineEW  float64
	lastStatsAt time.Time
	// captureEW and encodeEW split pipelineEW at the encoder's input
	// (encstats.go).
	captureEW, encodeEW float64
}

func newHostSession(ctx context.Context, s peer.Stream, opts Options, hostOff bool, path pathSpeed) (*hostSession, error) {
	ffmpeg, err := sessionFFmpeg()
	if err != nil {
		return nil, err
	}
	choice := captureChoice()
	spec, err := discoverCaptureFor(opts.Display, opts.FPS, opts.Capture, choice)
	if err != nil {
		return nil, err
	}
	h := &hostSession{
		s: s, opts: opts, capChoice: choice,
		ffmpeg: ffmpeg, spec: spec, ctlSpec: spec, start: time.Now(),
		frames: make(chan encFrame, 4),
		exits:  make(chan encExit, 4),
		ctl:    make(chan Control, 256),
		wdone:  make(chan struct{}),
		fps:    opts.FPS,
		fast:   path >= pathFast,
		lan:    path == pathLAN,

		viewOnly:     opts.ViewOnly,
		hostOff:      hostOff,
		inputChanged: make(chan struct{}, 1),
		privacyLost:  make(chan struct{}, 1),
		cursorFailed: make(chan bool, 1),
		cursorWant:   opts.Cursor,
		decode:       opts.decodable(),
		tenBitWant:   opts.TenBit,
	}
	h.inputOff.Store(hostOff)
	h.roiOff = roiDisabled()
	if h.rateOff = rateInPlaceOff(); h.rateOff {
		rateOffLogged.Do(func() {
			slog.Info("desktop: the frame rate in place is switched off on this host; changes of frame rate and bitrate restart the encoder", "env", rateInPlaceEnv+"=0")
		})
	}
	h.cursorAt.Store(&image.Point{spec.x, spec.y})
	req := h.request()
	h.enc, err = selectEncoder(ctx, ffmpeg, req)
	if err != nil {
		return nil, err
	}
	h.enc = preferGPUChain(ctx, ffmpeg, spec, h.enc, req)
	h.updateTenBit(ctx)
	h.kfOK = !forceKeyOff() && keyForceWorks(ctx, ffmpeg)
	h.kfInband = !forceKeyOff() && !h.kfOK && spec.inbandKeys
	h.encStatsOK = encStatsWorks(ctx, ffmpeg)
	h.ctx, h.cancel = context.WithCancel(ctx)
	h.bitrate = h.targetBitrate()
	// Room for a full window of video at the highest frame rate a config
	// change can select, plus control traffic.
	h.out = make(chan []byte, int(maxFPS*window.Seconds())*2+32)
	if h.inErr = inputRefusal(opts, hostOff); h.inErr == "" {
		inj, err := newInjector(spec)
		if err != nil {
			h.inErr = err.Error()
		} else {
			h.inj = inj
		}
	}
	return h, nil
}

// request is what the session asks of the encoder choice now.
func (h *hostSession) request() encRequest {
	return encRequest{forced: h.opts.Encoder, codec: h.opts.Codec, decode: h.decode, exclude: h.excluded}
}

// updateTenBit works out whether the session's encoder can give the viewer
// 10-bit video: the encoder has a 10-bit mode that works here (a test
// encode, cached) and the viewer decodes the codec at 10 bits. It probes
// only for a viewer that can use it.
func (h *hostSession) updateTenBit(ctx context.Context) {
	h.tenBitOK = false
	if h.tenBitOff || h.enc.pixFmt10 == "" || !(h.opts.TenBit || len(h.opts.Codecs10) > 0) || !h.opts.decodes10(h.enc.codec) {
		return
	}
	if err := probeTenBit(ctx, h.ffmpeg, h.enc); err != nil {
		slog.Debug("desktop: no 10-bit video with this encoder", "encoder", h.enc.name, "err", err)
		return
	}
	h.tenBitOK = true
}

// preferGPUChain swaps enc for another GPU encoder of the same class whose
// GPU chain works with this capture, when enc's does not. On a laptop with
// two GPUs the panel is usually driven by the integrated one, so Desktop
// Duplication's textures live there: NVENC, ranked first, cannot take them
// and every frame goes through the CPU (download and conversion, the most
// expensive path at 1440p and 4K), while Quick Sync on the same machine
// takes them in place.
func preferGPUChain(ctx context.Context, ffmpeg string, spec captureSpec, enc *encoder, req encRequest) *encoder {
	if spec.gpu == nil || !enc.hw || req.forced != "" {
		return enc
	}
	if _, ok := spec.gpu(enc, 0, 0, Region{}); ok {
		return enc
	}
	class := classOf(enc, false)
	exclude := append(append([]string(nil), req.exclude...), enc.name)
	for range 4 {
		r := req
		r.exclude = exclude
		e, err := selectEncoder(ctx, ffmpeg, r)
		if err != nil || !e.hw || classOf(e, false) != class {
			return enc
		}
		if _, ok := spec.gpu(e, 0, 0, Region{}); ok {
			slog.Debug("desktop: using the GPU encoder whose GPU chain works with this capture", "instead_of", enc.name, "encoder", e.name)
			return e
		}
		exclude = append(exclude, e.name)
	}
	return enc
}

// setHostInput applies the host owner's input switch to the running
// session. Switching it off takes effect before setHostInput returns:
// every key and button the client holds is released and nothing it sends
// afterwards is injected. The picture keeps coming; run then tells the
// client, with a new Hello, that the session is view-only. Switching it
// back on gives the session input again (unless the client asked for
// view-only), once run has set it up.
func (h *hostSession) setHostInput(allowed bool) {
	h.inputOff.Store(!allowed)
	h.injMu.Lock()
	changed := h.hostOff == allowed
	h.hostOff = !allowed
	if !allowed {
		if h.inj != nil {
			h.inj.close() // lets go of everything held
			h.inj = nil
		}
		if h.inErr == "" || changed {
			h.inErr = inputRefusal(h.opts0(), true)
		}
		// Privacy mode needs control of the host: without input it
		// ends, and the Hello that announces the change says so.
		privacy.release(h)
		// So does the drawing: the viewer could not undo it now.
		annot.release(h)
	}
	h.injMu.Unlock()
	if changed {
		select {
		case h.inputChanged <- struct{}{}:
		default:
		}
	}
}

// opts0 is the options the session was opened with, as far as input is
// concerned (run owns h.opts; ViewOnly never changes).
func (h *hostSession) opts0() Options { return Options{ViewOnly: h.viewOnly} }

// onInputChanged runs on run's goroutine after the owner switched input
// on or off: it brings input back if it is allowed again and restarts the
// encoder, so that the client gets a Hello saying what it may do now
// (before the next key frame, as every Hello is).
func (h *hostSession) onInputChanged(now time.Time) {
	h.injMu.Lock()
	want := !h.hostOff && h.inj == nil
	h.injMu.Unlock()
	if want {
		var inj injector
		reason := inputRefusal(h.opts0(), false)
		if reason == "" {
			var err error
			if inj, err = newInjector(h.spec); err != nil {
				reason = err.Error()
			}
		}
		h.injMu.Lock()
		if !h.hostOff && h.inj == nil {
			h.inj, h.inErr, inj = inj, reason, nil
		}
		h.injMu.Unlock()
		if inj != nil {
			inj.close() // switched off again meanwhile
		}
	}
	h.restartFor(now, "the host's owner switched input on or off")
}

// outputPixels estimates the encoded frame size, for the automatic bitrate.
func (h *hostSession) outputPixels() int {
	if h.spec.width == 0 {
		return 0
	}
	k := h.scaleFactor()
	w, hh := int(float64(h.spec.width)*k)&^1, int(float64(h.spec.height)*k)&^1
	return w * hh
}

func (h *hostSession) scaleFactor() float64 {
	k := h.opts.Scale
	if h.opts.MaxHeight > 0 && h.spec.height > 0 {
		k = min(k, float64(h.opts.MaxHeight)/float64(h.spec.height))
	}
	return min(k, 1)
}

// floorBitrate is the least congestion lowers the automatic bitrate to: a
// quarter of the target, and on the local network a quarter of the fast
// path's, so that a weak Wi-Fi link can still go as low as it did before
// the local network's higher target.
func (h *hostSession) floorBitrate() int64 {
	path := min(h.pathSpeed(), pathFast)
	return autoBitrate(h.outputPixels(), h.fps, path) / 4
}

func (h *hostSession) targetBitrate() int64 {
	if h.opts.Bitrate > 0 {
		return h.opts.Bitrate
	}
	return autoBitrate(h.outputPixels(), h.fps, h.pathSpeed())
}

func (h *hostSession) windowFrames() int {
	return max(minWindowFrames, int(float64(h.fps)*h.acks.window(time.Now()).Seconds()+0.5))
}

// windowFull reports whether no more video may go out unacknowledged: a
// window's worth of frames at the session's frame rate is, or the oldest
// frame has been for the window's time. The two are the same while every
// frame is coded; while the encoder is held to fewer (rate.go) the count
// alone would allow several times the window in time, and a count that
// follows the passed rate would shrink under frames sent at the rate
// before and drop them.
func (h *hostSession) windowFull(now time.Time) bool {
	inflight := int(h.seq - h.acked)
	if inflight >= h.windowFrames() {
		return true
	}
	if inflight < minWindowFrames || h.curFPS() >= h.fps {
		return false
	}
	at, ok := h.acks.sentAt(h.acked + 1)
	return ok && now.Sub(at) >= h.acks.window(now)+h.framePeriod()
}

func (h *hostSession) framePeriod() time.Duration {
	return time.Second / time.Duration(max(h.curFPS(), 1))
}

// gopFrames is the interval of the encoder's own key frames. They are only
// a fallback: a viewer that needs one asks, and gets it from the running
// encoder (keyforce.go) or from a replacement encoder without a gap
// (startEncoder). Hardware encoders get a long one,
// because with the small rate-control buffer they run with off a fast path
// every key frame softens a still screen for a quarter of a second
// (measured with x264 standing in, 1080p60 text at 7.5 Mbit/s and a tenth
// of a second of buffer: SSIM 0.9994 dropping to 0.960, 21 of every 120
// frames visibly softer); libx264, with a quarter of a second of buffer,
// shows no such pulse while the text scrolls and keeps two seconds. On a
// still screen it does: every key frame took 1080p60 text from 60 to 42
// dB PSNR on a fast path, back after ten frames, and from 59 to 51 dB at
// the local network's bitrate (TestSharpnessReportXvfb), a visible blink
// every two seconds. So on the local network, where a lost frame is rare
// and is repaired with a key frame on demand anyway, it gets the long one
// too.
//
// And so does every encoder that serves key frames on demand (onDemand),
// whatever the path. Off a fast path a key frame is the largest thing the
// session sends: up to the whole rate-control buffer, a quarter of a second
// of a link that runs at the bitrate. On 2 Mbit/s with a 100 ms round trip
// (TestWeakNetReportXvfb) every one of libx264's stood out as a frame that
// came 150 to 250 ms later than those around it, every two seconds, for a
// viewer that had asked for none of them: a viewer that loses a frame asks
// (rtrecv.go), and one that joins gets a key frame from the encoder's
// start.
func (h *hostSession) gopFrames(onDemand bool) int {
	if h.enc != nil && h.enc.hw || h.lan || onDemand {
		return 10 * h.fps
	}
	return 2 * h.fps
}

// cpuColor is how swscale converts for the current encoder, size and rate.
func (h *hostSession) cpuColor() colorMode { return h.enc.cpuColor(h.outputPixels(), h.fps) }

// scaleFilter keeps the aspect ratio and even dimensions (4:2:0 needs
// them). Expressions are single-quoted so their commas are not taken as
// filter separators.
func (h *hostSession) scaleFilter() string {
	k := fmt.Sprintf("%g", h.opts.Scale)
	if h.opts.MaxHeight > 0 {
		k = fmt.Sprintf("min(%g,%d/ih)", h.opts.Scale, h.opts.MaxHeight)
	}
	return fmt.Sprintf("scale=w='trunc(iw*min(1,%s)/2)*2':h='trunc(ih*min(1,%s)/2)*2':flags=bilinear", k, k) + h.cpuColor().scaleOpts()
}

func (h *hostSession) ffmpegArgs() ([]string, captureSpec, error) {
	spec, err := discoverCaptureFor(h.opts.Display, h.fps, h.opts.Capture, h.capChoice)
	if err != nil {
		return nil, spec, err
	}
	if h.altCapture {
		spec = h.altSpec(spec)
	}
	return h.argsFor(spec), spec, nil
}

// argsFor builds the encoder's command line for a capture.
func (h *hostSession) argsFor(spec captureSpec) []string {
	// Capture devices describe their stream up front, so skip probing: it
	// would otherwise wait for several frames (2 s at 10 fps) before the
	// first one is encoded.
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-fflags", "nobuffer",
		"-probesize", "32", "-analyzeduration", "0"}
	if h.enc.preInput != nil {
		args = append(args, h.enc.preInput()...)
	}
	// While the host records the session the pointer stays in the
	// video, so that the recording shows it.
	h.cursorArgs = h.cursorWant && !h.cursorBroken && !h.rec.active() && spec.noCursor != nil && spec.width > 0 && newCursorSource != nil
	if h.cursorArgs {
		args = append(args, spec.noCursor...)
	} else {
		args = append(args, spec.input...)
	}
	var chain []string
	if h.kfArgs != nil {
		// Passthrough filters: they go ahead of everything, the GPU chain
		// included.
		chain = append(chain, h.kfArgs.filters())
	}
	if spec.filter != "" {
		chain = append(chain, spec.filter)
	}
	// 10-bit video is converted by swscale, from the captured RGB (or the
	// capture hub's NV12) to the encoder's 10-bit format: the GPU chains
	// convert to 8 bits.
	h.tenBitArgs = h.tenBitWant && h.tenBitOK
	pixFmt := h.enc.pixFmt
	if h.tenBitArgs {
		pixFmt = h.enc.pixFmt10
	}
	h.roiArgs = Region{}
	if h.roiOffered() && spec.width == h.spec.width && spec.height == h.spec.height {
		h.roiArgs = h.roiTarget
	}
	if h.roiArgs.whole() {
		chain = append(chain, h.scaleFilter(), pixFmt)
	} else {
		chain = append(chain, h.roiFilters(h.roiArgs), pixFmt)
	}
	color := h.cpuColor()
	h.gpuChain = false
	// A scaled picture keeps the GPU chain where the chain can scale (Quick
	// Sync's video processor): a 4K host viewed at 1080p is the case where
	// downloading and converting every full frame on the CPU costs most.
	sw, sh := 0, 0
	if k := h.scaleFactor(); k < 1 {
		sw, sh = int(float64(spec.width)*k)/2*2, int(float64(spec.height)*k)/2*2
	}
	if spec.gpu != nil && !h.noGPU && !h.tenBitArgs && (sw > 0 || h.scaleFactor() >= 1) {
		if c, ok := spec.gpu(h.enc, sw, sh, h.roiArgs); ok {
			h.gpuChain, chain, color = true, nil, gpuColor(h.enc, c)
			kfAfter := h.kfArgs != nil && gpuRetimes(c)
			if h.kfArgs != nil && !kfAfter {
				chain = append(chain, h.kfArgs.filters())
			}
			if c != "" {
				chain = append(chain, c)
			}
			if kfAfter {
				chain = append(chain, h.kfArgs.filters())
			}
		}
	}
	args = append(args, "-an")
	if len(chain) > 0 {
		args = append(args, "-vf", strings.Join(chain, ","))
	}
	// -copyts with passthrough timing keeps the capture device's
	// timestamps, which for x11grab are wall-clock: the host then knows
	// when each frame was captured and the viewer can show true latency.
	args = append(args, "-copyts", "-fps_mode", "passthrough", "-enc_time_base", "1:1000")
	if h.encStatsOK {
		args = append(args, encStatsArgs()...)
	}
	bitrate := h.bitrate
	if h.argBitrate > 0 {
		bitrate = h.argBitrate
	}
	args = append(args, h.enc.args(encParams{fps: h.fps, bitrate: bitrate, gop: h.gopFrames(h.kfArgs != nil), pixels: h.outputPixels(), fast: h.fast, tenBit: h.tenBitArgs, qsvBoost: h.qsvBoost})...)
	args = append(args, color.encArgs()...)
	if h.kfArgs != nil {
		args = append(args, "-force_key_frames", kfExpr)
	}
	args = append(args, "-flush_packets", "1")
	if h.enc.codec != codecAV1 {
		args = append(args, "-flvflags", "no_duration_filesize", "-f", "flv", "pipe:1")
	} else {
		args = append(args, "-f", "ivf", "pipe:1")
	}
	return args
}

// startEncoder launches a new ffmpeg generation, replacing the running one.
//
// A restart (for another bitrate or frame rate, another monitor, or a key
// frame where the encoder cannot be asked for one, see keyforce.go) is made
// before break: the new encoder starts while the old one
// keeps streaming, and takes over when it delivers its first frame, a key
// frame (onNextFrame). The viewer sees no gap: stopping first left it
// without a frame for the new encoder's start-up, measured at 110-200 ms
// with libx264 on Linux and longer for a GPU encoder behind Desktop
// Duplication. Where the old capture or encoder cannot share the screen or
// the GPU with the new one (the new one fails), the session falls back to
// stopping first (noOverlap).
func (h *hostSession) startEncoder() error {
	overlap := h.proc != nil && !h.noOverlap
	if h.next != nil {
		h.next.kill()
		h.next, h.nextCfg = nil, nil
	}
	if !overlap && h.proc != nil {
		// The old capture may hold the screen or the GPU until it is
		// gone (one that cannot share them is why there is no overlap).
		old := h.proc
		h.stopEncoder()
		old.wait(time.Second)
	}
	if h.enc.vt {
		return h.startVT(overlap)
	}
	if h.ffmpeg == "" {
		_, err := ffmpegPath() // a fallback to ffmpeg's encoders, on a host without ffmpeg
		return err
	}
	var kf *keyForcer
	if h.kfUsable() {
		if h.kfOK {
			var err error
			if kf, err = newKeyForcerFor(h.ffmpeg); err != nil {
				slog.Debug("desktop: no key frames on demand for this encoder", "err", err)
				kf = nil
			}
		} else if h.spec.inbandKeys {
			kf = newInbandKeyForcer()
		}
	}
	closeKF := func() {
		if kf != nil {
			kf.close()
		}
	}
	h.kfArgs = kf
	args, spec, err := h.ffmpegArgs()
	if err == nil && kf != nil && kf.inband && !spec.inbandKeys {
		// The screen is captured another way now: no timestamps of ours,
		// so no key frames through them.
		kf.close()
		kf, h.kfArgs = nil, nil
		args, spec, err = h.ffmpegArgs()
	}
	if err != nil {
		h.kfArgs = nil
		closeKF()
		return err
	}
	// The encoder's own rates (rate.go). Where the filter that drops
	// frames on command is known to work in this chain (rateprobe.go), the
	// encoder gets it, and one started below the target bitrate passes
	// part of the frames from the start. Everywhere else the command line
	// is the one above: what it was before there was that filter.
	bitrate, rate, rateOK := h.bitrate, h.fps, false
	if kf != nil && !kf.inband && !h.rateOff {
		if ok, _ := rateProbed(h.rateChainOf(captureName(spec), h.gpuChain)); ok {
			rateOK, kf.withRate = true, true
			if bitrate, rate = h.startRates(true); rate < h.fps {
				kf.rate0 = float64(rate)
			}
			h.argBitrate = bitrate
			args = h.argsFor(spec)
			h.argBitrate = 0
		}
	}
	h.kfArgs = nil
	if spec.x != h.spec.x || spec.y != h.spec.y || spec.width != h.spec.width || spec.height != h.spec.height || spec.backend != h.spec.backend {
		// The screen changed under the session (another resolution; on a
		// Windows service, another user's session on the console), or it
		// is captured another way (stall.go): aim input at what is
		// captured now.
		h.setSpec(spec)
	}
	h.lastGen++
	gen := h.lastGen
	tail := &tailBuffer{max: 8 << 10}
	var stderr io.Writer = tail
	var times *encTimes
	if h.encStatsOK {
		times = newEncTimes(tail)
		stderr = times
	}
	release := func() {}
	var fed func() (int64, error)
	var child encChild
	var stdout io.Reader
	if spec.launch != nil {
		// Started elsewhere: by the Windows service, in the console
		// session.
		c, out, err := spec.launch(h.ffmpeg, args, stderr)
		if err != nil {
			closeKF()
			return fmt.Errorf("start ffmpeg: %w", err)
		}
		child, stdout = c, out
	} else {
		cmd := nowindow.Set(exec.Command(h.ffmpeg, args...))
		cmd.Env = h.spec.env
		if spec.attach != nil {
			// The screen comes from a capture shared between sessions.
			stdin, rel, f, err := spec.attach(h.fps, !h.cursorArgs, kf)
			if err != nil {
				closeKF()
				return err
			}
			defer stdin.Close()
			cmd.Stdin, release, fed = stdin, rel, f
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			release()
			closeKF()
			return err
		}
		cmd.Stderr = stderr
		if err := startGroup(cmd); err != nil {
			release()
			closeKF()
			return fmt.Errorf("start ffmpeg: %w", err)
		}
		child, stdout = cmdChild{cmd}, out
	}
	shared := spec.attach != nil
	if kf != nil {
		kf.start()
	}
	p := &encProc{gen: gen, cmd: child, done: make(chan struct{}), stderr: tail, bitrate: bitrate, fps: h.fps, rate: rate, rateOK: rateOK, flv: h.enc.codec != codecAV1, release: release, fed: fed, shared: shared, gpu: h.gpuChain, kf: kf, noCursor: h.cursorArgs, times: times}
	p.region = h.roiArgs
	// The crop in a CPU chain takes commands through the key frame
	// socket (roi.go).
	p.roiCmd = !p.region.whole() && kf != nil && !kf.inband && !h.gpuChain && roiByCommand(h.enc)
	p.cfg = encConfig{enc: h.enc, fps: h.fps, bitrate: h.bitrate, gpu: h.gpuChain, kf: kf != nil, noCursor: h.cursorArgs,
		tenBit: h.tenBitArgs, altCapture: h.altCapture, backend: captureName(spec), roi: !p.region.whole(), rate: rateOK}
	h.launched(p, overlap, args, stdout)
	return nil
}

// launched makes p, an encoder just started, the session's (or the one
// to take over, when it starts before the old one stops) and reads it.
func (h *hostSession) launched(p *encProc, overlap bool, args []string, stdout io.Reader) {
	kf := p.kf
	p.args, p.started, p.stallAfter = args, time.Now(), firstStall.get()
	if h.delivered {
		p.stallAfter = restartStall.get()
	}
	prevStart := h.lastRestart
	h.lastRestart = time.Now()
	h.restartAt, h.keyOnly, h.rateOnly = time.Time{}, false, false
	if overlap {
		h.next = p
	} else {
		h.adopt(p)
	}
	h.lastWhy = h.takeWhy()
	// With what the rate adaptation saw, so that a log shows why a
	// session keeps restarting.
	now := time.Now()
	netQ, _ := h.pathQueue(now)
	slog.Info("desktop: encoder started", "gen", p.gen, "encoder", h.enc.name, "capture", p.cfg.backend, "pointer", pointerText(p.cfg.noCursor),
		"fps", h.fps, "bitrate", h.bitrate, "encoder_bitrate", p.bitrate, "passes_fps", p.rate, "rate_in_place", p.rateOK, "ten_bit", h.tenBitArgs, "gpu_chain", p.gpu, "path", h.pathSpeed(), "overlap", overlap,
		"key_frames_on_demand", kf != nil, "key_frames_by", kfWay(kf), "region", regionText(p.region), "reason", h.lastWhy,
		"restarts_before", h.restarts, "since_last", sinceText(now, prevStart), "ack_ms", h.acks.srtt.Milliseconds(), "ack_floor_ms", h.acks.floor(now).Milliseconds(),
		"path_queue_ms", netQ.Milliseconds(), "capture_ms", int(h.captureEW), "encode_ms", int(h.encodeEW),
		"fps_ceiling", h.fpsCeil, "fps_fails", h.fpsFails, "bitrate_ceiling", h.ceilBitrate, "next_probe_wait", h.recoverWait(now))
	slog.Debug("desktop: encoder arguments", "gen", p.gen, "args", strings.Join(args, " "))
	go h.readEncoder(p, stdout)
}

// setSpec makes spec the captured area: input aims at it, and Lock finds
// its display.
func (h *hostSession) setSpec(spec captureSpec) {
	if spec.width != h.spec.width || spec.height != h.spec.height {
		h.roiReset("the screen's size changed")
	}
	h.spec = spec
	h.cursorAt.Store(&image.Point{spec.x, spec.y})
	annot.setArea(h, specArea(spec))
	h.injMu.Lock()
	h.ctlSpec = spec
	if h.inj != nil {
		h.inj.retarget(spec)
	}
	h.injMu.Unlock()
}

// adopt makes p the session's encoder.
func (h *hostSession) adopt(p *encProc) {
	h.proc, h.gen = p, p.gen
	h.forceAsked, h.forceApplied = time.Time{}, false // the new encoder starts with a key frame
	h.encWinStart, h.encWinFrames, h.encWinPipe, h.encWinPipeN, h.slowSince = time.Now(), 0, 0, 0, time.Time{}
}

// onNextFrame handles a frame from the encoder that is to replace the
// running one: its avcC record is kept, its first frame hands the session
// over to it.
func (h *hostSession) onNextFrame(f encFrame) {
	if f.config {
		h.nextCfg = &f
		return
	}
	old := h.proc
	h.adopt(h.next)
	h.next = nil
	if old != nil {
		old.kill()
	}
	if c := h.nextCfg; c != nil {
		h.nextCfg = nil
		h.classify(c)
	}
	h.onFrame(f)
}

func (h *hostSession) stopEncoder() {
	if h.next != nil {
		h.next.kill()
		h.next, h.nextCfg = nil, nil
	}
	if h.proc != nil {
		h.proc.kill()
		h.proc = nil
	}
}

// readEncoder pumps one ffmpeg's output (IVF for AV1, FLV for H.264 and
// HEVC) into
// h.frames. It never stalls ffmpeg for long: the run loop consumes promptly
// and does its dropping there, so the encoder always works on fresh
// captures.
func (h *hostSession) readEncoder(p *encProc, stdout io.Reader) {
	n := 0
	var started, stalled atomic.Bool
	// What the attached capture had fed when the encoder was found
	// stalled, taken before the kill: the kill ends the capture too.
	snapN, snapErr := int64(-1), error(nil)
	watch := time.AfterFunc(p.stallAfter, func() {
		if !started.Load() {
			if p.fed != nil {
				snapN, snapErr = p.fed()
			}
			stalled.Store(true)
			p.kill()
		}
	})
	defer watch.Stop()
	push := func(f encFrame) error {
		started.Store(true)
		f.gen, f.readAt = p.gen, time.Now()
		if p.flv {
			// FLV carries 31 bits of the capture time in milliseconds.
			ms := uint32(f.ptsUS)
			if us, ok := flvTime(ms, f.readAt.UnixMilli()); ok {
				f.ptsUS = us
			} else {
				f.ptsUS = int64(ms) * 1000
			}
		}
		if p.times != nil && !f.config && f.encAt.IsZero() {
			f.encAt, _ = p.times.at(f.ptsUS)
		}
		select {
		case h.frames <- f:
			return nil
		case <-h.ctx.Done():
			return h.ctx.Err()
		}
	}
	err := func() error {
		if p.vt != nil {
			for f := range p.vt.out {
				if !f.config {
					n++
				}
				if err := push(f); err != nil {
					return err
				}
			}
			return p.vt.err()
		}
		if p.flv {
			fr, err := newFLVReader(stdout)
			if err != nil {
				return err
			}
			for {
				pkt, err := fr.next()
				if err != nil {
					return err
				}
				if !pkt.config {
					n++
				}
				if err := push(encFrame{config: pkt.config, data: pkt.data, ptsUS: int64(pkt.ts)}); err != nil {
					return err
				}
			}
		}
		ir, err := newIVFReader(stdout)
		if err != nil {
			return err
		}
		for {
			data, pts, err := ir.next()
			if err != nil {
				return err
			}
			n++
			if err := push(encFrame{data: data, ptsUS: ir.micros(pts)}); err != nil {
				return err
			}
		}
	}()
	p.reap()
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
	}
	fedN, fedErr := int64(-1), error(nil)
	if stalled.Load() {
		fedN, fedErr = snapN, snapErr // written before stalled was set
	} else if p.fed != nil {
		fedN, fedErr = p.fed()
	}
	if stalled.Load() {
		switch {
		case fedN == 0 && fedErr != nil:
			err = fmt.Errorf("the screen capture delivered no picture within %v: %v", p.stallAfter, fedErr)
		case fedN == 0:
			err = fmt.Errorf("ffmpeg delivered no video within %v of starting: the screen capture gave it no picture", p.stallAfter)
		case fedN > 0:
			err = fmt.Errorf("ffmpeg delivered no video within %v of starting, from %d captured frames (the encoder stalled)", p.stallAfter, fedN)
		default:
			err = fmt.Errorf("ffmpeg delivered no video within %v of starting (capture or encoder stalled)", p.stallAfter)
		}
		if msg := p.stderr.exitText(); msg != "" {
			err = fmt.Errorf("%v: %s", err, msg)
		}
	} else if msg := p.stderr.exitText(); msg != "" {
		err = fmt.Errorf("ffmpeg: %s", msg)
	} else if err == nil {
		err = errors.New("ffmpeg exited")
	}
	p.mu.Lock()
	killed := p.killed
	p.mu.Unlock()
	if stalled.Load() || n == 0 && !killed {
		// What the next report needs to tell why (no secrets in the
		// arguments; paths are kept).
		slog.Info("desktop: encoder delivered no video", "gen", p.gen, "stalled", stalled.Load(), "after", time.Since(p.started).Round(time.Millisecond),
			"encoder", p.cfg.enc.name, "capture", p.cfg.backend, "fed", fedN, "err", err, "args", strings.Join(p.args, " "))
	}
	// A shared capture that fed frames worked: what failed is the encoder.
	// So did one under a VideoToolbox encoder that failed by itself.
	shared := p.shared && fedN <= 0 && !(p.vt != nil && p.vt.ownFailure())
	select {
	case h.exits <- encExit{gen: p.gen, err: err, frames: n, shared: shared, gpu: p.gpu, kf: p.kf != nil, stalled: stalled.Load(), after: p.stallAfter, cfg: p.cfg, fed: fedN,
		own: p.vt != nil && p.vt.ownFailure()}:
	case <-h.ctx.Done():
	}
}

func (h *hostSession) run() error {
	defer h.cancel()
	go h.writer()
	go h.readControl()
	defer func() {
		h.stopEncoder()
		h.cancel()
		h.setCursorLoop(false)
		if h.rt != nil {
			h.rt.stop(false)
		}
		<-h.wdone
		// readControl may still deliver an event until the stream is
		// closed; injMu orders it before or after this release.
		h.injMu.Lock()
		if h.inj != nil {
			h.inj.close()
			h.inj = nil
		}
		// However the session ends, a cover it put up comes down,
		// and what it drew goes.
		h.privacyEnded = true
		privacy.release(h)
		h.annotEnded = true
		annot.release(h)
		h.injMu.Unlock()
	}()
	if err := h.startEncoder(); err != nil {
		h.fatal(err)
		return err
	}
	tick := time.NewTicker(adaptTick)
	defer tick.Stop()
	// A restart (a key frame for the viewer, a new rate or size) starts
	// when it is due, not at the next tick: waiting for the tick added up
	// to 100 ms to every recovery.
	restart := time.NewTimer(time.Hour)
	restart.Stop()
	defer restart.Stop()
	var armed time.Time
	// A change of region that waits for roiGap (roi.go) goes when due.
	roiTimer := time.NewTimer(time.Hour)
	roiTimer.Stop()
	defer roiTimer.Stop()
	var roiArmed time.Time
	h.lastStatsAt = time.Now()
	for {
		var restartC <-chan time.Time
		if !h.restartAt.IsZero() && h.next == nil {
			if !armed.Equal(h.restartAt) {
				restart.Reset(time.Until(h.restartAt))
				armed = h.restartAt
			}
			restartC = restart.C
		}
		var roiC <-chan time.Time
		if !h.roiAt.IsZero() {
			if !roiArmed.Equal(h.roiAt) {
				roiTimer.Reset(time.Until(h.roiAt))
				roiArmed = h.roiAt
			}
			roiC = roiTimer.C
		}
		select {
		case <-h.ctx.Done():
			return h.ended()
		case <-h.wdone:
			return h.werr
		case <-h.inputChanged:
			h.onInputChanged(time.Now())
		case <-h.privacyLost:
			// Said at once, in a stats frame: not with a Hello,
			// which waits for a key frame (see HostStats).
			h.sendStats(time.Now())
		case fatal := <-h.cursorFailed:
			h.onCursorFailed(time.Now(), fatal)
		case f := <-h.frames:
			switch {
			case h.next != nil && f.gen == h.next.gen:
				h.onNextFrame(f)
			case f.gen == h.gen && h.proc != nil:
				h.onFrame(f)
			}
		case e := <-h.exits:
			if h.next != nil && e.gen == h.next.gen {
				if err := h.onNextExit(e); err != nil {
					h.fatal(err)
					return err
				}
				continue
			}
			if e.gen != h.gen || h.proc == nil || h.proc.gen != e.gen {
				continue
			}
			if err := h.onEncoderExit(e); err != nil {
				h.fatal(err)
				return err
			}
		case c, ok := <-h.ctl:
			if !ok {
				return nil // client closed the stream
			}
			h.onControl(c)
		case <-roiC:
			roiArmed = time.Time{}
			h.applyROI(time.Now())
		case <-restartC:
			armed = time.Time{}
			if err := h.restartIfDue(time.Now()); err != nil {
				return err
			}
		case now := <-tick.C:
			h.checkForced(now)
			h.checkRate(now)
			h.rateProbeTick(now)
			h.fitRate(now)
			h.adapt(now)
			// After adapt, so that a restart it asks for now goes now.
			if err := h.restartIfDue(now); err != nil {
				return err
			}
			if screenChanged != nil && now.Sub(h.lastScreenCheck) >= screenCheckEvery {
				h.lastScreenCheck = now
				if h.restartAt.IsZero() && screenChanged(h.spec) {
					slog.Debug("desktop: the screen's size changed; capturing it anew")
					h.restartFor(now, "the screen's size changed")
				}
			}
			h.checkBetter(now)
			h.checkHWRetry(now)
			if now.Sub(h.lastStatsAt) >= statsEvery {
				h.sendStats(now)
			}
		}
	}
}

// checkBetter restarts the session when its capture says a better one is
// available now (captureSpec.better), unless a restart is under way or the
// session moved to the fallback capture because the first choice failed.
func (h *hostSession) checkBetter(now time.Time) {
	better := h.spec.better
	if better == nil || now.Sub(h.lastBetterCheck) < betterCheckEvery || !h.restartAt.IsZero() || h.next != nil || h.altCapture {
		return
	}
	h.lastBetterCheck = now
	if better() {
		h.restartFor(now, "a faster capture is available again")
	}
}

// adaptTick is the period of the session's periodic work (adapt).
const adaptTick = 100 * time.Millisecond

// betterCheckEvery is how often a session asks its capture whether a
// better one is available (captureSpec.better).
const betterCheckEvery = time.Second

// restartIfDue starts the pending restart when it is due. One replacement
// at a time: a restart asked for while one is starting waits for it to
// take over.
func (h *hostSession) restartIfDue(now time.Time) error {
	if h.restartAt.IsZero() || now.Before(h.restartAt) || h.next != nil {
		return nil
	}
	if h.rateOnly {
		// The encoder that runs now (one that took over since) may serve
		// the rates in place.
		if rate, ok := h.inPlace(); ok {
			why := h.takeWhy()
			h.restartAt, h.rateOnly = time.Time{}, false
			h.setRate(now, rate, why)
			return nil
		}
	}
	if err := h.startEncoder(); err != nil {
		h.fatal(err)
		return err
	}
	h.restarts++
	if h.restartCounts == nil {
		h.restartCounts = map[string]int{}
	}
	if k := restartCause(h.lastWhy); k != "" && (len(h.restartCounts) < 16 || h.restartCounts[k] > 0) {
		h.restartCounts[k]++
	}
	return nil
}

// restartCause is why without its numbers, the part before a colon or a
// parenthesis: "probing the frame rate or bitrate back up: 60 fps, 37.0
// Mbit/s" counts as "probing the frame rate or bitrate back up".
func restartCause(why string) string {
	if i := strings.IndexAny(why, ":("); i >= 0 {
		why = why[:i]
	}
	return strings.TrimSpace(why)
}

// ended is run's answer to its context ending. When that is because the
// host's owner switched the screen off for this session (the dispatcher
// cancels the stream's context with a perm.WithdrawnError), the client is
// told so before the stream closes.
func (h *hostSession) ended() error {
	w, ok := perm.Withdrawn(context.Cause(h.ctx))
	if !ok {
		return h.ctx.Err()
	}
	h.stopEncoder()
	<-h.wdone // the writer has stopped: the stream is ours
	writeFatal(h.s, w)
	return w
}

// classify inspects one frame from the encoder: whether a decoder can start
// at it, and (updating the session's codec state) the stream parameters it
// carries. ok is false for input that is not a frame to send.
func (h *hostSession) classify(f *encFrame) (key, ok bool) {
	if h.enc.codec == codecHEVC {
		return h.classifyHEVC(f)
	}
	if h.enc.codec == codecH264 {
		if f.config {
			info, err := parseAVCC(f.data)
			if err != nil {
				slog.Debug("desktop: bad avcC from encoder", "err", err)
				return false, false
			}
			h.avc, h.avcC = &info, f.data
			return false, false
		}
		if h.avc == nil {
			return false, false
		}
		key, err := avcIsIDR(f.data, h.avc.NALLength)
		if err != nil {
			slog.Debug("desktop: bad access unit from encoder", "err", err)
			h.dropped++
			h.waitKey = true
			return false, false
		}
		return key, true
	}
	info, err := classifyTU(f.data, h.reduced)
	if err != nil {
		slog.Debug("desktop: bad temporal unit from encoder", "err", err)
		h.dropped++
		h.waitKey = true
		return false, false
	}
	if info.seq != nil {
		h.reduced = info.seq.ReducedStill
		h.seqHdr = append(h.seqHdr[:0], info.seqOBU...)
	}
	if info.key && info.seq == nil && h.seqHdr != nil {
		// Some encoders emit the sequence header only once; a decoder
		// joining at this key frame needs it in band.
		buf := make([]byte, 0, len(f.data)+len(h.seqHdr))
		buf = append(buf, f.data[:info.tdEnd]...)
		buf = append(buf, h.seqHdr...)
		f.data = append(buf, f.data[info.tdEnd:]...)
	}
	return info.key, h.seqHdr != nil
}

// classifyHEVC is classify for HEVC: the hvcC record comes first, or is
// built from the parameter sets in front of the first key frame.
func (h *hostSession) classifyHEVC(f *encFrame) (key, ok bool) {
	if f.config {
		info, err := parseHVCC(f.data)
		if err != nil {
			slog.Debug("desktop: bad hvcC from encoder", "err", err)
			return false, false
		}
		h.hvc, h.hvcC = &info, f.data
		return false, false
	}
	if h.hvc == nil {
		nals, err := splitLengthPrefixed(f.data, 4)
		if err != nil {
			return false, false
		}
		cfg, err := hvccFromNALs(nals)
		if err != nil {
			return false, false // not a key frame with its parameter sets
		}
		info, err := parseHVCC(cfg)
		if err != nil {
			return false, false
		}
		h.hvc, h.hvcC = &info, cfg
	}
	key, err := hevcIsKey(f.data, h.hvc.NALLength)
	if err != nil {
		slog.Debug("desktop: bad access unit from encoder", "err", err)
		h.dropped++
		h.waitKey = true
		return false, false
	}
	return key, true
}

func (h *hostSession) onFrame(f encFrame) {
	key, ok := h.classify(&f)
	if !ok {
		return
	}
	h.noteGood()
	if !h.delivered || h.paused != "" {
		h.onDelivering()
	}
	if key {
		h.lastKey = f.readAt
		h.forceAsked = time.Time{}
		if h.proc.roiCmd {
			h.roiKeyFrame(&f)
		}
	}
	h.encWinFrames++
	h.encOut++
	capture := int64(0)
	// Wall-clock capture timestamps (x11grab, or frames stamped on arrival
	// from a shared capture, which are rounded to the frame period and so
	// may lie a fraction of a frame ahead).
	if d := f.readAt.UnixMicro() - f.ptsUS; d >= -50_000 && d < 10e6 {
		d = max(d, 0)
		capture = f.readAt.UnixMicro() - d
		ms := float64(d) / 1000
		h.encWinPipe += ms
		h.encWinPipeN++
		ewma(&h.pipelineEW, ms)
		if enc := f.encAt.UnixMicro(); !f.encAt.IsZero() && enc >= capture && !f.encAt.After(f.readAt) {
			ewma(&h.captureEW, float64(enc-capture)/1000)
			ewma(&h.encodeEW, float64(f.readAt.Sub(f.encAt).Microseconds())/1000)
		}
	}

	if h.helloGen != h.wireGen() {
		if !key {
			h.dropped++
			return
		}
		if !h.sendHello() {
			return
		}
		if h.rtSuperseded(h.acked, h.seq) {
			h.acked = h.seq
			h.rtAcked(time.Now())
		}
	}

	if h.rtFailed() {
		h.waitKey = true // what the sender held is lost
		h.requestKeyframe(time.Now())
	}
	rtBusy := h.rtBusy(time.Now(), h.framePeriod())
	switch {
	case h.waitKey && !key, h.windowFull(time.Now()), rtBusy:
		// A full window is congestion when acks have been coming back
		// late (a queue building up); after a stall on a path that was
		// keeping up it only costs the skip to the next key frame.
		// Frames queueing in front of the datagrams are congestion:
		// QUIC's congestion control holds them back.
		// Late acks the path does not account for are the viewer's
		// (consumerLate).
		if now := time.Now(); !h.waitKey && rtBusy {
			h.onCongestion(now, true, "frames queue in front of the datagrams")
		} else if !h.waitKey && h.acks.queueing(now, h.framePeriod()) {
			h.onCongestion(now, !h.consumerLate(now), "the window is full: "+h.ackCause(now))
		}
		h.waitKey = true
		h.dropped++
		return
	}
	h.waitKey = false
	h.seq++
	ts := capture
	if ts == 0 {
		ts = f.readAt.UnixMicro()
	}
	sentAt := time.Now()
	hdr := frameHeader{key: key, seq: h.seq, pts: ts - h.start.UnixMicro(), capture: capture, sent: sentAt.UnixMicro()}
	sent, ok := h.sendRealtime(hdr, h.wireGen(), f.data, h.acked, h.bitrate, h.curFPS())
	if !sent {
		msg := make([]byte, 5+frameHeaderLen+len(f.data))
		putFrameHead(msg, frameVideo, frameHeaderLen+len(f.data))
		hdr.put(msg[5:])
		copy(msg[5+frameHeaderLen:], f.data)
		ok = h.enqueue(msg, false)
	}
	if !ok {
		h.seq--
		h.dropped++
		h.waitKey = true
		return
	}
	h.acks.onSend(h.seq, sentAt)
	h.rec.frame(key, hdr.pts, f.data)
	h.acks.sized(h.seq, len(f.data))
	h.sentTotal += int64(len(f.data))
	if key {
		h.pathKey(sentAt, len(f.data))
	}
	if key && h.keyOnly {
		// The encoder's own schedule beat the restart that was waiting
		// for keyRestartGap to pass.
		h.restartAt, h.keyOnly, h.restartWhy = time.Time{}, false, nil
	}
	h.sentFrames++
	h.totalFrames++
	h.sentBytes += int64(len(f.data))
}

// ewma folds v into the moving average *avg (zero: none yet).
func ewma(avg *float64, v float64) {
	if *avg == 0 {
		*avg = v
	} else {
		*avg += (v - *avg) / 16
	}
}

// onDelivering runs when the encoder delivers its first frame after the
// session started or the screen was unavailable.
func (h *hostSession) onDelivering() {
	h.delivered = true
	if h.paused != "" {
		slog.Debug("desktop: the screen can be captured again", "after", time.Since(h.pausedSince).Round(time.Millisecond))
	}
	h.paused, h.pausedSince, h.pauseTries = "", time.Time{}, 0
	if h.gpuSuspect && h.proc != nil && !h.proc.gpu {
		// The default chain works where the GPU chain did not.
		h.gpuSuspect = false
		if h.spec.gpuFailed != nil {
			h.spec.gpuFailed(h.enc)
		}
	}
}

func putFrameHead(b []byte, typ byte, n int) {
	b[0], b[1], b[2], b[3] = byte(n>>24), byte(n>>16), byte(n>>8), byte(n)
	b[4] = typ
}

func (h *hostSession) sendHello() bool {
	h.injMu.Lock()
	input, inErr := h.inj != nil, h.inErr
	h.injMu.Unlock()
	unsupported := unsupportedControls(inErr)
	hello := Hello{
		FPS: h.fps, Bitrate: h.bitrate, Encoder: h.enc.name, Hardware: h.enc.hw,
		ScreenWidth: h.spec.width, ScreenHeight: h.spec.height,
		Input: input, InputError: inErr, Warning: joinWarnings(h.spec.warning, h.enc.warning, h.encWarn, h.limitWarn, h.stallWarn),
		Display: h.opts.Display, Displays: h.spec.displays, AllDisplays: h.spec.all,
		Unsupported: unsupported,
		Generation:  h.wireGen(),
		Relative:    true,
		Cursor:      h.proc != nil && h.proc.noCursor,

		TenBitAvailable: h.tenBitOK,
		CodecFallback:   true,
		Transport:       h.transport(),
		ROI:             h.roiOffered(),
		CaptureMode:     h.captureMode(),
		Privacy:         unsupported[ControlPrivacy] == "",
		PrivacyOn:       privacy.holds(h),
		Annotate:        unsupported[ControlAnnotate] == "",
		Talk:            unsupported[ControlTalk] == "",
	}
	if why := h.privacyWhy.Swap(nil); why != nil {
		hello.PrivacyEnded = *why
	}
	var region Region
	if h.proc != nil {
		region = h.proc.region
	}
	if !region.whole() {
		hello.Region = &region
	}
	depth := 8
	switch h.enc.codec {
	case codecHEVC:
		// The level, as for H.264 below.
		info := *h.hvc
		if need := hevcLevelFor(info.Width, info.Height, h.encoderFPS()); need > info.Level {
			info.Level = need
		}
		hello.Width, hello.Height, hello.Codec, hello.CodecConfig = info.Width, info.Height, info.Codec(), h.hvcC
		depth = info.BitDepth
	case codecH264:
		// Some encoders (Quick Sync among them) label 1440p60 with level
		// 4.2, which a decoder's support check (WebCodecs
		// isConfigSupported) reads as 1080p at most. The level in the
		// codec string is what that check sees; decoding goes by the
		// stream itself, so it is raised to what the size and rate need.
		info := *h.avc
		if need := h264LevelFor(info.Width, info.Height, h.encoderFPS()); need > info.Level {
			info.Level = need
		}
		hello.Width, hello.Height, hello.Codec, hello.CodecConfig = info.Width, info.Height, info.Codec(), h.avcC
	default:
		si, err := parseSequenceHeaderOBU(h.seqHdr)
		if err != nil {
			slog.Debug("desktop: sequence header", "err", err)
			return false
		}
		hello.Width, hello.Height, hello.Codec, hello.CodecConfig = si.Width, si.Height, si.Codec(), si.av1C(h.seqHdr)
		depth = si.BitDepth
	}
	if depth > 8 {
		hello.BitDepth = depth
	}
	if !h.enqueueJSON(frameHello, hello, false) {
		return false
	}
	h.rec.stream(hello)
	h.helloGen = h.wireGen()
	h.setCursorLoop(hello.Cursor)
	return true
}

// onCongestion runs when the unacknowledged window fills (the link or the
// consumer cannot keep up; link says it may be the network) or the client
// reports it is behind (its decoder is short of CPU). Automatic bitrate
// backs off for the former, never below a quarter of its target; repeated
// congestion of either kind lowers the frame rate. cause says what was
// seen, for the reason of the restart.
func (h *hostSession) onCongestion(now time.Time, link bool, cause string) {
	h.lastDrop = now
	if link && !h.path.lastDown.IsZero() && now.Sub(h.path.lastDown) < pathSettle {
		// The bitrate came down a moment ago (pathctl.go), and what was
		// sent before is still on its way: this is that queue, not
		// another reason to lower it.
		return
	}
	if now.Sub(h.start) < startupGrace {
		// A viewer that is still setting up its decoder (and decoding
		// its first, large key frame) is not a slow link: drop, but
		// do not lower the quality for the rest of the session.
		return
	}
	lowered := false
	if link && h.opts.Bitrate == 0 {
		// Remember what the link could not carry: probing back up slows
		// down near it (adapt).
		if h.ceilBitrate > 0 && now.Sub(h.ceilAt) < ceilLife && h.bitrate <= h.ceilBitrate*115/100 {
			h.ceilFails++ // a probe past the remembered ceiling failed again
		} else {
			h.ceilFails = 0
		}
		h.ceilBitrate, h.ceilAt = h.bitrate, now
		before := h.bitrate
		h.bitrate = max(minAutoBitrate, h.floorBitrate(), int64(float64(h.bitrate)*backoffFactor))
		lowered = h.bitrate != before
	}
	recent := h.congestion[:0]
	for _, t := range h.congestion {
		if now.Sub(t) < congestionSpan {
			recent = append(recent, t)
		}
	}
	h.congestion = append(recent, now)
	if len(h.congestion) >= 2 && h.fps > minAdaptFPS {
		failed, ceil := h.fps, 0
		if h.probingPast(now) && h.fpsCeil < h.fps {
			// A probe past the rate that worked failed: back to it.
			h.fps, ceil = h.fpsCeil, h.fpsCeil
		} else {
			// Probes come back to just below the rate that failed, and
			// past it only after a while (fpsProbe).
			h.fps = max(minAdaptFPS, h.fps*2/3)
			ceil = max(h.fps, failed*9/10)
		}
		h.congestion = h.congestion[:0]
		h.noteFPSCeil(now, ceil, ceilHold)
		if h.opts.Bitrate == 0 {
			h.bitrate = min(h.bitrate, h.targetBitrate())
		}
		h.rateChanged(now, fmt.Sprintf("repeated congestion (%s): a lower frame rate, %d fps", cause, h.fps))
		lowered = true
	} else if lowered && h.next == nil && h.restartAt.IsZero() {
		// A lower bitrate: the running encoder gives it from the next
		// frame on where it can (rate.go). Where it cannot, the restart
		// comes with the key frame the dropped frames call for, or from
		// adapt.
		if rate, ok := h.inPlace(); ok {
			h.setRate(now, rate, cause+": a lower bitrate")
		}
	}
	if lowered {
		h.noteDrop(now)
	}
}

// adapt runs periodically: it asks for the key frame a drop is waiting on
// once the backlog has drained, and after a quiet period probes the frame
// rate and automatic bitrate back up towards what was requested.
func (h *hostSession) adapt(now time.Time) {
	if h.rtFailed() {
		h.waitKey = true
	}
	if h.rtStalled(now, h.acked, h.acks.srtt) {
		// Frames lost on the way are never acknowledged.
		slog.Debug("desktop: no acks for the video datagrams; taking them as lost", "frames", h.seq-h.acked)
		h.acked = h.seq
		h.waitKey = true
	}
	if h.waitKey && int(h.seq-h.acked) <= h.windowFrames()/2 && !h.rtBusy(now, h.framePeriod()) {
		h.requestKeyframe(now)
	}
	h.noteQueue(now)
	// Where the encoder takes a bitrate in place, it follows the path
	// from here, and of what comes below only the frame rate's part
	// applies: a full window still lowers both (onFrame).
	h.pathStep(now)
	// Acks coming back ever later: a queue is building. Lower the rate
	// before the window fills and frames have to be dropped. Frames
	// queueing in front of the datagrams say the same. But acks that come
	// back late while the network and the host's sending queue nothing
	// are a viewer slow to decode (on a weak machine, or the host's own
	// screen viewed on the host): a lower bitrate does not help it, and
	// lowering it each time left the bitrate at its floor; it is taken as
	// the viewer reporting it is behind, which lowers the frame rate when
	// it repeats.
	if !h.waitKey {
		cause, link := "", true
		switch {
		case h.acks.sustainedQueue(now, h.framePeriod()):
			cause = h.ackCause(now)
			link = !h.consumerLate(now)
		case h.rtQueueing(now, h.framePeriod()):
			cause = "frames queue in front of the datagrams"
		}
		if link && h.pathControlled() {
			cause = "" // the path's control answers a queue on the path
		}
		if cause != "" && now.Sub(h.lastDrop) > 2*time.Second {
			h.acks.highFrom = time.Time{}
			before, fps := h.bitrate, h.fps
			h.onCongestion(now, link, cause)
			if h.bitrate != before && h.fps == fps && !h.served() {
				h.rateChanged(now, cause+": a lower bitrate")
			}
		}
	}
	h.settleProbe(now)
	wait := h.recoverWait(now)
	if !h.restartAt.IsZero() || now.Sub(h.lastDrop) < wait || now.Sub(h.lastRestart) < wait {
		return
	}
	changed := false
	if h.fps < h.opts.FPS {
		if up := h.fpsProbe(now); up > h.fps {
			// The automatic bitrate follows the frame rate where only
			// the frame rate held it down, in the same restart.
			follow := h.opts.Bitrate == 0 && h.bitrate >= h.targetBitrate()
			h.fpsPast = h.fpsCeil > 0 && up > h.fpsCeil
			h.fps, h.fpsProbedAt, h.fpsRaisedAt = up, now, now
			if follow {
				b := h.targetBitrate()
				if h.ceilBitrate > 0 && now.Sub(h.ceilAt) < ceilLife {
					b = min(b, max(h.bitrate, h.ceilBitrate*9/10))
				}
				h.bitrate = max(h.bitrate, b)
			}
			changed = true
		}
		if h.fps >= h.opts.FPS {
			h.limitWarn = ""
		}
	}
	if target := h.targetBitrate(); h.opts.Bitrate == 0 && h.bitrate < target && !h.pathControlled() {
		if next, ok := h.probeBitrate(now, target); ok && next > h.bitrate {
			h.bitrate = next
			changed = true
		}
	}
	if changed {
		h.rateChanged(now, fmt.Sprintf("probing the frame rate or bitrate back up: %d fps, %.1f Mbit/s", h.fps, float64(h.bitrate)/1e6))
	}
}

// probeBitrate is the next step of automatic bitrate back up towards
// target after congestion, and whether to take it now. Every step is an
// encoder restart and a key frame, and on a link that really is narrower
// than the target each probe past what it carries ends in congestion
// again: stepping by 1.25 every 15 s regardless gave a constrained link a
// hitch every 15-30 s indefinitely. So the rate climbs by 1.25 up to just
// below the rate that last caused congestion (ceilBitrate, remembered for
// ceilLife), and probes past it only after ceilHold without congestion
// (doubled for every probe in a row that failed, up to eight times) and by
// 1.1 at a time. A climb that would stop short of that mark by less than
// 1.3 goes all the way at once: one restart fewer.
func (h *hostSession) probeBitrate(now time.Time, target int64) (int64, bool) {
	next := min(target, int64(float64(h.bitrate)*recoverFactor))
	if h.ceilBitrate == 0 || now.Sub(h.ceilAt) > ceilLife {
		return next, true
	}
	near := h.ceilBitrate * 9 / 10
	if h.bitrate < near {
		if float64(near) <= float64(h.bitrate)*1.3 {
			return min(target, near), true
		}
		return min(next, near), true
	}
	if now.Sub(h.lastDrop) < ceilHold<<min(h.ceilFails, 3) {
		return 0, false
	}
	return min(target, int64(float64(h.bitrate)*1.1)), true
}

// fitRate runs periodically: once a second it looks at how many frames the
// encoder delivered and how late, and lowers the frame rate to what the
// pipeline sustains when it falls behind its source (see fitAfter).
func (h *hostSession) fitRate(now time.Time) {
	dt := now.Sub(h.encWinStart)
	if dt < time.Second {
		return
	}
	rate := float64(h.encWinFrames) / dt.Seconds()
	late := 0.0
	if h.encWinPipeN > 0 {
		late = h.encWinPipe / float64(h.encWinPipeN)
	}
	h.encWinStart, h.encWinFrames, h.encWinPipe, h.encWinPipeN = now, 0, 0, 0
	asked := float64(h.curFPS())
	period := 1000 / asked
	behind := h.restartAt.IsZero() && now.Sub(h.lastRestart) >= fitAfter &&
		rate < fitSlowRatio*asked && late > fitLate*period+fitLateMS
	if !behind {
		h.slowSince = time.Time{}
		return
	}
	if h.slowSince.IsZero() {
		h.slowSince = now
		return
	}
	if now.Sub(h.slowSince) < fitHold {
		return
	}
	h.slowSince = time.Time{}
	fps := max(minAdaptFPS, int(rate*0.9))
	if fps >= h.fps {
		return
	}
	slog.Debug("desktop: pipeline falls behind its source; lowering the frame rate", "delivered_fps", rate, "late_ms", late, "fps", fps)
	h.fps = fps
	h.noteFPSCeil(now, fps, fitCeilingLife)
	h.notePipeCeil(now, fps)
	h.noteDrop(now)
	h.limitWarn = fmt.Sprintf("the host's capture and encoder keep up with about %.0f fps at %s, so it streams %d fps: more would only queue frames and add latency",
		rate, h.sizeText(), fps)
	if h.opts.Bitrate == 0 {
		h.bitrate = min(h.bitrate, h.targetBitrate())
	}
	h.restartFor(now, fmt.Sprintf("the pipeline falls behind its source (%.0f fps delivered, %.0f ms late): a lower frame rate, %d fps", rate, late, fps))
}

// sizeText is the output size, for messages.
func (h *hostSession) sizeText() string {
	k := h.scaleFactor()
	return fmt.Sprintf("%dx%d", int(float64(h.spec.width)*k)&^1, int(float64(h.spec.height)*k)&^1)
}

// requestKeyframe gets a key frame out soon. The running encoder is asked
// for one where it can be (keyforce.go: about a frame later), unless a
// restart or the encoder's own schedule brings one about as soon.
// Otherwise it comes from the encoder's own schedule if one is due anyway,
// or from a replacement encoder (it starts with one and the old encoder
// streams until it does, see startEncoder). Restarts for key frames are
// spaced out (keyRestartGap): each one costs an encoder start and a large
// key frame, which on an overloaded machine would feed the very backlog
// that caused the request. A second request soon after is served once the
// gap has passed, unless a key frame comes first; it is never dropped,
// which left the viewer frozen until the scheduled key frame. Restarting
// also applies any pending bitrate change, which is why a request made
// while the bitrate is to change takes a restart.
func (h *hostSession) requestKeyframe(now time.Time) {
	gop := time.Duration(h.gopFrames(h.proc != nil && h.proc.kf != nil)) * time.Second / time.Duration(h.fps)
	if h.helloGen != h.wireGen() {
		return // a key frame is already on its way
	}
	if h.next != nil {
		// So is one from the replacement, unless it is slow to come.
		h.keyWhileReplacing(now)
		return
	}
	if rate, ok := h.inPlace(); ok && h.next == nil && h.restartAt.IsZero() && rate != h.proc.rate {
		// A rate the running encoder gives in place is no reason for a
		// restart.
		h.setRate(now, rate, "with the key frame")
	}
	sameRate := h.served()
	if sameRate && h.canForce() {
		soon := 2 * h.framePeriod()
		sinceKey := now.Sub(h.lastKey)
		switch {
		case !h.forceAsked.IsZero():
			// Asked for already.
		case !h.restartAt.IsZero() && h.restartAt.Sub(now) < soon:
		case !h.lastKey.IsZero() && sinceKey > gop-soon && sinceKey < gop+soon:
			// The encoder's own is due.
		default:
			h.forced(now, h.proc.kf.request())
		}
		return
	}
	if !h.restartAt.IsZero() {
		return // a key frame is already on its way
	}
	if sameRate && !h.lastKey.IsZero() && now.Sub(h.lastKey) > gop-keyframeSlack {
		return
	}
	h.keyRestart(now, sameRate, keyRestartWhy+h.noForceWhy(sameRate))
}

// forced notes that the running encoder's filter was sent command seq for
// a key frame. checkForced judges the encoder by the frames it codes from
// here on, and from when the filter takes this command: every place that
// asks for a key frame goes through here, so that the counts of an earlier
// one are never taken for this one's. (They were, for a key frame asked
// while a replacement encoder started and for a change of region: the
// frames coded since an earlier forced key frame counted as coded after
// this one, and an encoder that was merely behind, at 10 frames a second
// on a busy PC, was taken to ignore forced key frames half a second after
// the command. From then on every key frame was a restart, in that session
// and every later one of the host.)
func (h *hostSession) forced(now time.Time, seq int64) {
	if h.forceAsked.IsZero() {
		h.forceAsked, h.forceAskOut = now, h.encOut
	}
	h.forcedKeys++
	h.forceSeq, h.forceApplied = seq, false
}

// noForceWhy says, for a restart's reason, why a key frame takes a restart
// although the encoder runs with key frames on demand ("" when it does not).
func (h *hostSession) noForceWhy(sameRate bool) string {
	switch {
	case h.proc == nil || h.proc.kf == nil:
		return ""
	case !sameRate:
		return " (with a new bitrate)"
	case h.proc.kf.broken.Load():
		return " (the encoder's key frame socket failed)"
	default:
		return " (the encoder's key frame socket is not connected yet)"
	}
}

// keyRestart restarts the encoder for a key frame, keyRestartGap after
// the last such restart at the earliest. keyOnly: nothing else is to
// change.
func (h *hostSession) keyRestart(now time.Time, keyOnly bool, why string) {
	at := now
	if !h.lastKeyRestart.IsZero() {
		at = later(at, h.lastKeyRestart.Add(keyRestartGap))
	}
	h.lastKeyRestart = at
	h.restartAtFor(now, at, why)
	h.keyOnly = keyOnly
}

// keyEcho reports whether a viewer's request for a key frame is one to
// leave unserved: the third in a row that comes right after the key frame
// of a restart for one (keyJustSent), from an encoder that cannot force
// key frames. A viewer asks for a key frame when a hello for the same
// stream comes (desktop.js up to 1.0.10), and a restarted encoder sends a
// hello just ahead of its first key frame; each request brought the next
// restart, hello and request, every keyRestartGap for as long as the
// session lasted (seen with Quick Sync on an ffmpeg without zmq). The
// first two are served: a viewer whose decoder failed on the key frame
// asks right after it too.
func (h *hostSession) keyEcho(now time.Time) bool {
	if !h.keyJustSent(now) {
		h.keyEchoes = 0
		return false
	}
	if h.canForce() || !strings.HasPrefix(h.lastWhy, keyRestartWhy) {
		return false
	}
	h.keyEchoes++
	return h.keyEchoes >= 3
}

// keyRestartWhy is the reason of a restart for a key frame.
const keyRestartWhy = "a key frame for the viewer"

// keyJustSent reports whether a key frame went out so recently that a
// viewer's request for one may have crossed it on the way: about a round
// trip and a little.
func (h *hostSession) keyJustSent(now time.Time) bool {
	if h.lastKey.IsZero() {
		return false
	}
	echo := min(max(2*h.acks.srtt+200*time.Millisecond, 300*time.Millisecond), 1500*time.Millisecond)
	return now.Sub(h.lastKey) < echo
}

// kfIgnoredFrames is how many frames the encoder must code after its
// filter took a key frame command, without the key frame, before it is
// taken to ignore forced key frames: the frames that were already past
// the filter, in the encoder's queue (Quick Sync keeps several), come out
// first.
func kfIgnoredFrames(fps int) uint64 { return uint64(max(12, fps/4)) }

// kfUsable reports whether the next encoder is to run with the filters for
// key frames on demand.
func (h *hostSession) kfUsable() bool {
	if !(h.kfOK || h.kfInband) || h.kfOff {
		return false
	}
	_, refused := kfRefused.Load(kfRefusedKey(h.ffmpeg, h.enc.name))
	return !refused
}

// canForce reports whether the running encoder can be asked for a key
// frame. Its forcer is connected well before the first frame comes out
// (ffmpeg opens the socket as it sets up its filters, and the forcer tries
// every few milliseconds); one that is not, or no longer, is no use.
func (h *hostSession) canForce() bool {
	if h.proc == nil || h.proc.kf == nil {
		return false
	}
	kf := h.proc.kf
	return kf.connected.Load() && !kf.broken.Load()
}

// checkForced runs periodically: a forced key frame that does not come
// (the encoder ignores forced key frames, or its socket is gone) is got
// with a restart instead, and an encoder that ignored one is not asked
// again, in this session or the next.
func (h *hostSession) checkForced(now time.Time) {
	if h.forceAsked.IsZero() || h.proc == nil || h.proc.kf == nil {
		return
	}
	kf := h.proc.kf
	applied, ok := kf.applied(h.forceSeq)
	if ok && !h.forceApplied {
		h.forceApplied, h.forceOut = true, h.encOut
	}
	switch {
	case kf.broken.Load():
	case ok && now.Sub(applied) > keyForceTimeout && h.encOut-h.forceOut >= kfIgnoredFrames(h.fps):
		// Frames that went through the filter after the command came out
		// without the key frame.
		if kf.withRate {
			// The encoder took forced key frames before the filter that
			// drops frames was in its chain (it is only put there after
			// a session ran without it): the chain is to blame, not the
			// encoder. The next encoder runs without that filter, with
			// key frames on demand.
			slog.Info("desktop: the encoder ignored a forced key frame with the frame rate's filter in its chain; restarting it without that filter",
				"encoder", h.enc.name)
			rateProbeSet(h.rateChainOf(h.proc.cfg.backend, h.proc.gpu), errors.New("the encoder ignored a forced key frame with the filter in its chain"), "")
			kf.broken.Store(true)
			break
		}
		slog.Info("desktop: the encoder ignored a forced key frame; restarting it for key frames instead", "encoder", h.enc.name)
		kfRefused.Store(kfRefusedKey(h.ffmpeg, h.enc.name), true)
		h.kfOff = true
		kf.broken.Store(true)
	case now.Sub(h.forceAsked) > keyForceStall && (ok || h.encOut == h.forceAskOut):
		// The encoder took the command but codes too slowly, or it has
		// coded nothing since (it is stalled, or has nothing new): a
		// restart gets the key frame, but forcing is not to blame, and
		// the next encoder is asked again.
		slog.Info("desktop: a forced key frame is late with the encoder behind; restarting it for the key frame",
			"applied", ok, "frames_since", h.encOut-h.forceAskOut)
		h.forceAsked = time.Time{}
		h.keyRestart(now, h.served(), keyRestartWhy+" (a forced one was late)")
		return
	case now.Sub(h.forceAsked) > keyForceStall:
		// Frames come out, but the command never reached the filter:
		// the socket is gone.
		slog.Info("desktop: a forced key frame is late; restarting the encoder for key frames instead")
		h.kfOff = true
		kf.broken.Store(true)
	default:
		return
	}
	h.forceAsked = time.Time{}
	h.requestKeyframe(now)
}

// gpuRetimes reports whether a GPU chain gives the frames timestamps of
// its own, so that the filters for key frames on demand (keyforce.go) go
// after it rather than ahead of it. Quick Sync's video processor
// (vpp_qsv) puts its output in a time base of one frame at the capture's
// rate, 1/60 s at 60 fps: the timestamps' parity in milliseconds, which
// forced key frames go by, came out at random, and the encoder made a key
// frame of half the frames or so (43-55% measured on a PC with Quick
// Sync, 200 of 300 frames with libx264 behind settb=1/60).
func gpuRetimes(chain string) bool { return strings.Contains(chain, "vpp_qsv") }

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (h *hostSession) scheduleRestart(now time.Time) { h.scheduleRestartAt(now, now) }

// scheduleRestartAt asks for a restart at at or as soon after as restarts
// may be made (minRestartGap).
func (h *hostSession) scheduleRestartAt(now, at time.Time) {
	h.scheduleRestartGap(now, at, minRestartGap)
}

// scheduleRestartGap is scheduleRestartAt with gap in place of
// minRestartGap (a change of region, roi.go, waits less).
func (h *hostSession) scheduleRestartGap(now, at time.Time, gap time.Duration) {
	at = later(later(at, now), h.lastRestart.Add(gap))
	h.keyOnly, h.rateOnly = false, false
	if h.restartAt.IsZero() || at.Before(h.restartAt) {
		h.restartAt = at
	}
}

// onEncoderExit decides whether an encoder that died can be restarted.
func (h *hostSession) onEncoderExit(e encExit) error {
	h.proc = nil
	if h.next != nil {
		// Its replacement is starting already and takes over when it
		// delivers (or fails, and is started again: onNextExit).
		slog.Debug("desktop: encoder exited while its replacement starts", "err", e.err)
		return nil
	}
	now := exitClock()
	if e.frames == 0 {
		// Nothing came out: something else is tried (stall.go).
		if done, err := h.onNothing(now, e); done {
			return err
		}
	}
	if captureChangedExit(e.err) && h.onCaptureChanged(now, e) {
		return nil
	}
	fast, slow, gpuBefore := h.countFailure(now, e.gpu)
	if fast <= fastFailLimit && h.boostQSV(e) {
		// A key frame that did not fit Quick Sync's buffer: neither the
		// GPU chain nor the encoder is to blame, the buffer was. The
		// failure still counts, so that the slow rule takes over once
		// the buffer is as large as it gets.
		h.restartFor(now, "a key frame did not fit the encoder's buffer")
		return nil
	}
	if e.gpu && gpuBefore >= 1 && !h.noGPU {
		// The GPU chain works for a while and then fails, again: use the
		// default chain for the rest of the session.
		slog.Info("desktop: the GPU chain keeps failing; using the default one",
			"encoder", h.enc.name, "failures", gpuBefore+1, "window", slowFailWindow, "err", e.err)
		h.noGPU = true
	}
	if fast > fastFailLimit {
		return fmt.Errorf("encoder keeps failing: %v", e.err)
	}
	if slow >= slowFailLimit && h.softwareFallback(now, slow, e.err) {
		h.restartFor(now, "the hardware encoder keeps failing")
		return nil
	}
	slog.Info("desktop: encoder exited, restarting", "frames", e.frames, "err", e.err)
	h.restartFor(now, "the encoder exited")
	return nil
}

// maxBlindRetries is how many encoders in a row may deliver nothing, after
// the session has shown the screen, before that counts as a failure when
// the platform cannot say why (secureDesktop is "").
const maxBlindRetries = 5

// pauseLimit is how long a session waits for the screen to come back.
const pauseLimit = 30 * time.Minute

// pause keeps the session while the screen cannot be captured, trying again
// with a growing interval, and tells the viewer why (HostStats.Paused).
func (h *hostSession) pause(now time.Time, reason string, err error) error {
	if h.pausedSince.IsZero() {
		h.pausedSince = now
		slog.Debug("desktop: the screen cannot be captured for now; waiting for it", "reason", reason, "err", err)
	} else if now.Sub(h.pausedSince) > pauseLimit {
		return fmt.Errorf("the screen could not be captured for %v: %v", pauseLimit, err)
	}
	if reason == "" {
		reason = "the host cannot capture its screen right now"
		if err != nil {
			reason += " (" + err.Error() + ")"
		}
	}
	h.paused = reason
	h.pauseTries++
	h.restartAtFor(now, now.Add(min(2*time.Second, 250*time.Millisecond<<min(h.pauseTries, 4))), "the screen could not be captured: trying again")
	h.sendStats(now)
	return nil
}

// fallbackEncoder moves the session to the next encoder after the current
// one failed to produce anything, if there is one to try.
func (h *hostSession) fallbackEncoder(why error) bool {
	if h.opts.Encoder != "" || !h.enc.hw {
		return false
	}
	h.excluded = append(h.excluded, h.enc.name)
	req := h.request()
	req.forced = ""
	next, err := selectEncoder(h.ctx, h.ffmpeg, req)
	if err != nil {
		return false
	}
	slog.Debug("desktop: encoder produced nothing; trying the next one", "failed", h.enc.name, "next", next.name, "err", why)
	failed := h.enc.name
	h.enc = next
	h.encWarn = fmt.Sprintf("%s could not encode the screen at %s, so the host uses %s", failed, h.sizeText(), next.name)
	h.noGPU = false
	if h.opts.Bitrate == 0 {
		h.bitrate = h.targetBitrate()
	}
	h.updateTenBit(h.ctx)
	return true
}

// onDecodeError handles a viewer that cannot decode the stream whose codec
// string is codec (see "Decoder failure" in protocol.go): a 10-bit stream
// goes back to 8 bits; otherwise the codec is left out for the rest of the
// session and the session moves to the next one the viewer decodes. An
// error means there is nothing else to try, and the stream goes on.
func (h *hostSession) onDecodeError(now time.Time, codec string) error {
	fam := codecFamily(codec)
	if fam == "" {
		return fmt.Errorf("unknown codec %q", codec)
	}
	deep := codecBitDepth(codec) > 8
	if fam != h.enc.codec || deep != h.tenBitArgs {
		return nil // about an earlier stream: the session has moved on
	}
	switch {
	case deep:
		slog.Debug("desktop: the viewer cannot decode 10-bit video; back to 8 bits", "codec", codec)
		h.tenBitOff, h.tenBitOK = true, false
	case h.opts.Encoder != "" || h.opts.Codec != "":
		return fmt.Errorf("the encoder or codec was chosen by the viewer (%s), so the host has nothing else to offer", h.enc.name)
	default:
		decode := h.decode
		if decode == nil {
			decode = []string{codecAV1, codecH264}
		}
		decode = slices.DeleteFunc(slices.Clone(decode), func(c string) bool { return c == fam })
		if len(decode) == 0 {
			return fmt.Errorf("the viewer decodes no codec but %s", codecName(fam))
		}
		req := h.request()
		req.decode = decode
		next, err := selectEncoder(h.ctx, h.ffmpeg, req)
		if err != nil {
			return fmt.Errorf("no other codec: %v", err)
		}
		next = preferGPUChain(h.ctx, h.ffmpeg, h.spec, next, req)
		slog.Debug("desktop: the viewer cannot decode the stream; switching codec", "failed", h.enc.name, "codec", codec, "next", next.name)
		h.encWarn = fmt.Sprintf("the viewer could not decode %s, so the host uses %s", codecName(fam), next.name)
		h.decode, h.enc = decode, next
		h.noGPU = false
		if h.opts.Bitrate == 0 {
			h.bitrate = h.targetBitrate()
		}
		h.updateTenBit(h.ctx)
	}
	// Stop first: the replacement makes a stream of another kind, which
	// must not be taken for the old one's while both run.
	h.stopEncoder()
	h.avc, h.avcC, h.hvc, h.hvcC, h.seqHdr = nil, nil, nil, nil, nil
	h.waitKey = true
	h.restartFor(now, "the viewer cannot decode the stream")
	return nil
}

func (h *hostSession) onControl(c Control) {
	now := time.Now()
	if handled, err := h.rtControl(c, &h.opts); handled {
		if c.Type == ctlTransport {
			h.reply(c, err)
		}
		if seq, ok := h.rtGivenUp(h.acked, h.seq); ok {
			h.acked = seq
			h.rtAcked(now)
		}
		return
	}
	switch c.Type {
	case ctlDecodeError:
		h.reply(c, h.onDecodeError(now, c.Codec))
	case ctlAck:
		// Acks for frames not sent yet are ignored; old ones are no-ops.
		if c.Seq-h.acked <= h.seq-h.acked {
			if c.Seq != h.acked {
				h.rtAcked(now)
			}
			if !c.Dropped {
				h.ackedTotal += h.acks.sizeOf(h.acked, c.Seq)
			}
			h.acked = c.Seq
			if !c.Dropped {
				h.acks.onAck(c.Seq, now)
			}
		}
	case ctlKeyframe:
		if h.keyEcho(now) {
			slog.Debug("desktop: the viewer keeps asking for a key frame right after each restart for one; not served",
				"since_key_ms", now.Sub(h.lastKey).Milliseconds(), "in_a_row", h.keyEchoes)
			break
		}
		h.requestKeyframe(now)
	case ctlROI:
		h.onROI(now, c)
	case ctlBehind:
		// Deltas would only be skipped on the other side: stop sending
		// them until a key frame, and slow down.
		if !h.waitKey {
			h.onCongestion(now, false, "the viewer reports it cannot keep up")
		}
		h.waitKey = true
	case ctlCursor:
		if c.On != h.cursorWant {
			h.cursorWant = c.On
			if !h.rec.active() {
				h.restartFor(now, "the viewer switched the pointer mode")
			}
		}
	case ctlConfig:
		next := h.opts
		if c.FPS != 0 {
			next.FPS = c.FPS
		}
		switch {
		case c.Bitrate < 0:
			next.Bitrate = 0
		case c.Bitrate > 0:
			next.Bitrate = c.Bitrate
		}
		if c.MaxHeight < 0 {
			next.MaxHeight = 0
		} else if c.MaxHeight > 0 {
			next.MaxHeight = c.MaxHeight
		}
		if c.Scale != 0 {
			next.Scale = c.Scale
		}
		if c.Display != nil {
			next.Display = *c.Display
		}
		if c.TenBit != nil {
			h.tenBitWant = *c.TenBit
		}
		if c.Capture != "" {
			next.Capture = c.Capture
		}
		if err := next.normalize(); err != nil {
			h.reply(c, err)
			return
		}
		if next.Display != h.opts.Display || next.Capture != h.opts.Capture && h.capChoice {
			// Another monitor: capture it, and aim input at it. Or
			// another capture of the same one.
			spec, err := discoverCaptureFor(next.Display, next.FPS, next.Capture, h.capChoice)
			if err != nil {
				h.reply(c, err)
				return
			}
			h.setSpec(spec)
		}
		h.reply(c, nil)
		if next.Scale != h.opts.Scale || next.MaxHeight != h.opts.MaxHeight || next.Display != h.opts.Display {
			h.roiReset("the stream's size or monitor changed")
		}
		h.opts = next
		h.fps = next.FPS
		h.resetFPSCeil()
		h.drops, h.limitWarn = nil, ""
		h.bitrate = h.targetBitrate()
		h.restartFor(now, "the viewer changed the settings")
	}
}

// captureMode is Hello.CaptureMode: the capture the client chose, where it
// has a choice.
func (h *hostSession) captureMode() string {
	switch {
	case !h.capChoice:
		return ""
	case h.opts.Capture == CaptureCompatible:
		return CaptureCompatible
	}
	return CaptureAuto
}

func (h *hostSession) sendStats(now time.Time) {
	dt := now.Sub(h.lastStatsAt).Seconds()
	// A stats frame sent out of turn (privacy mode ended) can follow the
	// last one closely: keep the rates finite and sane.
	dt = max(dt, 0.25)
	st := HostStats{
		FPS:        float64(h.sentFrames) / dt,
		Bitrate:    h.bitrate,
		SendRate:   int64(float64(h.sentBytes*8) / dt),
		Dropped:    h.dropped,
		InFlight:   int(h.seq - h.acked),
		PipelineMS: h.pipelineEW,
		CaptureMS:  h.captureEW,
		EncodeMS:   h.encodeEW,
		Restarts:   h.restarts,
		RestartWhy: h.lastWhy,
		ForcedKeys: h.forcedKeys,
		Paused:     h.paused,
		AckMS:      float64(h.acks.srtt.Microseconds()) / 1000,
		WindowMS:   float64(h.acks.window(now).Milliseconds()),
		Capture:    captureName(h.spec),
		// A copy: the stats are encoded on another goroutine.
		RestartCounts: maps.Clone(h.restartCounts),
		FramesTotal:   h.totalFrames,
		RateChanges:   h.rateChanges,
		RateWhy:       h.rateWhy,
	}
	if h.proc != nil {
		st.RateInPlace = h.proc.rateOK
		if h.proc.rate < h.proc.fps {
			st.PassesFPS = h.proc.rate
		}
	}
	if h.spec.stats != nil {
		if c, ok := h.spec.stats(); ok {
			st.CapFPS, st.CapChangedFPS, st.GrabMS, st.PipeMS, st.CapDropped = c.fps, c.changedFPS, c.grabMS, c.pipeMS, c.dropped
		}
	}
	h.rtStats(&st)
	h.sentFrames, h.sentBytes, h.lastStatsAt = 0, 0, now
	// Why the host ended privacy mode goes once, and is not dropped.
	droppable := true
	if why := h.privacyWhy.Swap(nil); why != nil {
		st.PrivacyEnded, droppable = *why, false
	}
	h.enqueueJSON(frameStats, st, droppable)
}

func (h *hostSession) enqueueJSON(typ byte, v any, droppable bool) bool {
	body, err := json.Marshal(v)
	if err != nil {
		return false
	}
	msg := make([]byte, 5+len(body))
	putFrameHead(msg, typ, len(body))
	copy(msg[5:], body)
	return h.enqueue(msg, droppable)
}

// enqueue hands a ready wire frame to the writer. The out channel is sized
// for a full window of video plus control traffic, so this only fails when
// the writer is wedged, in which case dropping is the right thing to do.
func (h *hostSession) enqueue(msg []byte, droppable bool) bool {
	select {
	case h.out <- msg:
		return true
	default:
	}
	if droppable {
		return false
	}
	select {
	case h.out <- msg:
		return true
	case <-time.After(50 * time.Millisecond):
		return false
	case <-h.ctx.Done():
		return false
	}
}

func (h *hostSession) writer() {
	defer close(h.wdone)
	for {
		select {
		case <-h.ctx.Done():
			return
		case msg := <-h.out:
			h.writeBusyUS.Store(time.Now().UnixMicro())
			_, err := h.s.Write(msg)
			h.writeBusyUS.Store(0)
			if err != nil {
				h.werr = err
				return
			}
			if len(msg) >= 5+frameHeaderLen && msg[4] == frameVideo {
				// How long the frame waited on the host (sendQueue).
				now := time.Now().UnixMicro()
				hdr, _ := parseFrameHeader(msg[5:])
				h.writeLagUS.Store(max(0, now-hdr.sent))
				h.writeDoneUS.Store(now)
			}
		}
	}
}

// fatal reports err to the client and ends the session.
func (h *hostSession) fatal(err error) {
	h.stopEncoder()
	body, _ := json.Marshal(errorMsg{Error: err.Error()})
	msg := make([]byte, 5+len(body))
	putFrameHead(msg, frameError, len(body))
	copy(msg[5:], body)
	if h.enqueue(msg, false) {
		// Give the writer a moment to flush what is queued before the
		// error, then the stream is closed by the dispatcher.
		deadline := time.After(2 * time.Second)
		for len(h.out) > 0 {
			select {
			case <-deadline:
				return
			case <-h.wdone:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// readControl reads client messages. Input is injected right here, in
// arrival order and without waiting on the video loop; everything else goes
// to the run loop.
func (h *hostSession) readControl() {
	defer close(h.ctl)
	for {
		var c Control
		if err := wire.ReadJSON(h.s, &c); err != nil {
			return
		}
		h.heard.Store(time.Now().UnixNano())
		switch {
		case c.Type == ctlPing:
			h.enqueueJSON(framePong, pong{T: c.T, Host: time.Now().UnixMicro()}, true)
		case isInput(c.Type):
			h.injMu.Lock()
			if h.inj != nil {
				if err := h.inj.inject(c.input()); err != nil {
					slog.Debug("desktop: input", "err", err)
				}
			}
			h.injMu.Unlock()
		case c.Type == ctlType || c.Type == ctlLock || c.Type == ctlBlockInput || c.Type == ctlBlackout || c.Type == ctlPrivacy ||
			c.Type == ctlAnnotate:
			h.ctlBusy.Store(true)
			err := h.hostControl(c)
			h.heard.Store(time.Now().UnixNano())
			h.ctlBusy.Store(false)
			h.reply(c, err)
		default:
			select {
			case h.ctl <- c:
			case <-h.ctx.Done():
				return
			}
		}
	}
}

// parseSequenceHeaderOBU parses a complete sequence header OBU (with its
// OBU header).
func parseSequenceHeaderOBU(b []byte) (SequenceInfo, error) {
	obus, err := splitOBUs(b)
	if err != nil {
		return SequenceInfo{}, err
	}
	if len(obus) != 1 || obus[0].typ != obuSequenceHeader {
		return SequenceInfo{}, errBadOBU
	}
	return parseSequenceHeader(obus[0].payload)
}

// tailBuffer keeps the last max bytes written to it (ffmpeg's stderr).
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append(t.b[:0], t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

// errorText is the last few meaningful lines, skipping encoder chatter
// (SVT-AV1 prints its banner at info level regardless of -loglevel).
func (t *tailBuffer) errorText() string {
	keep := t.lines()
	if len(keep) > 3 {
		keep = keep[len(keep)-3:]
	}
	return strings.Join(keep, "; ")
}

// exitText is errorText for an encoder that exited, with the last two
// lines before those that a component of ffmpeg wrote ("[hevc_qsv @
// 0x...] Invalid FrameType:0."). Those name the cause, while the last
// lines are ffmpeg's own report of it ("[enc:hevc_qsv] Error encoding a
// frame: ...; Task finished with error code ...; Terminating thread").
func (t *tailBuffer) exitText() string {
	keep := t.lines()
	if len(keep) <= 3 {
		return strings.Join(keep, "; ")
	}
	last := keep[len(keep)-3:]
	var cause []string
	for i := len(keep) - 4; i >= 0 && len(cause) < 2; i-- {
		if l := keep[i]; componentLine(l) && !slices.Contains(cause, l) && !slices.Contains(last, l) {
			cause = append([]string{l}, cause...)
		}
	}
	return strings.Join(append(cause, last...), "; ")
}

// componentLine reports whether l is a message ffmpeg's libraries logged
// for one of their components ("[hevc_qsv @ 0x...] text", "[hevc_qsv]
// text"), not one of the ffmpeg program's own ("[enc:hevc_qsv] ...",
// "[vost#0:0/hevc_qsv @ 0x...] ...").
func componentLine(l string) bool {
	end := strings.IndexByte(l, ']')
	if !strings.HasPrefix(l, "[") || end < 2 {
		return false
	}
	tag, _, _ := strings.Cut(l[1:end], " @ ")
	return tag != "" && !strings.ContainsAny(tag, ":#")
}

// lines are the meaningful lines (see errorText).
func (t *tailBuffer) lines() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var keep []string
	for _, l := range strings.Split(string(t.b), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "Svt[info]") || strings.HasPrefix(l, "Svt[warn]") {
			continue
		}
		keep = append(keep, l)
	}
	return keep
}

func joinWarnings(ws ...string) string {
	var out []string
	for _, w := range ws {
		if w != "" {
			out = append(out, w)
		}
	}
	return strings.Join(out, "; ")
}

// reply answers a control that asked for one.
func (h *hostSession) reply(c Control, err error) {
	if err != nil {
		slog.Debug("desktop: control failed", "type", c.Type, "err", err)
	}
	if c.ID == 0 {
		return
	}
	r := Reply{ID: c.ID, Type: c.Type}
	if err != nil {
		r.Error = err.Error()
	}
	h.enqueueJSON(frameReply, r, false)
}

// hostControl runs one of the controls that act on the host beyond plain
// pointer and key events. All of them need the session to be allowed input:
// a view-only client, or a host whose owner switched input off, gets none.
func (h *hostSession) hostControl(c Control) error {
	if c.Type == ctlPrivacy && !c.On {
		// Taking the cover down is always allowed, whatever happened
		// to the session's input meanwhile.
		return privacy.set(h, false, nil)
	}
	if c.Type == ctlAnnotate {
		return h.annotate(c.Ann)
	}
	h.injMu.Lock()
	reason := unsupportedControls(h.inErr)[c.Type]
	if reason == "" && c.Type == ctlPrivacy {
		// Under injMu, so that neither the owner switching input off
		// (setHostInput) nor the session's teardown can slip between
		// this check and the cover going up: both release the cover
		// under the lock.
		var err error
		if h.privacyEnded {
			err = errors.New("the session has ended")
		} else if err = privacy.set(h, true, h.privacyEnd); err == nil {
			// The "on" itself counts as heard: the watchdog
			// measures quiet from here at the latest.
			h.heard.Store(time.Now().UnixNano())
			if !h.privacyWatching {
				h.privacyWatching = true
				go h.privacyWatch(privacyTick, privacyQuiet)
			}
		}
		h.injMu.Unlock()
		return err
	}
	h.injMu.Unlock()
	if reason != "" {
		return errors.New(reason)
	}
	switch c.Type {
	case ctlType:
		if len(c.Text) > maxTypeText || !utf8.ValidString(c.Text) {
			return fmt.Errorf("text to type must be valid UTF-8 of at most %d bytes", maxTypeText)
		}
		h.injMu.Lock()
		defer h.injMu.Unlock()
		if h.inj == nil {
			if h.inErr != "" {
				return errors.New("input is off for this session: " + h.inErr)
			}
			return errors.New("the session has ended")
		}
		// Typing a long text takes a while; switching input off stops it
		// between characters.
		err := h.inj.typeText(c.Text, h.inputOff.Load)
		if err == nil && h.inputOff.Load() {
			err = errors.New("typing stopped: " + hostInputOff)
		}
		return err
	case ctlLock:
		ctx, cancel := context.WithTimeout(h.ctx, 15*time.Second)
		defer cancel()
		h.injMu.Lock()
		spec := h.ctlSpec
		h.injMu.Unlock()
		return lockScreen(ctx, spec)
	}
	return fmt.Errorf("unknown control %q", c.Type)
}

// annotate runs an "annotate" control: drawing on the host's screen
// (annotate.go). Like the other host controls it needs the session to
// have input.
func (h *hostSession) annotate(ann *Annotation) error {
	if ann == nil {
		return errors.New("annotate: nothing to draw")
	}
	a := *ann
	if err := a.check(); err != nil {
		return err
	}
	// Under injMu, so that neither the owner switching input off nor
	// the session's teardown can slip between this check and the
	// stroke: both clear the session's drawing under the lock.
	h.injMu.Lock()
	defer h.injMu.Unlock()
	if reason := unsupportedControls(h.inErr)[ControlAnnotate]; reason != "" {
		return errors.New(reason)
	}
	if h.annotEnded {
		return errors.New("the session has ended")
	}
	return annot.apply(h, specArea(h.ctlSpec), h.ctlSpec, a)
}

// unsupportedControls lists the controls this host cannot offer to a
// session, with the reason: those the platform lacks (platformUnsupported)
// and, when the session has no input (inputErr says why), all the others.
func unsupportedControls(inputErr string) map[string]string {
	out := map[string]string{}
	for k, v := range platformUnsupported {
		out[k] = v
	}
	if adjustControls != nil {
		adjustControls(out)
	}
	if why := privacyUnsupported(); why != "" {
		out[ControlPrivacy] = why
	}
	if why := annotUnsupported(); why != "" {
		out[ControlAnnotate] = why
	}
	if why := talkUnsupported(); why != "" {
		out[ControlTalk] = why
	}
	if inputErr != "" {
		for _, k := range []string{ControlType, ControlLock, ControlCtrlAltDel, ControlBlockInput, ControlBlackout, ControlPrivacy, ControlAnnotate, ControlTalk} {
			if out[k] == "" {
				out[k] = "input is off for this session: " + inputErr
			}
		}
	}
	return out
}
