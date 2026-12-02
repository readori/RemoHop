package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/nowindow"
)

// Key frames on demand from the running encoder.
//
// ffmpeg cannot be told from outside to code the next frame as a key frame,
// so a key frame used to cost a replacement encoder (a new process, capture
// and encoder set-up): measured with libx264 on Linux, a median 120 ms (p95
// 143 ms) from the request to the key frame at 30 fps, and restarts made
// only for key frames had to be spaced two seconds apart. Instead, the
// encoder runs with
//
//   - the zmq filter at the head of its filter chain, which takes filter
//     commands from a socket and applies them to the next frame;
//   - settb and setpts, which put every timestamp in milliseconds rounded
//     to an even number, or to an odd one once a command switches setpts
//     over;
//   - -force_key_frames with an expression that forces a key frame whenever
//     the parity of the timestamp differs from that of the last forced one.
//
// So switching the parity (one command) makes the next frame a key frame,
// and only that one; timestamps move by at most 2 ms. The encoders turn a
// forced key frame into an IDR frame (libx264, NVENC and Quick Sync with
// their forced-IDR switch; VAAPI, VideoToolbox, libaom and libopenh264 on
// their own). One that does not (SVT-AV1 1.7 with ffmpeg 6.1 ignores forced
// key frames; Media Foundation and AMF may code an I frame that is not an
// IDR) is caught by its key frame not coming once the filter took the
// command (keyForceTimeout), and gets restarts from then on (kfRefused).
// Measured with libx264 on Linux, requests falling anywhere in the frame
// period: a median 19 ms (p95 34 ms) at 30 fps, 11 ms (p95 19 ms) at 60.
//
// The command socket is a Unix socket in a private temporary directory,
// one per encoder, or a loopback TCP port where ffmpeg cannot be reached
// on a Unix socket (kfMakers; the probe, keyForceWorks, finds which). An
// ffmpeg without the zmq filter (it needs a build with libzmq), or
// forceKeyEnv set to 0 on the host, keeps the restarts.
//
// ffmpeg's own way in without a socket, the interactive "c" command on its
// standard input, was measured and left out. It reaches the same filters,
// on Windows through a pipe too, but ffmpeg looks at its input only between
// two progress reports and at most every 100 ms: a command took 170-410 ms
// with ffmpeg 9.1 on Windows (17-130 ms with -stats_period 0.02), 16-130 ms
// with 6.1 on Linux. It takes one command per look, so a region's four crop
// options and its key frame reached the filters over 0.5 s (2.3 s without
// -stats_period), as frames of sizes in between; the zmq filter takes the
// batch before one frame. Its reply comes on the error output, among the
// encoder's own lines. And the input is taken where the screen comes in on
// it (a shared capture) or the Windows service starts the encoder.
const forceKeyEnv = "REMOHOP_FORCE_KEYFRAMES"

const (
	// keyForceGap spaces out forced key frames: each is a large frame, and
	// a link that is already behind would only fall further behind.
	keyForceGap = 500 * time.Millisecond
	// keyForceTimeout is how long after the filter took the command (and
	// so a frame was on its way to the encoder) the key frame may take
	// before the encoder is taken not to honour forced key frames.
	keyForceTimeout = 500 * time.Millisecond
	// keyForceStall is how long a forced key frame may take in all (the
	// socket being connected again, say) before a restart gets it.
	keyForceStall = 2 * time.Second
	// keyForceDial is how long a forcer tries to reach its encoder's
	// socket, which appears once ffmpeg has set up its filters.
	keyForceDial = firstFrameTimeout
	// kfFilterName names the setpts instance the commands go to.
	kfFilterName = "setpts@remohop_kf"
)

// kfExpr is the -force_key_frames expression: a frame whose timestamp (in
// the encoder's 1/1000 time base) has another parity than the last forced
// key frame's. prev_forced_t is NaN until the first, which makes the first
// frame a forced key frame; it is one anyway.
const kfExpr = "expr:not(eq(mod(round(t*1000),2),mod(round(prev_forced_t*1000),2)))"

// kfPTS is the setpts expression for a parity, in milliseconds (settb puts
// the frames in that time base first). It has no commas, so it needs no
// escaping in a filter graph or a command.
func kfPTS(odd bool) string {
	if odd {
		return "2*floor(PTS/2)+1"
	}
	return "2*floor(PTS/2)"
}

// forceKeyOff reports whether the host's owner turned forced key frames off.
func forceKeyOff() bool { return os.Getenv(forceKeyEnv) == "0" }

// filterEscape quotes s as a filter option value inside a filter graph
// description: once for the option parser, once for the graph parser.
func filterEscape(s string) string {
	esc := func(s, special string) string {
		var b strings.Builder
		for _, r := range s {
			if strings.ContainsRune(special, r) {
				b.WriteByte('\\')
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	return esc(esc(s, `\':`), `\'[],;`)
}

// keyForcer asks one running encoder for key frames.
type keyForcer struct {
	// dir holds the socket ("" for TCP) and is in base ("": the temporary
	// directory), which goes with the last dir in it if dropBase; sock is the
	// name this process dials (on network: "unix", or "tcp" for a
	// loopback port) and addr the address the zmq filter binds.
	dir, sock, addr string
	base            string
	dropBase        bool
	network         string
	want            chan struct{}
	stop            chan struct{}
	once            sync.Once
	// broken: the forcer cannot reach the encoder (or lost it); key frames
	// then take a restart. connected: it can send a command now.
	broken, connected atomic.Bool
	// asked counts requests. appliedSeq is the count the last command the
	// filter took covers, appliedAt when it took it (Unix nanoseconds).
	asked, appliedSeq, appliedAt atomic.Int64
	// Regions (roi.go): roiWant is the newest region asked for, roiDone
	// the last one the filters took, with the key frame that starts it.
	// roiSent, owned by run, is the last one sent on this connection.
	roiWant atomic.Pointer[roiReq]
	roiDone atomic.Pointer[roiApplied]
	roiN    atomic.Int64
	roiSent int64
	// The frame rate in place (rate.go): withRate says the filters include
	// the one that drops frames (only in a chain where it is known to
	// work, rateprobe.go), rate0 is the rate they
	// start with (0: every frame), rateWant the newest one asked for,
	// rateDone the number of the last one the filter took, rateBroken that
	// it refused one. rateSent, owned by run, is the last one sent on
	// this connection.
	withRate   bool
	rate0      float64
	rateWant   atomic.Pointer[rateReq]
	rateN      atomic.Int64
	rateDone   atomic.Int64
	rateBroken atomic.Bool
	rateCh     chan struct{}
	rateSent   int64
	// dialWait, if set, replaces keyForceDial for the first connection
	// (a probe's), and quiet keeps a probe's failures out of the log.
	dialWait time.Duration
	quiet    bool
	// dialErr is why the forcer could not reach its encoder, once broken.
	dialErr atomic.Pointer[string]
	// inband: there is no socket; the capture hub that feeds the encoder
	// gives the frames timestamps of the parity the key frames need
	// (mkvpipe.go), asking frameParity for each. odd and lastKey belong to
	// that writer.
	inband  bool
	odd     bool
	lastKey time.Time
	// direct: an in-band forcer whose encoder is VideoToolbox in this
	// process (vt_session_darwin.go), which also takes regions and frame
	// rates from it.
	direct bool
	// remove, if set, replaces removeKFDir at close (tests).
	remove func(dir string) error
}

// roiReq is a region asked of the encoder's crop filter; seq counts them.
type roiReq struct {
	seq int64
	r   Region
}

// roiApplied is a region the crop filter took: the next frame was cropped
// to it and forced to be a key frame, with odd timestamps if odd (see
// kfPTS).
type roiApplied struct {
	seq int64
	r   Region
	odd bool
}

// roiCommands are the crop filter's commands for r. Each changes one of
// its options; they go in one batch with the key frame's, so that the
// filter takes them all before the same frame. The whole screen is the
// crop's input as it is.
func roiCommands(r Region) []string {
	if r.whole() {
		return []string{roiFilterName + " w iw", roiFilterName + " h ih", roiFilterName + " x 0", roiFilterName + " y 0"}
	}
	return []string{
		fmt.Sprintf("%s w %d", roiFilterName, r.W), fmt.Sprintf("%s h %d", roiFilterName, r.H),
		fmt.Sprintf("%s x %d", roiFilterName, r.X), fmt.Sprintf("%s y %d", roiFilterName, r.Y),
	}
}

// newKeyForcer prepares a forcer: its socket's directory, private to this
// user, in the temporary directory.
func newKeyForcer() (*keyForcer, error) { return newKeyForcerIn("") }

// newKeyForcerIn is newKeyForcer with the socket's directory in base
// ("" for the temporary directory), which it creates if need be.
func newKeyForcerIn(base string) (*keyForcer, error) {
	if base != "" {
		if err := os.MkdirAll(base, 0o700); err != nil {
			return nil, err
		}
	}
	sweepKFDirs(base)
	if why, bad := kfBad.Load(base); bad {
		return nil, errors.New(why.(string))
	}
	dir, err := os.MkdirTemp(base, "remohop-kf-")
	if err != nil {
		return nil, err
	}
	sock := filepath.Join(dir, "s")
	// sun_path holds 104 bytes on macOS and BSD, 108 on Linux.
	if len(sock) > 100 {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("socket path %s is too long", sock)
	}
	return &keyForcer{dir: dir, base: base, sock: sock, addr: "ipc://" + sock, network: "unix", want: make(chan struct{}, 1), stop: make(chan struct{})}, nil
}

// newHomeKeyForcer prepares a forcer whose socket is in a directory of its
// own in the user's home directory, private to the user: the second place
// on Windows, for a PC where Windows binds no Unix socket under
// %AppData%, the temporary directory included. On the test PC 761
// (Windows Home, whose AppData carries the "encrypted" attribute although
// that edition encrypts nothing) ffmpeg's bind failed everywhere under
// AppData with "Invalid argument" and worked in the profile's own
// directory, Documents, %Public% and %ProgramData%. The directory is there
// only while an encoder uses it.
func newHomeKeyForcer() (*keyForcer, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	base := filepath.Join(home, ".remohop-kf")
	var k *keyForcer
	// Twice: another forcer's close may remove the empty directory between
	// its making and the socket directory's.
	for try := 0; try < 2; try++ {
		if err = os.MkdirAll(base, 0o700); err != nil {
			return nil, err
		}
		if err = config.MakePrivate(base); err != nil {
			return nil, err
		}
		if k, err = newKeyForcerIn(base); err == nil {
			k.dropBase = true
			return k, nil
		}
	}
	os.Remove(base) // if empty
	return nil, err
}

// newTCPKeyForcer prepares a forcer whose zmq filter binds a free port on
// the loopback address: the fallback where no Unix socket works. On
// Windows that is common: an ffmpeg whose libzmq has no ipc transport
// (Gyan's builds: "Protocol not supported") has no other way in. Any local
// process could send the filters a command through
// it (a key frame, the region); nothing comes back out of it, and it is
// not reachable from the network.
func newTCPKeyForcer() (*keyForcer, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	a := l.Addr().String()
	l.Close()
	return &keyForcer{sock: a, addr: "tcp://" + a, network: "tcp", want: make(chan struct{}, 1), stop: make(chan struct{})}, nil
}

// sweepKFDirs removes, once per base and process, the socket directories
// an earlier run left behind (one that ended before close had removed its
// socket): those older than kfStale whose socket nobody listens on, so
// not a running encoder's, of this or another process, however long it has
// run. One that cannot be removed stops the use of the directory (kfStuck);
// the probe then moves on to the next kind.
func sweepKFDirs(base string) {
	if _, done := kfSwept.LoadOrStore(base, true); done {
		return
	}
	root := base
	if root == "" {
		root = os.TempDir()
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "remohop-kf-") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		sock := filepath.Join(dir, "s")
		if fi, err := e.Info(); err != nil || time.Since(fi.ModTime()) < kfStale {
			continue
		}
		if c, err := net.DialTimeout("unix", sock, 200*time.Millisecond); err == nil {
			c.Close()
			continue
		}
		if err := removeKFDir(dir); err != nil {
			kfStuck(base, dir, err)
		}
	}
}

// kfStale is how old a socket directory is before sweepKFDirs looks at it:
// older than an encoder that has yet to bind its socket (keyForceDial).
const kfStale = 2 * time.Minute

var (
	kfSwept sync.Map
	// kfBad: the bases (as newKeyForcerIn takes them) where sockets'
	// files cannot be removed, with why.
	kfBad sync.Map
)

// removeKFDir removes a forcer's directory, its socket file first
// (removeSocketFile: Windows 11 and Windows Server 2025 on the test runners
// delete one like any file, while ffmpeg has it bound too; the test PC 761
// keeps the one a failed bind left).
func removeKFDir(dir string) error {
	serr := removeSocketFile(filepath.Join(dir, "s"))
	err := os.RemoveAll(dir)
	if err != nil && serr != nil {
		return fmt.Errorf("%w (its socket's file: %v)", err, serr)
	}
	return err
}

// kfStuck is called for dir, a socket directory in base that could not be
// removed. If it still holds its socket's file, Windows leaves such files
// there for good, and no more sockets go into base in this process (kfBad),
// so that they do not pile up: on 761 every bind that failed under AppData
// left one, 15 by the last count, one more at every start of the app. The
// directory itself is the record: while it is there, the next run finds it
// (sweepKFDirs) before it binds anything.
func kfStuck(base, dir string, err error) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if e.Name() != "s" {
			continue
		}
		if _, was := kfBad.LoadOrStore(base, fmt.Sprintf("the socket left in %s cannot be removed: no more sockets there", dir)); !was {
			slog.Info("desktop: a key frame socket's file cannot be removed; no more sockets go into that directory", "dir", dir, "err", err)
		}
	}
}

// kfMaker prepares a forcer with one kind of socket.
type kfMaker func() (*keyForcer, error)

// kfMakers are the kinds of socket a forcer may use, in the order the
// probe tries them (kfProbeAny): a Unix socket in the temporary directory,
// on Windows one in the home directory (newHomeKeyForcer), then a loopback
// TCP port. The indexes are kfKindNames'.
//
// Windows had two more, which are gone:
//   - a directory under %ProgramData%\RemoHop. That is the Windows
//     service's state directory, for SYSTEM and the Administrators only:
//     where the service is installed a user cannot make anything there
//     ("Access is denied", the test PC 761), and where it is not yet, a
//     directory a user makes there, or a socket left in it (a reparse
//     point), makes `remohop service install` refuse the directory;
//   - an abstract name, which Windows binds and then refuses to connect
//     to ("An invalid argument was supplied": 761, Windows 11 26200 and
//     Windows Server 2025 alike).
func kfMakers() []kfMaker {
	if runtime.GOOS == "windows" {
		return []kfMaker{newKeyForcer, newHomeKeyForcer, newTCPKeyForcer}
	}
	return []kfMaker{newKeyForcer, newTCPKeyForcer}
}

// kfKindNames names kfMakers' kinds, for the log and the tests.
func kfKindNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"temporary directory", "home directory", "loopback TCP"}
	}
	return []string{"temporary directory", "loopback TCP"}
}

// kfUnixCheck says, for the log of a probe whose Unix socket failed,
// whether this process can itself bind a Unix socket in the temporary
// directory and reach it. That tells an ffmpeg whose libzmq cannot from a
// system that binds none there: on 761 this program's own control socket
// failed to bind like ffmpeg's. libzmq's own reason does not tell: on
// Windows it reports the C library's last error, which a socket call does
// not set ("No such file or directory" for a bind that Windows refused
// with "a dead network").
func kfUnixCheck() string {
	k, err := newKeyForcer()
	if err != nil {
		return "" // the probe's forcer failed the same way
	}
	defer k.close()
	ln, err := net.Listen("unix", k.sock)
	if err != nil {
		return "this process cannot bind a Unix socket there either: " + err.Error()
	}
	defer ln.Close()
	c, err := net.DialTimeout("unix", k.sock, time.Second)
	if err != nil {
		return "this process binds a Unix socket there but cannot connect to it: " + err.Error()
	}
	c.Close()
	return "this process binds and reaches a Unix socket there"
}

// newKeyForcerFor prepares a forcer for ffmpeg, with the kind of socket its
// probe found to work (keyForceWorks).
func newKeyForcerFor(ffmpeg string) (*keyForcer, error) {
	kfProbeMu.Lock()
	kind := kfKind[ffmpeg]
	kfProbeMu.Unlock()
	m := kfMakers()
	if kind < 0 || kind >= len(m) {
		kind = 0
	}
	return m[kind]()
}

// newInbandKeyForcer prepares a forcer for an encoder that reads the capture
// hub's Matroska stream, whose timestamps carry the requests: no socket, no
// zmq filter (mkvpipe.go). It cannot change a region or anything else; the
// crop of a region then takes a restart (roi.go).
func newInbandKeyForcer() *keyForcer {
	return &keyForcer{inband: true, want: make(chan struct{}, 1), stop: make(chan struct{})}
}

// filters is the head of the encoder's filter chain.
func (k *keyForcer) filters() string {
	if k.inband {
		// The stream's own timestamps are milliseconds already.
		return "settb=1/1000"
	}
	chain := "zmq=b=" + filterEscape(k.addr) + ",settb=1/1000," + kfFilterName + "=expr=" + kfPTS(false)
	if k.withRate {
		chain += "," + rateFilter(k.rate0)
	}
	return chain
}

// start connects to the encoder in the background and then sends a command
// for every request. An in-band forcer has nothing to connect to.
func (k *keyForcer) start() {
	if k.inband {
		k.connected.Store(true)
		return
	}
	if k.rateCh == nil {
		k.rateCh = make(chan struct{}, 1) // wakes run for a frame rate (rate.go)
	}
	go k.run()
}

// kfWay names how kf gets key frames, for the log.
func kfWay(kf *keyForcer) string {
	switch {
	case kf == nil:
		return "restart"
	case kf.direct:
		return "videotoolbox"
	case kf.inband:
		return "timestamps"
	}
	return "zmq " + kf.network
}

// frameParity is, for an in-band forcer, the parity of the next frame's
// timestamp: it flips when a key frame was asked for (and keyForceGap has
// passed since the last), and that frame is then a forced key frame, as
// when the zmq filter takes a command. Called by the one goroutine that
// writes the encoder's frames.
func (k *keyForcer) frameParity(now time.Time) bool {
	if n := k.asked.Load(); n > k.appliedSeq.Load() && now.Sub(k.lastKey) >= keyForceGap {
		k.odd, k.lastKey = !k.odd, now
		k.appliedAt.Store(now.UnixNano())
		k.appliedSeq.Store(n)
	}
	return k.odd
}

// request asks for a key frame and returns the request's number (see
// applied); requests made while one is on its way come to one.
func (k *keyForcer) request() int64 {
	n := k.asked.Add(1)
	select {
	case k.want <- struct{}{}:
	default:
	}
	return n
}

// requestRegion asks the encoder's crop filter for region r, with a key
// frame, and returns the key frame request's number (see applied). A newer
// region replaces one that has not been sent.
func (k *keyForcer) requestRegion(r Region) int64 {
	k.roiWant.Store(&roiReq{seq: k.roiN.Add(1), r: r})
	return k.request()
}

// applied reports when the filter took the command for request n, if it
// has: the next frame then went to the encoder as a forced key frame.
func (k *keyForcer) applied(n int64) (time.Time, bool) {
	if k.appliedSeq.Load() < n {
		return time.Time{}, false
	}
	return time.Unix(0, k.appliedAt.Load()), true
}

// close stops the forcer and removes its socket. Safe to call more than
// once.
func (k *keyForcer) close() {
	k.once.Do(func() {
		close(k.stop)
		remove := func(dir string) error {
			f := k.remove
			if f == nil {
				f = removeKFDir
			}
			err := f(dir)
			if err == nil && k.dropBase {
				os.Remove(k.base) // once the last encoder's socket is gone
			}
			return err
		}
		if k.dir == "" || remove(k.dir) == nil {
			return
		}
		// Not removed (something still holds the socket's file, or it is
		// one that Windows keeps, as 761 does): again for a while, without
		// keeping the session waiting.
		go func() {
			var err error
			for i := 0; i < kfRemoveTries; i++ {
				time.Sleep(kfRemoveWait)
				if err = remove(k.dir); err == nil {
					return
				}
			}
			slog.Info("desktop: cannot remove the key frame socket's directory", "dir", k.dir, "err", err)
			kfStuck(k.base, k.dir, err)
		}()
	})
}

// A forcer's directory that cannot be removed at close is tried again
// kfRemoveTries times, kfRemoveWait apart; sweepKFDirs takes what is left.
const (
	kfRemoveTries = 20
	kfRemoveWait  = 250 * time.Millisecond
)

// maxKFReconnects bounds how often a forcer reconnects to its encoder.
const maxKFReconnects = 8

func (k *keyForcer) run() {
	var z *zmtpConn
	defer func() {
		if z != nil {
			z.c.Close()
		}
	}()
	// ffmpeg sets its filters up anew when the input changes (it may do
	// so right after the first frames), which closes the socket and opens
	// it again with the filters as on the command line: setpts back at
	// even timestamps. The forcer then connects again; the request in
	// flight, if any, is sent again.
	odd, pending := false, false
	wanted := false // a key frame is asked for and not sent yet
	var last time.Time
	for tries := 0; ; tries++ {
		if z != nil {
			z.c.Close()
		}
		var err error
		if z, err = k.connect(tries == 0); err != nil {
			if !k.stopped() {
				if !k.quiet {
					slog.Info("desktop: cannot reach the encoder for key frames; restarting it for them instead", "err", err)
				}
				// A probe's too: it then fails at once rather than when
				// ffmpeg ends.
				why := err.Error()
				k.dialErr.Store(&why)
				k.broken.Store(true)
			}
			return
		}
		odd = false
		if k.roiSent > 0 {
			// The filters are back as on the command line, the crop
			// included: send the region again, with a key frame.
			k.roiSent, pending = 0, true
		}
		// So is the frame rate: the newest one asked for goes again.
		k.rateSent = 0
		k.connected.Store(true)
		for err == nil {
			// What there is to send: a key frame (asked for and due, or
			// to be sent again), a new frame rate, or both. A key frame
			// waits for keyForceGap; a frame rate does not wait for it.
			now := time.Now()
			keyDue := pending || wanted && !now.Before(last.Add(keyForceGap))
			rate := k.rateWant.Load()
			if rate != nil && (rate.seq <= k.rateSent || k.rateBroken.Load()) {
				rate = nil
			}
			if !keyDue && rate == nil {
				var gap <-chan time.Time
				if wanted {
					gap = time.After(time.Until(last.Add(keyForceGap)))
				}
				select {
				case <-k.stop:
					return
				case <-k.want:
					wanted = true
				case <-k.rateCh:
				case <-gap:
				}
				continue
			}
			var msgs []string
			if rate != nil {
				msgs = append(msgs, rateFilterName+" enable "+rateExpr(rate.fps))
			}
			var seq int64
			var rr *roiReq
			if keyDue {
				odd, pending, wanted, last = !odd, true, false, now
				// Every request made so far is covered: those made later
				// left a signal in want.
				seq = k.asked.Load()
				// A region to change to goes in the same batch, before
				// the key frame's command.
				if rr = k.roiWant.Load(); rr != nil && rr.seq > k.roiSent {
					msgs = append(msgs, roiCommands(rr.r)...)
				} else {
					rr = nil
				}
				msgs = append(msgs, kfFilterName+" expr "+kfPTS(odd))
			}
			// The filter answers as it takes the next frame, which is
			// then coded as a key frame.
			var replies []string
			replies, err = z.batch(msgs, 5*time.Second)
			for i, reply := range replies {
				if err != nil || strings.HasPrefix(reply, "0 ") || reply == "0" {
					continue
				}
				if rate != nil && i == 0 {
					// The frame rate takes restarts from here on; key
					// frames are not affected.
					if !k.quiet {
						slog.Info("desktop: the encoder's filters refused a frame rate; restarting it for frame rates instead", "reply", reply)
					}
					k.rateBroken.Store(true)
					continue
				}
				err = fmt.Errorf("filter replied %q to %q", reply, msgs[i])
				tries = maxKFReconnects // not a connection that went away
			}
			if err != nil {
				break
			}
			if rate != nil {
				k.rateSent = rate.seq
				if !k.rateBroken.Load() {
					k.rateDone.Store(rate.seq)
				}
			}
			if keyDue {
				pending = false
				if rr != nil {
					k.roiSent = rr.seq
					k.roiDone.Store(&roiApplied{seq: rr.seq, r: rr.r, odd: odd})
				}
				k.appliedAt.Store(time.Now().UnixNano())
				k.appliedSeq.Store(seq)
			}
		}
		k.connected.Store(false)
		if k.stopped() {
			return
		}
		if tries >= maxKFReconnects {
			slog.Info("desktop: lost the encoder's key frame socket; restarting it for key frames instead", "err", err)
			k.broken.Store(true)
			return
		}
		slog.Info("desktop: the encoder's key frame socket closed; connecting again", "err", err)
	}
}

// connect dials the encoder's socket, waiting for it to appear (first) or
// to come back, and does the ZMTP handshake.
func (k *keyForcer) connect(first bool) (*zmtpConn, error) {
	wait := 5 * time.Second
	if first {
		wait = keyForceDial
		if k.dialWait > 0 {
			wait = k.dialWait
		}
	}
	deadline := time.Now().Add(wait)
	for {
		network := k.network
		if network == "" {
			network = "unix"
		}
		c, err := net.DialTimeout(network, k.sock, time.Second)
		if err == nil {
			z := &zmtpConn{c: c}
			if err = z.handshake(); err == nil {
				// close unblocks a request waiting for its reply.
				go func() {
					<-k.stop
					c.Close()
				}()
				return z, nil
			}
			c.Close()
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-k.stop:
			return nil, errors.New("stopped")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (k *keyForcer) stopped() bool {
	select {
	case <-k.stop:
		return true
	default:
		return false
	}
}

// zmtpConn is the client end of a ZeroMQ REQ socket (ZMTP 3.0 with the
// NULL mechanism), just enough to send the zmq filter its commands.
type zmtpConn struct {
	c net.Conn
}

func (z *zmtpConn) handshake() error {
	z.c.SetDeadline(time.Now().Add(5 * time.Second))
	defer z.c.SetDeadline(time.Time{})
	var g [64]byte
	g[0], g[9], g[10], g[11] = 0xff, 0x7f, 3, 0
	copy(g[12:32], "NULL")
	if _, err := z.c.Write(g[:]); err != nil {
		return err
	}
	var peer [64]byte
	if _, err := io.ReadFull(z.c, peer[:]); err != nil {
		return err
	}
	if peer[0] != 0xff || peer[9] != 0x7f || peer[10] < 3 {
		return errors.New("not a ZMTP 3 peer")
	}
	if mech := string(bytes.TrimRight(peer[12:32], "\x00")); mech != "NULL" {
		return fmt.Errorf("peer wants security mechanism %q", mech)
	}
	// A DEALER, not a REQ: it may send several requests before the
	// replies come, which the zmq filter's REP socket answers in order.
	// The commands of a batch reach the filter together and it takes them
	// all before the same frame.
	ready := []byte("\x05READY\x0bSocket-Type")
	ready = binary.BigEndian.AppendUint32(ready, 6)
	ready = append(ready, "DEALER"...)
	if err := z.writeFrame(0x04, ready); err != nil {
		return err
	}
	flags, body, err := z.readFrame()
	if err != nil {
		return err
	}
	if flags&0x04 == 0 || !bytes.HasPrefix(body, []byte("\x05READY")) {
		return fmt.Errorf("peer answered the handshake with %q", body)
	}
	return nil
}

// request sends one message and returns the reply.
func (z *zmtpConn) request(msg string, timeout time.Duration) (string, error) {
	r, err := z.batch([]string{msg}, timeout)
	if err != nil {
		return "", err
	}
	return r[0], nil
}

// batch sends messages in one write and returns their replies, in order.
func (z *zmtpConn) batch(msgs []string, timeout time.Duration) ([]string, error) {
	z.c.SetDeadline(time.Now().Add(timeout))
	defer z.c.SetDeadline(time.Time{})
	var b []byte
	for _, m := range msgs {
		// Each message starts with an empty delimiter frame, as a REQ
		// socket's do.
		b = appendFrame(b, 0x01, nil)
		b = appendFrame(b, 0x00, []byte(m))
	}
	if _, err := z.c.Write(b); err != nil {
		return nil, err
	}
	replies := make([]string, 0, len(msgs))
	for range msgs {
		var parts [][]byte
		for {
			flags, body, err := z.readFrame()
			if err != nil {
				return replies, err
			}
			if flags&0x04 != 0 {
				continue // a command (heartbeat), not part of the reply
			}
			parts = append(parts, body)
			if flags&0x01 == 0 {
				break
			}
		}
		// The reply is the last frame after the empty delimiter.
		replies = append(replies, strings.TrimRight(string(parts[len(parts)-1]), "\x00"))
	}
	return replies, nil
}

func (z *zmtpConn) writeFrame(flags byte, body []byte) error {
	_, err := z.c.Write(appendFrame(nil, flags, body))
	return err
}

// appendFrame appends one ZMTP frame to b.
func appendFrame(b []byte, flags byte, body []byte) []byte {
	if len(body) > 255 {
		b = binary.BigEndian.AppendUint64(append(b, flags|0x02), uint64(len(body)))
	} else {
		b = append(b, flags, byte(len(body)))
	}
	return append(b, body...)
}

func (z *zmtpConn) readFrame() (flags byte, body []byte, err error) {
	var h [9]byte
	if _, err = io.ReadFull(z.c, h[:2]); err != nil {
		return
	}
	flags = h[0]
	n := uint64(h[1])
	if flags&0x02 != 0 {
		if _, err = io.ReadFull(z.c, h[2:9]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(h[1:9])
	}
	if n > 1<<16 {
		return 0, nil, fmt.Errorf("ZMTP frame of %d bytes", n)
	}
	body = make([]byte, n)
	_, err = io.ReadFull(z.c, body)
	return
}

// keyForceWorks reports whether ffmpeg can run the filters key frames on
// demand need: the zmq filter (which needs a build with libzmq) bound to a
// Unix socket, settb and setpts, with the -force_key_frames expression. The
// answer is kept like an encoder probe's.
func keyForceWorks(ctx context.Context, ffmpeg string) bool {
	if ffmpeg == "" {
		return false
	}
	kfProbeMu.Lock()
	defer kfProbeMu.Unlock()
	bin := stampOf(ffmpeg)
	if p, ok := kfProbeCache[ffmpeg]; ok && p.bin.current(bin, p.at, failedProbeLife) {
		return p.err == nil
	}
	kind, err := kfProbeAny(ctx, ffmpeg)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		// Where the encoders in this process are offered (macOS:
		// VideoToolbox), sessions use ffmpeg's encoders only as a
		// fallback, and the line would read as a problem in every log.
		level := slog.LevelInfo
		if vtListed() {
			level = slog.LevelDebug
		}
		slog.Log(ctx, level, "desktop: ffmpeg cannot force key frames on demand; restarting the encoder for them instead", "err", err)
	}
	kfProbeCache[ffmpeg] = probed{err: err, at: time.Now(), bin: bin}
	kfKind[ffmpeg] = kind
	return err == nil
}

// kfProbeAny probes ffmpeg with each kind of socket (kfMakers) until one
// works, and returns its index; err is the first kind's failure if none
// does.
func kfProbeAny(ctx context.Context, ffmpeg string) (kind int, err error) {
	names := kfKindNames()
	var fails []string
	noIPC := false
	for i, m := range kfMakers() {
		if noIPC && names[min(i, len(names)-1)] != "loopback TCP" {
			continue // no other Unix socket will do
		}
		e := kfProbe(ctx, ffmpeg, m)
		if e == nil {
			if i > 0 {
				slog.Info("desktop: key frames on demand through another socket", "kind", i, "socket", names[min(i, len(names)-1)], "failed", strings.Join(fails, "; "))
			}
			return i, nil
		}
		why := names[min(i, len(names)-1)] + ": " + e.Error()
		// No zmq filter at all: no other socket will do.
		if strings.Contains(e.Error(), "No such filter") || ctx.Err() != nil {
			fails = append(fails, why)
			break
		}
		// A libzmq without the ipc transport says so (Gyan's builds for
		// Windows); anything else may be the system's doing.
		if strings.Contains(e.Error(), "Protocol not supported") {
			noIPC = true
		} else if i == 0 {
			if own := kfUnixCheck(); own != "" {
				why += " (" + own + ")"
			}
		}
		fails = append(fails, why)
	}
	return 0, errors.New(strings.Join(fails, "; "))
}

// refreshKeyForce probes again, for refreshProbes, a key frame probe of
// ffmpeg that failed more than failedProbeLife ago.
func refreshKeyForce(ctx context.Context, ffmpeg string, bin binStamp) {
	kfProbeMu.Lock()
	p, ok := kfProbeCache[ffmpeg]
	kfProbeMu.Unlock()
	if !ok || p.err == nil || time.Since(p.at) < failedProbeLife {
		return
	}
	kind, err := kfProbeAny(ctx, ffmpeg)
	kfProbeMu.Lock()
	kfProbeCache[ffmpeg] = probed{err: err, at: time.Now(), bin: bin}
	kfKind[ffmpeg] = kind
	kfProbeMu.Unlock()
}

var (
	kfProbeMu    sync.Mutex
	kfProbeCache = map[string]probed{}
	// kfKind: the kind of socket (an index into kfMakers) that worked
	// with ffmpeg.
	kfKind = map[string]int{}
	// kfRefused are encoders (by ffmpeg and name) that did not code a key
	// frame when one was forced: they get restarts instead from then on.
	kfRefused sync.Map
)

// kfProbe runs ffmpeg with the filters for key frames on demand and a
// forcer of one kind, and reports whether a command reached the zmq
// filter: binding the socket is not enough (Windows binds a Unix socket
// with an abstract name, and connects to none).
func kfProbe(ctx context.Context, ffmpeg string, forcer kfMaker) error {
	_, err := kfProbeRun(ctx, ffmpeg, forcer, "error")
	return err
}

// kfProbeRun is kfProbe with ffmpeg logging at loglevel; it also returns
// all that ffmpeg wrote (the tests show it where a kind fails).
func kfProbeRun(ctx context.Context, ffmpeg string, forcer kfMaker, loglevel string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	k, err := forcer()
	if err != nil {
		return "", err
	}
	defer k.close()
	k.dialWait, k.quiet = kfProbeDial, true
	args := []string{"-hide_banner", "-nostdin", "-nostats", "-loglevel", loglevel, "-re",
		"-f", "lavfi", "-i", "color=c=gray:s=64x64:r=10", "-t", "15",
		"-vf", k.filters(), "-enc_time_base", "1:1000", "-force_key_frames", kfExpr, "-f", "null", "-"}
	var stderr kfOutput
	cmd := nowindow.Set(exec.CommandContext(ctx, ffmpeg, args...))
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", err
	}
	var waitErr error
	done := make(chan struct{})
	go func() { waitErr = cmd.Wait(); close(done) }()
	defer func() { cmd.Process.Kill(); <-done }()
	k.start()
	n := k.request()
	for {
		if _, ok := k.applied(n); ok {
			return stderr.String(), nil
		}
		if k.broken.Load() {
			why := "cannot send ffmpeg's zmq filter a command through " + k.addr
			if e := k.dialErr.Load(); e != nil {
				why += ": " + *e
			}
			return stderr.String(), errors.New(why)
		}
		select {
		case <-done:
			if waitErr != nil {
				return stderr.String(), errors.New(kfWhy(stderr.String(), waitErr.Error()))
			}
			return stderr.String(), errors.New("ffmpeg ended before its zmq filter took a command")
		case <-ctx.Done():
			return stderr.String(), fmt.Errorf("ffmpeg's zmq filter took no command through %s: %w", k.addr, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// kfOutput holds what the probe's ffmpeg writes while the probe reads it.
type kfOutput struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *kfOutput) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *kfOutput) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// kfWhy says why ffmpeg failed a probe, from what it wrote: the zmq
// filter's own line if there is one ("Could not bind ZMQ socket to address
// …: Invalid argument"), else its last lines. ffmpeg follows that line with
// three or four that say only that something failed ("Error initializing
// filters", "Nothing was written into output file…": all that 761's log
// had).
func kfWhy(stderr, fallback string) string {
	for _, l := range strings.Split(stderr, "\n") {
		if l = strings.TrimSpace(l); strings.Contains(l, "ZMQ") || strings.Contains(l, "No such filter") {
			return l
		}
	}
	return lastLines(stderr, 3, fallback)
}

// lastLines is the last n lines of ffmpeg's errors, joined.
func lastLines(s string, n int, fallback string) string {
	var out []string
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			out = append([]string{l}, out...)
		}
	}
	if len(out) == 0 {
		return fallback
	}
	return strings.Join(out, " | ")
}

// kfProbeDial is how long a probe's forcer tries to reach ffmpeg's socket.
const kfProbeDial = 5 * time.Second

func kfRefusedKey(ffmpeg, enc string) string { return ffmpeg + "\x00" + enc }
