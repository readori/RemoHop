package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/wire"
)

// Frame is one AV1 temporal unit, ready for a decoder (WebCodecs
// EncodedVideoChunk, ffmpeg, dav1d, ...).
type Frame struct {
	Seq uint32
	Key bool // starts with a sequence header and a key frame
	// PTS is the presentation time since the session started.
	PTS time.Duration
	// Capture is when the host captured the frame, on the host's clock
	// (zero if the capture device has no wall-clock timestamps). Use
	// Session.HostToLocal to compare it with local time.
	Capture time.Time
	// Sent is when the host sent the frame, on the host's clock.
	Sent time.Time
	// Received is when it arrived here, on the local clock.
	Received time.Time
	Data     []byte
}

// Event is one item from Session.Next: exactly one field is set.
type Event struct {
	// Hello announces new stream parameters (after an encoder restart);
	// the frames that follow use them, starting with a key frame.
	Hello *Hello
	Frame *Frame
	Stats *HostStats
	// Cursor is the host's pointer, for a session opened with
	// Options.Cursor while the latest Hello has Cursor set. Updates are
	// coalesced: a client that falls behind gets the latest state with
	// every shape it has not had yet.
	Cursor *CursorUpdate
}

// Session is an open remote-desktop stream.
type Session struct {
	s    peer.Stream
	opts Options

	wmu sync.Mutex // serialises control writes

	events chan Event
	done   chan struct{}

	// Real-time mode (realtime.go): rt receives the video datagrams and
	// order puts frames from both transports in sequence; both are nil
	// on a session that has no datagrams. dmu orders deliveries (it is
	// taken before mu): frames of one generation after its Hello.
	rt    *rtReceiver
	order *rtOrder
	dmu   sync.Mutex

	mu          sync.Mutex
	hello       Hello
	err         error
	offset      time.Duration // host clock minus local clock
	rtt         time.Duration
	rttSamples  []clockSample
	dropping    bool
	droppedHigh uint32 // highest sequence number dropped locally
	localDrops  uint64
	// lossDrop: dropping is for frames lost on the way, not for an
	// application behind; those are counted in rtStats, not localDrops.
	lossDrop bool
	// ackDrops: frames were dropped here (lost on the way, undecodable
	// after a loss, of a generation whose successor's Hello overtook them,
	// or more than the application took) and not acknowledged yet. The
	// application's acks cover them (Ack) while it has frames to consume;
	// once nothing waits for it the session acknowledges them itself
	// (ackGivenUp). The host counts them as on their way until then, and
	// when they were the last ones its window had room for, it sent
	// nothing more, the key frame the client waits for included: the
	// picture stood still until the host's measure of the path ran out,
	// ten seconds later.
	ackDrops    bool
	lastKeyReq  time.Time
	behindLater *time.Timer // a deferred "behind" (see onVideo)
	viewOnly    bool
	// hostNoInput: the latest Hello says the host takes no input (the
	// host's owner can withdraw it, and give it back, mid-session).
	hostNoInput bool
	nextID      uint32
	waiting     map[uint32]chan Reply

	// The pointer, coalesced for Next (see Event.Cursor): shapes not
	// delivered yet, the latest state, and whether there is news;
	// cursorReady wakes Next.
	cursorShapes []CursorShape
	cursorState  CursorState
	cursorNew    bool
	cursorReady  chan struct{}

	// Real-time mode: the transport the host uses now and since when,
	// whether the host's latest stats say it sends video, and what
	// arrived (rtReported: as of the last report to the host).
	transport   string
	transportAt time.Time
	hostSends   bool
	rtStats     RealtimeStats
	rtReported  RealtimeStats

	closeOnce sync.Once
}

type clockSample struct{ rtt, offset time.Duration }

// eventQueue is how many events may wait for the application before the
// session starts dropping video locally.
const eventQueue = 32

// Open starts a remote-desktop stream on conn and waits for the host's first
// Hello (so capture and encoder errors surface here).
func Open(ctx context.Context, conn *peer.Conn, opts Options) (*Session, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}
	// A session that can receive datagrams offers real-time mode (and
	// can switch to it later even if it asks for the stream now).
	var rt *rtReceiver
	opts.RealtimeID = 0
	if d, err := rtDemuxOf(conn); err == nil {
		id, in := d.register()
		rt = newRTReceiver(d, id, in)
		opts.RealtimeID = id
		if opts.Transport == "" {
			opts.Transport = TransportAuto
		}
	}
	s, err := conn.Open(ctx, ServiceName, opts)
	if err != nil {
		if rt != nil {
			rt.d.unregister(rt.id)
		}
		return nil, err
	}
	sess := &Session{s: s, opts: opts, events: make(chan Event, eventQueue), done: make(chan struct{}),
		viewOnly: opts.ViewOnly, waiting: map[uint32]chan Reply{}, cursorReady: make(chan struct{}, 1)}
	if rt != nil {
		rt.s = sess
		sess.rt, sess.order = rt, newRTOrder()
		go rt.run()
	}
	first := make(chan error, 1)
	go sess.readLoop(first)
	select {
	case err := <-first:
		if err != nil {
			s.Reset()
			return nil, err
		}
	case <-ctx.Done():
		s.Reset()
		return nil, ctx.Err()
	}
	go sess.pingLoop()
	return sess, nil
}

// Hello is the most recent stream description.
func (s *Session) Hello() Hello {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hello
}

// Next returns the next event. Video is dropped locally (up to the next key
// frame) rather than queued when the caller falls behind, so a slow caller
// sees gaps, never growing latency. Unless Options.ManualAck is set, each
// returned frame is acknowledged to the host.
func (s *Session) Next(ctx context.Context) (Event, error) {
	for {
		select {
		case ev := <-s.events:
			if ev.Frame != nil && !s.opts.ManualAck {
				s.Ack(ev.Frame.Seq)
			}
			return ev, nil
		case <-s.cursorReady:
			if u := s.takeCursor(); u != nil {
				return Event{Cursor: u}, nil
			}
		case <-ctx.Done():
			return Event{}, ctx.Err()
		case <-s.done:
			select {
			case ev := <-s.events:
				return ev, nil
			default:
			}
			return Event{}, s.Err()
		}
	}
}

// takeCursor returns what changed about the pointer since the last call,
// nil if nothing did.
func (s *Session) takeCursor() *CursorUpdate {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.cursorNew {
		return nil
	}
	u := &CursorUpdate{Shapes: s.cursorShapes, State: s.cursorState}
	s.cursorShapes, s.cursorNew = nil, false
	return u
}

// onCursor keeps a pointer update from the host for Next.
func (s *Session) onCursor(m cursorMsg) {
	s.mu.Lock()
	if m.Shape != nil {
		s.cursorShapes = append(s.cursorShapes, *m.Shape)
		if n := len(s.cursorShapes) - 2*CursorShapesKept; n > 0 {
			// A client that does not read: it keeps the newest.
			s.cursorShapes = append(s.cursorShapes[:0:0], s.cursorShapes[n:]...)
		}
	}
	s.cursorState, s.cursorNew = m.CursorState, true
	s.mu.Unlock()
	select {
	case s.cursorReady <- struct{}{}:
	default:
	}
}

// SetCursor asks the host to leave the pointer out of the video and send
// it as Event.Cursor (on), or to draw it into the video again (off), for a
// session opened with Options.Cursor. The host restarts its encoder for
// it; the next Hello says what it does. A host that cannot read its
// pointer keeps drawing it.
func (s *Session) SetCursor(on bool) error {
	if !s.opts.Cursor {
		return errors.New("desktop: the session was not opened with Options.Cursor")
	}
	return s.send(Control{Type: ctlCursor, On: on})
}

// Ack tells the host the frame seq (and everything before it) has been
// consumed. Only needed with Options.ManualAck.
func (s *Session) Ack(seq uint32) error {
	s.mu.Lock()
	// Once the queue has drained, frames dropped locally are behind the
	// consumer too: acknowledge them, or the host would keep waiting.
	if len(s.events) == 0 && s.droppedHigh-seq < 1<<31 {
		seq, s.ackDrops = s.droppedHigh, false
	}
	s.mu.Unlock()
	return s.send(Control{Type: ctlAck, Seq: seq})
}

// RequestKeyframe asks for a key frame soon (decoder error, joining late).
func (s *Session) RequestKeyframe() error { return s.send(Control{Type: ctlKeyframe}) }

// ErrNoTransport is SetTransport's answer for a host that predates
// real-time mode, or a session without datagrams.
var ErrNoTransport = errors.New("desktop: this session cannot switch the video's transport")

// SetTransport switches the video to another transport (TransportAuto,
// TransportRealtime or TransportStream; see realtime.go) and waits for the
// host to accept it. HostStats.Transport and Realtime().Transport follow.
func (s *Session) SetTransport(ctx context.Context, transport string) error {
	if !validTransport(transport) || transport == "" {
		return fmt.Errorf("desktop: unknown transport %q", transport)
	}
	if s.rt == nil || s.Hello().Transport == "" {
		return ErrNoTransport
	}
	if err := s.call(ctx, Control{Type: ctlTransport, Transport: transport}); err != nil {
		return err
	}
	if transport == TransportStream {
		s.mu.Lock()
		if s.transport != TransportStream {
			s.transport, s.transportAt = TransportStream, time.Now()
		}
		s.mu.Unlock()
	}
	return nil
}

// Realtime reports what arrived in real-time mode, and the transport the
// host uses now.
func (s *Session) Realtime() RealtimeStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rtStats
	r.Transport = s.transport
	return r
}

// ErrNoROI is SetRegion's answer for a host that does not take regions
// (Hello.ROI is false).
var ErrNoROI = errors.New("desktop: the host does not send regions of its screen")

// SetRegion asks the host to show only the region x, y, w, h of its screen,
// in host screen pixels, at up to full resolution; w 0 asks for the whole
// screen again (see "Regions" in protocol.go). It returns at once: the
// Hello whose Region says what the frames show comes before the first
// frame of the new region. A viewer that zooms calls it at most a few
// times a second.
func (s *Session) SetRegion(x, y, w, h float64) error {
	if !s.Hello().ROI {
		return ErrNoROI
	}
	if w <= 0 || h <= 0 {
		x, y, w, h = 0, 0, 0, 0
	}
	return s.send(Control{Type: ctlROI, X: x, Y: y, W: w, H: h})
}

// ReportBehind tells the host the consumer (a decoder that cannot keep up)
// is skipping to the next key frame, so it sends one and slows down.
func (s *Session) ReportBehind() error { return s.send(Control{Type: ctlBehind}) }

// Configure changes encoding parameters; zero fields keep their value, a
// negative Bitrate returns to automatic bitrate and a negative MaxHeight
// removes the height limit. The host restarts its encoder to apply it.
func (s *Session) Configure(c Config) error {
	return s.send(Control{Type: ctlConfig, FPS: c.FPS, Bitrate: c.Bitrate, MaxHeight: c.MaxHeight, Scale: c.Scale, Display: c.Display, TenBit: c.TenBit, Capture: c.Capture})
}

// ErrNoCodecFallback is DecodeFailed's answer for a host that cannot switch
// codecs (one that predates it).
var ErrNoCodecFallback = errors.New("desktop: the host cannot switch to another codec")

// DecodeFailed tells the host that the viewer cannot decode the stream
// whose codec string is codec (Hello.Codec). The host goes back to 8 bits
// if that stream was 10-bit, or else moves to the next codec the viewer
// decodes, and follows with a new Hello; an error means it has nothing
// else to offer and the stream goes on as it was.
func (s *Session) DecodeFailed(ctx context.Context, codec string) error {
	if !s.Hello().CodecFallback {
		return ErrNoCodecFallback
	}
	return s.call(ctx, Control{Type: ctlDecodeError, Codec: codec})
}

// SetDisplay switches the stream to another of the host's monitors (0: the
// host's default, DisplayAll: every monitor in one picture) and waits for the host to accept it; the new picture
// follows with a new Hello.
func (s *Session) SetDisplay(ctx context.Context, display int) error {
	return s.call(ctx, Control{Type: ctlConfig, Display: &display})
}

// TypeText types text on the host as if on its keyboard. Any Unicode text
// works, whatever the host's keyboard layout.
func (s *Session) TypeText(ctx context.Context, text string) error {
	wait, err := s.StartTypeText(text)
	if err != nil {
		return err
	}
	return wait(ctx)
}

// StartTypeText sends text for the host to type, as TypeText does, and
// returns once it is on its way: the host types it after the input sent
// before this call and before the input sent after it. wait waits for the
// host to have typed it, and must be called.
//
// A caller that forwards keys and text as they arrive (the web gateway)
// sends both from the one goroutine that reads them. With TypeText in a
// goroutine of its own, text could reach the host after the keys typed
// after it.
func (s *Session) StartTypeText(text string) (wait func(context.Context) error, err error) {
	if len(text) > maxTypeText {
		return nil, fmt.Errorf("desktop: text to type is limited to %d bytes", maxTypeText)
	}
	if s.ViewOnly() {
		return nil, ErrViewOnly
	}
	return s.start(Control{Type: ctlType, Text: text})
}

// Lock locks the host's screen.
func (s *Session) Lock(ctx context.Context) error {
	return s.hostControl(ctx, Control{Type: ctlLock})
}

// BlockInput disables (or re-enables) the host's physical keyboard and
// mouse while the session controls it. Hosts that cannot do it return an
// error saying so; see Hello.Unsupported.
func (s *Session) BlockInput(ctx context.Context, on bool) error {
	return s.hostControl(ctx, Control{Type: ctlBlockInput, On: on})
}

// Blackout hides (or shows again) the host's physical screen. Hosts that
// cannot do it return an error saying so; see Hello.Unsupported.
func (s *Session) Blackout(ctx context.Context, on bool) error {
	return s.hostControl(ctx, Control{Type: ctlBlackout, On: on})
}

// Privacy switches privacy mode on or off: the host's physical screen is
// covered (the stream still shows the desktop) and its local keyboard and
// mouse are blocked where the host can. Only a host whose Hello sets
// Privacy offers it; others return an error saying why. Switching it off
// is allowed even in view-only mode, and the host switches it off by
// itself when the session ends.
func (s *Session) Privacy(ctx context.Context, on bool) error {
	h := s.Hello()
	if !on {
		if !h.Privacy && !h.PrivacyOn {
			// An older host never had it on, and a host that no
			// longer offers it has already taken the cover down.
			return nil
		}
		return s.call(ctx, Control{Type: ctlPrivacy})
	}
	if !h.Privacy {
		if why := h.Unsupported[ControlPrivacy]; why != "" {
			return errors.New("desktop: privacy mode: " + why)
		}
		return errors.New("desktop: the host does not offer privacy mode")
	}
	return s.hostControl(ctx, Control{Type: ctlPrivacy, On: true})
}

// Annotate draws on the host's screen (see Annotation): a piece of a
// stroke, or clearing or undoing what this session drew. The pieces of a
// stroke go in order without waiting; its last piece (Final), clear and
// undo wait for the host's answer, which says whether the stroke was
// taken. Only to a host whose Hello sets Annotate.
func (s *Session) Annotate(ctx context.Context, a Annotation) error {
	if s.ViewOnly() {
		return ErrViewOnly
	}
	if h := s.Hello(); !h.Annotate {
		if why := h.Unsupported[ControlAnnotate]; why != "" {
			return errors.New("desktop: drawing on the screen: " + why)
		}
		return errors.New("desktop: the host does not offer drawing on its screen")
	}
	if err := a.check(); err != nil {
		return fmt.Errorf("desktop: %w", err)
	}
	c := Control{Type: ctlAnnotate, Ann: &a}
	if a.Op == AnnotStroke && !a.Final {
		return s.send(c)
	}
	return s.call(ctx, c)
}

func (s *Session) hostControl(ctx context.Context, c Control) error {
	if s.ViewOnly() {
		return ErrViewOnly
	}
	return s.call(ctx, c)
}

// call sends a control and waits for the host's Reply.
func (s *Session) call(ctx context.Context, c Control) error {
	wait, err := s.start(c)
	if err != nil {
		return err
	}
	return wait(ctx)
}

// start sends a control. The function it returns waits for the host's
// Reply; it must be called, once.
func (s *Session) start(c Control) (func(context.Context) error, error) {
	ch := make(chan Reply, 1)
	s.mu.Lock()
	s.nextID++
	if s.nextID == 0 {
		s.nextID = 1
	}
	c.ID = s.nextID
	s.waiting[c.ID] = ch
	s.mu.Unlock()
	forget := func() {
		s.mu.Lock()
		delete(s.waiting, c.ID)
		s.mu.Unlock()
	}
	if err := s.send(c); err != nil {
		forget()
		return nil, err
	}
	return func(ctx context.Context) error {
		defer forget()
		select {
		case r := <-ch:
			if r.Error != "" {
				return fmt.Errorf("desktop: host: %s", sanitize(r.Error, 600))
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return s.Err()
		}
	}, nil
}

// SetViewOnly switches input off or back on at run time. It cannot switch
// input on for a session that was opened view-only or while the host
// takes no input: see Hello.Input.
func (s *Session) SetViewOnly(on bool) {
	s.mu.Lock()
	s.viewOnly = on || s.opts.ViewOnly
	s.mu.Unlock()
	if on {
		s.send(Control{Type: InputReleaseAll})
	}
}

// ViewOnly reports whether the session currently refuses to send input:
// it was asked to, or the host said (in its latest Hello) that it takes no
// input, for instance because its owner switched keyboard and mouse off.
func (s *Session) ViewOnly() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewOnly || s.hostNoInput
}

// ErrViewOnly is returned by SendInput on a session without input.
var ErrViewOnly = errors.New("desktop: input is disabled on this session")

// ErrNoRelative is returned by SendInput for relative input (InputMoveBy,
// InputEvent.Rel) to a host that does not take it (Hello.Relative).
var ErrNoRelative = errors.New("desktop: the host does not take relative mouse input")

// SendInput injects a pointer or keyboard event on the host.
func (s *Session) SendInput(ev InputEvent) error {
	if s.ViewOnly() {
		return ErrViewOnly
	}
	if !isInput(ev.Kind) {
		return fmt.Errorf("desktop: unknown input kind %q", ev.Kind)
	}
	if ev.Kind == InputMoveBy || ev.Rel {
		s.mu.Lock()
		rel := s.hello.Relative
		s.mu.Unlock()
		if !rel {
			return ErrNoRelative
		}
	}
	return s.send(ev.control())
}

// HostToLocal converts a host-clock time to the local clock using the
// session's running clock-offset estimate.
func (s *Session) HostToLocal(t time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return t.Add(-s.offset)
}

// RTT is the best recent round-trip time to the host.
func (s *Session) RTT() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rtt
}

// LocalDrops is how many frames were dropped because the caller fell
// behind.
func (s *Session) LocalDrops() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.localDrops
}

// Done is closed when the stream ends.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err is why the stream ended (nil while it runs).
func (s *Session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close ends the stream; the host stops capturing.
func (s *Session) Close() error {
	s.finish(errors.New("desktop: session closed"))
	return s.s.Close()
}

func (s *Session) finish(err error) {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.err = err
		s.mu.Unlock()
		close(s.done)
	})
}

func (s *Session) send(c Control) error {
	select {
	case <-s.done:
		return s.Err()
	default:
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return wire.WriteJSON(s.s, c)
}

func (s *Session) pingLoop() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for i := 0; ; i++ {
		if s.send(Control{Type: ctlPing, T: time.Now().UnixMicro()}) != nil {
			return
		}
		wait := 200 * time.Millisecond // a few quick samples first
		if i >= 3 {
			wait = 2 * time.Second
		}
		select {
		case <-s.done:
			return
		case <-time.After(wait):
		}
	}
}

func (s *Session) onPong(p pong) {
	now := time.Now()
	t0 := time.UnixMicro(p.T)
	rtt := now.Sub(t0)
	if rtt < 0 || rtt > time.Minute {
		return
	}
	off := time.UnixMicro(p.Host).Sub(t0.Add(rtt / 2))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rttSamples = append(s.rttSamples, clockSample{rtt, off})
	if len(s.rttSamples) > 8 {
		s.rttSamples = s.rttSamples[1:]
	}
	// The sample with the smallest RTT has the least queueing asymmetry.
	best := s.rttSamples[0]
	for _, c := range s.rttSamples[1:] {
		if c.rtt < best.rtt {
			best = c
		}
	}
	s.rtt, s.offset = best.rtt, best.offset
}

var codecRE = regexp.MustCompile(`^(av01\.[0-2]\.[0-3][0-9][MH]\.(08|10|12)|avc1\.[0-9a-f]{6}|hvc1\.[ABC]?[0-9]{1,2}\.[0-9A-F]{1,8}\.[LH][0-9]{1,3}(\.[0-9A-F]{1,2}){0,6})$`)

// maxCodecConfig bounds a codec configuration record (an avcC with its
// parameter sets, or an av1C with a sequence header, is far smaller).
const maxCodecConfig = 4 << 10

// validateHello checks a host-supplied Hello; the client does not trust the
// host either.
func validateHello(h *Hello) error {
	if h.Width <= 0 || h.Height <= 0 || h.Width > 16384 || h.Height > 16384 {
		return fmt.Errorf("desktop: host sent bad dimensions %dx%d", h.Width, h.Height)
	}
	if !codecRE.MatchString(h.Codec) {
		return fmt.Errorf("desktop: host sent bad codec %q", h.Codec)
	}
	if len(h.CodecConfig) > maxCodecConfig || ((h.IsH264() || h.IsHEVC()) && len(h.CodecConfig) == 0) {
		return errors.New("desktop: host sent a bad codec configuration")
	}
	if len(h.Displays) > maxDisplay || h.Display < DisplayAll || h.Display > maxDisplay {
		return errors.New("desktop: host sent a bad display list")
	}
	if !validTransport(h.Transport) || h.Transport == TransportAuto {
		h.Transport = ""
	}
	if h.CaptureMode != CaptureAuto && h.CaptureMode != CaptureCompatible {
		h.CaptureMode = ""
	}
	h.Encoder = sanitize(h.Encoder, 64)
	h.InputError = sanitize(h.InputError, 300)
	h.Warning = sanitize(h.Warning, 600)
	h.Unsupported = sanitizeReasons(h.Unsupported)
	h.PrivacyEnded = sanitize(h.PrivacyEnded, 40)
	if h.Cursor && (h.ScreenWidth <= 0 || h.ScreenHeight <= 0 || h.ScreenWidth > 1<<16 || h.ScreenHeight > 1<<16) {
		return errors.New("desktop: host sent a pointer without the screen size")
	}
	if r := h.Region; r != nil && (r.W <= 0 || r.H <= 0 || r.X < 0 || r.Y < 0 || h.ScreenWidth <= 0 || h.ScreenHeight <= 0 ||
		r.X+r.W > h.ScreenWidth || r.Y+r.H > h.ScreenHeight) {
		return errors.New("desktop: host sent a region outside its screen")
	}
	return nil
}

// validateCursor checks a host-supplied pointer update.
func validateCursor(m *cursorMsg) error {
	const far = 1 << 20
	if m.X < -far || m.X > far || m.Y < -far || m.Y > far {
		return errors.New("desktop: host sent a pointer position out of range")
	}
	sh := m.Shape
	if sh == nil {
		return nil
	}
	if sh.ID == 0 || sh.ID != m.ID {
		return errors.New("desktop: host sent a pointer shape with a bad ID")
	}
	if sh.Width <= 0 || sh.Height <= 0 || sh.Width > maxCursorSide || sh.Height > maxCursorSide ||
		sh.HotX < 0 || sh.HotY < 0 || sh.HotX >= sh.Width || sh.HotY >= sh.Height || len(sh.PNG) > maxCursorPNG {
		return fmt.Errorf("desktop: host sent a bad pointer shape (%dx%d)", sh.Width, sh.Height)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(sh.PNG))
	if err != nil || cfg.Width != sh.Width || cfg.Height != sh.Height {
		return errors.New("desktop: host sent a pointer image that does not match its shape")
	}
	return nil
}

// sanitizeReasons keeps the known control names of a host-supplied
// Unsupported map, with printable reasons.
func sanitizeReasons(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, k := range []string{ControlType, ControlLock, ControlBlockInput, ControlBlackout, ControlPrivacy, ControlCtrlAltDel, ControlAllMonitors, ControlAnnotate} {
		if v, ok := m[k]; ok {
			if v = sanitize(v, 300); v == "" {
				v = "not supported"
			}
			out[k] = v
		}
	}
	return out
}

func sanitize(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
	if len(s) > n {
		s = s[:n]
	}
	return strings.ToValidUTF8(s, "")
}

func (s *Session) readLoop(first chan<- error) {
	gotHello := false
	fail := func(err error) {
		if !gotHello {
			first <- err
		}
		s.finish(err)
	}
	for {
		typ, payload, err := wire.ReadFrame(s.s, nil)
		if err != nil {
			select {
			case <-s.done:
				return
			default:
			}
			fail(fmt.Errorf("desktop: stream ended: %w", err))
			return
		}
		switch typ {
		case frameError:
			var m errorMsg
			json.Unmarshal(payload, &m)
			fail(fmt.Errorf("desktop: host: %s", sanitize(m.Error, 2000)))
			return
		case frameHello:
			var h Hello
			if err := json.Unmarshal(payload, &h); err != nil {
				fail(fmt.Errorf("desktop: bad hello: %w", err))
				return
			}
			if err := validateHello(&h); err != nil {
				fail(err)
				return
			}
			s.dmu.Lock()
			s.mu.Lock()
			s.hello = h
			s.hostNoInput = !h.Input
			if h.Transport != s.transport {
				s.transport, s.transportAt = h.Transport, time.Now()
			}
			s.mu.Unlock()
			if gotHello {
				// Hellos must not be lost; make room by discarding queued
				// video, which the new stream parameters supersede anyway.
				s.pushHello(&h)
			}
			s.dmu.Unlock()
			if s.rt != nil {
				s.rt.wake() // frames that waited for this Hello
			}
			if !gotHello {
				gotHello = true
				first <- nil
				continue
			}
		case frameVideo:
			if !gotHello {
				continue
			}
			hdr, err := parseFrameHeader(payload)
			if err != nil {
				fail(err)
				return
			}
			if s.order == nil {
				s.onVideo(hdr, payload[frameHeaderLen:])
				s.ackGivenUp()
				continue
			}
			// In order with the frames that come as datagrams.
			s.dmu.Lock()
			s.offerFrame(rtReady{hdr: hdr, data: payload[frameHeaderLen:], gen: -1}, time.Now())
			s.dmu.Unlock()
			s.rt.wake()
		case frameStats:
			var st HostStats
			if json.Unmarshal(payload, &st) == nil {
				if !gotHello && s.opts.Waiting != nil {
					// The host cannot start yet and says why: Open is
					// still waiting.
					st.Paused = sanitize(st.Paused, 500)
					s.opts.Waiting(st)
				}
				s.mu.Lock()
				s.hostSends = st.FPS >= 1 || st.InFlight > 0
				if (st.Transport == TransportRealtime || st.Transport == TransportStream) && st.Transport != s.transport {
					s.transport, s.transportAt = st.Transport, time.Now()
				}
				s.mu.Unlock()
				select {
				case s.events <- Event{Stats: &st}:
				default:
				}
			}
		case frameReply:
			var r Reply
			if json.Unmarshal(payload, &r) == nil {
				s.mu.Lock()
				ch := s.waiting[r.ID]
				s.mu.Unlock()
				if ch != nil {
					select {
					case ch <- r:
					default:
					}
				}
			}
		case framePong:
			var p pong
			if json.Unmarshal(payload, &p) == nil {
				s.onPong(p)
			}
		case frameCursor:
			// Only for a client that asked (an older one never gets
			// these); a bad update is dropped, not fatal.
			var m cursorMsg
			if s.opts.Cursor && json.Unmarshal(payload, &m) == nil && validateCursor(&m) == nil {
				s.onCursor(m)
			}
		}
	}
}

func (s *Session) pushHello(h *Hello) {
	for {
		select {
		case s.events <- Event{Hello: h}:
			return
		default:
		}
		select {
		case ev := <-s.events:
			if ev.Frame != nil {
				s.noteDrop(ev.Frame.Seq, false)
			}
		default:
		}
	}
}

// noteDrop notes that frame seq was dropped (lost on the way, with net),
// so the frames after it are dropped up to the next key frame.
func (s *Session) noteDrop(seq uint32, net bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dropping {
		s.lossDrop = false
	}
	s.dropping = true
	if net {
		s.lossDrop = true
	} else if !s.lossDrop {
		s.localDrops++
	}
	if seq-s.droppedHigh < 1<<31 {
		s.droppedHigh = seq
	}
	s.ackDrops = true
}

// oldClient and oldHost are for tests that stand in for a client or a host
// that predates the acks of frames the client gave up (Session.ackDrops;
// rtHost.rtGivenUp and rtSuperseded). They are atomic: a session's
// goroutines may still read them while a test puts them back.
var oldClient, oldHost atomic.Bool

// givenUp returns the newest frame the session dropped, if the session has
// to acknowledge it itself now (see ackDrops): nothing waits for the
// application.
func (s *Session) givenUp() (seq uint32, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ackDrops || len(s.events) > 0 || oldClient.Load() {
		return 0, false
	}
	s.ackDrops = false
	return s.droppedHigh, true
}

// ackGivenUp acknowledges the frames the session dropped, once nothing
// waits for the application. It does not wait for the host.
func (s *Session) ackGivenUp() {
	if seq, ok := s.givenUp(); ok {
		go s.send(Control{Type: ctlAck, Seq: seq, Dropped: true})
	}
}

func (s *Session) onVideo(h frameHeader, data []byte) {
	f := &Frame{
		Seq: h.seq, Key: h.key, PTS: time.Duration(h.pts) * time.Microsecond,
		Sent: time.UnixMicro(h.sent), Received: time.Now(), Data: data,
	}
	if h.capture != 0 {
		f.Capture = time.UnixMicro(h.capture)
	}
	s.mu.Lock()
	dropping := s.dropping
	s.mu.Unlock()
	if dropping && !f.Key {
		s.noteDrop(f.Seq, false)
		return
	}
	select {
	case s.events <- Event{Frame: f}:
		if f.Key {
			s.mu.Lock()
			s.dropping, s.lossDrop = false, false
			s.mu.Unlock()
		}
	default:
		s.noteDrop(f.Seq, false)
		s.behind()
	}
}

// behind tells the host the application is behind, at most once a second.
// A report due sooner is sent when the second is up, if the session is
// still dropping then: dropping it left the stream frozen until the host's
// scheduled key frame when the application fell behind twice in a row.
func (s *Session) behind() {
	s.mu.Lock()
	defer s.mu.Unlock()
	wait := time.Second - time.Since(s.lastKeyReq)
	if wait <= 0 {
		s.lastKeyReq = time.Now()
		go s.ReportBehind()
		return
	}
	if s.behindLater != nil {
		return
	}
	s.behindLater = time.AfterFunc(wait, func() {
		s.mu.Lock()
		s.behindLater = nil
		still := s.dropping
		if still {
			s.lastKeyReq = time.Now()
		}
		s.mu.Unlock()
		if still {
			s.ReportBehind()
		}
	})
}

// Probe asks the host what a desktop session would offer (screen size,
// monitors, codecs, whether input is allowed) without starting one. A host
// that cannot capture or encode answers with an error that says why.
func Probe(ctx context.Context, conn *peer.Conn) (HostInfo, error) {
	s, err := conn.Open(ctx, ServiceName, Options{Probe: true})
	if err != nil {
		return HostInfo{}, err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, s.Reset)
	defer stop()
	typ, payload, err := wire.ReadFrame(s, nil)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return HostInfo{}, fmt.Errorf("desktop: probe: %w", err)
	}
	switch typ {
	case frameError:
		var m errorMsg
		json.Unmarshal(payload, &m)
		return HostInfo{}, fmt.Errorf("desktop: host: %s", sanitize(m.Error, 2000))
	case frameInfo:
		var info HostInfo
		if err := json.Unmarshal(payload, &info); err != nil {
			return HostInfo{}, fmt.Errorf("desktop: bad host info: %w", err)
		}
		if len(info.Displays) > maxDisplay {
			info.Displays = info.Displays[:maxDisplay]
		}
		enc := map[string]string{}
		for _, c := range []string{codecAV1, codecHEVC, codecH264} {
			if v := sanitize(info.Encoders[c], 64); v != "" {
				enc[c] = v
			}
		}
		info.Encoders = enc
		info.OS = sanitize(info.OS, 32)
		info.InputError = sanitize(info.InputError, 300)
		info.Warning = sanitize(info.Warning, 600)
		info.Unsupported = sanitizeReasons(info.Unsupported)
		return info, nil
	}
	return HostInfo{}, fmt.Errorf("desktop: unexpected answer %q to a probe", typ)
}
