package desktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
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
// one per encoder. An ffmpeg without the zmq filter (it needs a build with
// libzmq) or whose libzmq cannot bind there (keyForceWorks), or forceKeyEnv
// set to 0 on the host, keeps the restarts.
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
	// dir holds the socket ("" for an abstract one or TCP), sock is the
	// name this process dials (on network: "unix", or "tcp" for a
	// loopback port) and addr the address the zmq filter binds.
	dir, sock, addr string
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
	// dialWait, if set, replaces keyForceDial for the first connection
	// (a probe's), and quiet keeps a probe's failures out of the log.
	dialWait time.Duration
	quiet    bool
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
	return &keyForcer{dir: dir, sock: sock, addr: "ipc://" + sock, network: "unix", want: make(chan struct{}, 1), stop: make(chan struct{})}, nil
}

// newTCPKeyForcer prepares a forcer whose zmq filter binds a free port on
// the loopback address: the fallback where no Unix socket works (on a
// Windows PC whose %LocalAppData% is encrypted, with %ProgramData%\RemoHop
// made by the service and closed to the user, and an abstract name that
// cannot be connected to: the test PC 761). Any local process could send
// the filters a command through it (a key frame, the region); nothing
// comes back out of it, and it is not reachable from the network.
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
// an earlier run left behind (Windows may refuse to delete a socket file
// at close; see close) that are older than kfStale.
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
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > kfStale {
			removeKFDir(filepath.Join(root, e.Name()))
		}
	}
}

// kfStale is how old a socket directory is before sweepKFDirs takes it:
// older than any encoder still running from this or another session.
const kfStale = 48 * time.Hour

var kfSwept sync.Map

// removeKFDir removes a forcer's directory, its socket file first (by
// name: RemoveAll left the socket's reparse point on Windows) and once
// more a moment later if Windows still holds it.
func removeKFDir(dir string) error {
	var err error
	for i := 0; i < 3; i++ {
		os.Remove(filepath.Join(dir, "s"))
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return err
}

// newAbstractKeyForcer prepares a forcer whose socket has an abstract
// name, a random one, rather than a path: the last resort on Windows,
// where libzmq cannot bind a Unix socket in some directories ("Invalid
// argument" under an encrypted %LocalAppData%, the temporary directory
// included). Windows lets libzmq bind an abstract name but, on the test
// PC, refused to connect to it ("An invalid argument was supplied"),
// which is why the probe connects (kfProbe).
func newAbstractKeyForcer() (*keyForcer, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	name := "@remohop-kf-" + hex.EncodeToString(b[:])
	return &keyForcer{sock: name, addr: "ipc://" + name, network: "unix", want: make(chan struct{}, 1), stop: make(chan struct{})}, nil
}

// kfMaker prepares a forcer with one kind of socket.
type kfMaker func() (*keyForcer, error)

// kfMakers are the kinds of socket a forcer may use, in the order the
// probe tries them (kfProbeAny): the temporary directory; on Windows a
// directory under %ProgramData% (not encrypted where %LocalAppData% is);
// a loopback TCP port; on Windows last an abstract name. The indexes are
// kfKindNames'.
func kfMakers() []kfMaker {
	m := []kfMaker{newKeyForcer}
	if runtime.GOOS == "windows" {
		pd := os.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		base := filepath.Join(pd, "RemoHop", "kf")
		m = append(m, func() (*keyForcer, error) { return newKeyForcerIn(base) })
	}
	m = append(m, newTCPKeyForcer)
	if runtime.GOOS == "windows" {
		m = append(m, newAbstractKeyForcer)
	}
	return m
}

// kfKindNames names kfMakers' kinds, for the log and the tests.
func kfKindNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"temporary directory", "ProgramData", "loopback TCP", "abstract name"}
	}
	return []string{"temporary directory", "loopback TCP"}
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

// filters is the head of the encoder's filter chain.
func (k *keyForcer) filters() string {
	return "zmq=b=" + filterEscape(k.addr) + ",settb=1/1000," + kfFilterName + "=expr=" + kfPTS(false)
}

// start connects to the encoder in the background and then sends a command
// for every request.
func (k *keyForcer) start() { go k.run() }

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
		if k.dir != "" {
			if err := removeKFDir(k.dir); err != nil {
				slog.Debug("desktop: cannot remove the key frame socket's directory", "dir", k.dir, "err", err)
			}
		}
	})
}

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
		k.connected.Store(true)
		for err == nil {
			if !pending {
				select {
				case <-k.stop:
					return
				case <-k.want:
				}
			}
			if wait := time.Until(last.Add(keyForceGap)); wait > 0 && !pending {
				select {
				case <-k.stop:
					return
				case <-time.After(wait):
				}
			}
			odd, pending, last = !odd, true, time.Now()
			// Every request made so far is covered: those made later
			// left a signal in want.
			seq := k.asked.Load()
			// A region to change to goes in the same batch, before the
			// key frame's command.
			var msgs []string
			rr := k.roiWant.Load()
			if rr != nil && rr.seq > k.roiSent {
				msgs = roiCommands(rr.r)
			} else {
				rr = nil
			}
			msgs = append(msgs, kfFilterName+" expr "+kfPTS(odd))
			// The filter answers as it takes the next frame, which is
			// then coded as a key frame.
			var replies []string
			replies, err = z.batch(msgs, 5*time.Second)
			for i, reply := range replies {
				if err == nil && !strings.HasPrefix(reply, "0 ") && reply != "0" {
					err = fmt.Errorf("filter replied %q to %q", reply, msgs[i])
					tries = maxKFReconnects // not a connection that went away
				}
			}
			if err == nil {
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
		slog.Info("desktop: ffmpeg cannot force key frames on demand; restarting the encoder for them instead", "err", err)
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
	for i, m := range kfMakers() {
		e := kfProbe(ctx, ffmpeg, m)
		if e == nil {
			if i > 0 {
				slog.Info("desktop: key frames on demand through another socket", "kind", i, "socket", names[min(i, len(names)-1)], "failed", strings.Join(fails, "; "))
			}
			return i, nil
		}
		fails = append(fails, names[min(i, len(names)-1)]+": "+e.Error())
		// No zmq filter at all: no other socket will do.
		if strings.Contains(e.Error(), "No such filter") || ctx.Err() != nil {
			break
		}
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
// filter: binding the socket is not enough (an abstract one on Windows).
func kfProbe(ctx context.Context, ffmpeg string, forcer kfMaker) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	k, err := forcer()
	if err != nil {
		return err
	}
	defer k.close()
	k.dialWait, k.quiet = kfProbeDial, true
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "color=c=gray:s=64x64:r=10", "-t", "15",
		"-vf", k.filters(), "-enc_time_base", "1:1000", "-force_key_frames", kfExpr, "-f", "null", "-"}
	var stderr bytes.Buffer
	cmd := nowindow.Set(exec.CommandContext(ctx, ffmpeg, args...))
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	var waitErr error
	done := make(chan struct{})
	go func() { waitErr = cmd.Wait(); close(done) }()
	defer func() { cmd.Process.Kill(); <-done }()
	k.start()
	n := k.request()
	for {
		if _, ok := k.applied(n); ok {
			return nil
		}
		if k.broken.Load() {
			return fmt.Errorf("cannot send ffmpeg's zmq filter a command through %s", k.addr)
		}
		select {
		case <-done:
			if waitErr != nil {
				return errors.New(lastLines(stderr.String(), 3, waitErr.Error()))
			}
			return errors.New("ffmpeg ended before its zmq filter took a command")
		case <-ctx.Done():
			return fmt.Errorf("ffmpeg's zmq filter took no command through %s: %w", k.addr, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// lastLines is the last n lines of ffmpeg's errors, joined: the last one
// alone ("Nothing was written into output file…") hid why (761).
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
