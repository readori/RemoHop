package desktop

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Wire protocol of the "desktop" service.
//
// The client opens one stream with an Options request. From then on:
//
//	host -> client: wire frames
//	  'H' JSON Hello       before the first video frame and again whenever
//	                       the encoder restarts with different parameters,
//	                       or the host's owner switches input off or on
//	                       (Hello.Input; the encoder is restarted for it),
//	                       and before the key frame of each change of
//	                       region (Hello.Region)
//	  'V' video            frameHeaderLen-byte header + one frame: an AV1
//	                       temporal unit, or an H.264 or HEVC access unit
//	                       as length-prefixed NAL units (as in MP4)
//	  'S' JSON HostStats   about once a second
//	  'P' JSON pong        answer to a ping, for clock-offset estimation
//	  'R' JSON Reply       outcome of a control that carried an id
//	  'C' JSON cursorMsg   the pointer's position, visibility and shape,
//	                       only after a Hello with Cursor set (see below)
//	  'E' JSON {"error"}   fatal error; the host closes the stream after it
//	client -> host: wire JSON messages (Control)
//	  ack, keyframe, behind, config, ping, cursor, decode_error, roi,
//	  input events, and the host controls type, lock, block_input,
//	  blackout, privacy (only to a host whose Hello sets Privacy) and
//	  annotate (only to a host whose Hello sets Annotate)
//
// A request with Probe set is answered with one 'I' frame (JSON HostInfo)
// and nothing is captured.
//
// Flow control is by acknowledgement: the client acks each video frame once
// it has consumed it (decoded, for the browser viewer), and the host never
// lets more than a bounded number of frames be unacknowledged. When that
// window is full the host drops delta frames, waits for the backlog to drain
// and then restarts from a key frame, so latency stays bounded on any link
// and with any slow consumer instead of queueing without limit.
//
// The pointer. By default the host draws the mouse pointer into the video,
// so it moves only as fast as frames come back. A client that draws the
// pointer itself (the browser viewer, with a CSS cursor that moves at the
// local mouse's own rate) asks with Options.Cursor. A host that can read
// its pointer then leaves it out of the video, says so with Hello.Cursor,
// and sends 'C' frames: the pointer's shape when it changes (an image sent
// once per session and later named by its ID) and its position and
// visibility when they change. A host that cannot (an older host, the
// Windows service's console capture, a pointer it fails to read) keeps
// drawing it and never sets Hello.Cursor; a client that did not ask gets
// the pointer in the video as before. The "cursor" control turns it off
// and on again mid-session (the viewer's recordings need the pointer in
// the picture).
//
// Relative mouse. A host that sets Hello.Relative takes "move_by" input
// events (the movement of a pointer locked by the client, for games and
// 3D views) and buttons with Rel set, which act where the pointer is
// instead of moving it first. Like every input event they need the
// session to have input; an older host ignores them, so a client sends
// them only to a host that says it takes them.
//
// Codecs. The host encodes AV1, HEVC or H.264 and picks among the codecs
// the client says it decodes. Options.Decode, the original list, names
// only "av1" and "h264": a host that predates HEVC refuses any other name
// as unknown. A client that decodes HEVC lists every codec in
// Options.Codecs as well, which such a host ignores, and keeps HEVC out of
// Decode. A host that knows Codecs uses it instead of Decode; a client
// that sends neither gets AV1 or H.264, never HEVC, as before.
//
// 10-bit. A client that decodes some codecs at 10 bits per sample lists
// them in Options.Codecs10 and asks for it with Options.TenBit (or later
// with a config control). The host encodes 10-bit only where the encoder
// it uses can and the client decodes that codec at 10 bits; the choice of
// encoder stays the same. Hello.TenBitAvailable says whether the session
// could switch to 10-bit, Hello.BitDepth what the stream is. The colours
// stay SDR BT.709: 10 bits only make gradients smoother.
//
// Decoder failure. A host that sets Hello.CodecFallback takes a
// "decode_error" control naming the codec string the client failed to
// decode: if that stream was 10-bit the host goes back to 8 bits,
// otherwise it leaves that codec out for the rest of the session and
// restarts with the next codec the client decodes. The control is
// answered with a Reply; an error means there is nothing else to try and
// the stream goes on as it was. A client never sends it to an older host.
//
// Real-time mode. The video frames can travel as QUIC datagrams instead,
// with forward error correction, while everything else stays on the
// stream; see realtime.go. A client offers it with Options.RealtimeID and
// Options.Transport, the host's Hello.Transport says whether it took it,
// and the "transport" and "rt_report" controls go only to a host that set
// Hello.Transport.
//
// Regions. A viewer zoomed into a picture the host scaled down (a "Max
// 1080p" stream of a 4K screen, say) shows fewer screen pixels than the
// host captures. A host that sets Hello.ROI takes the "roi" control:
// Control.X, Y, W and H name the part of the screen the viewer wants, in
// host screen pixels (W 0: the whole screen again). The host crops the
// screen to that part before scaling it to the stream's size, so the part
// arrives with up to as many screen pixels as the stream has pixels. The
// stream's size does not change: the host grows the region to the stream's
// aspect ratio and to at least the stream's size, and keeps it inside the
// screen. Before the key frame that starts each change it sends a Hello
// whose Region says which part the frames from then on show (no Region:
// the whole screen). Input stays in fractions of the whole screen. A
// viewer sends "roi" only to a host that sets ROI, at most a few times a
// second; the host applies at most two changes a second, the newest
// request replacing one that waits. An older viewer never asks and always
// gets the whole screen. See roi.go.

// ServiceName is the peer service the host registers.
const ServiceName = "desktop"

const (
	frameHello = 'H'
	frameVideo = 'V'
	frameStats = 'S'
	framePong  = 'P'
	frameReply = 'R'
	frameInfo  = 'I'
	// frameCursor carries a cursorMsg (see "The pointer" above).
	frameCursor = 'C'
	frameError  = 'E'
)

// Video frame header layout (big-endian):
//
//	[0]      flags (bit 0: key frame)
//	[1:5]    sequence number, per session, starting at 1
//	[5:13]   pts in microseconds (monotonic within one encoder generation)
//	[13:21]  capture time, Unix microseconds on the host clock (0: unknown)
//	[21:29]  host send time, Unix microseconds on the host clock
const frameHeaderLen = 29

const flagKey = 1

type frameHeader struct {
	key     bool
	seq     uint32
	pts     int64
	capture int64
	sent    int64
}

func (h frameHeader) put(b []byte) {
	if h.key {
		b[0] = flagKey
	} else {
		b[0] = 0
	}
	binary.BigEndian.PutUint32(b[1:5], h.seq)
	binary.BigEndian.PutUint64(b[5:13], uint64(h.pts))
	binary.BigEndian.PutUint64(b[13:21], uint64(h.capture))
	binary.BigEndian.PutUint64(b[21:29], uint64(h.sent))
}

func parseFrameHeader(b []byte) (frameHeader, error) {
	if len(b) < frameHeaderLen {
		return frameHeader{}, errors.New("desktop: short video frame")
	}
	return frameHeader{
		key:     b[0]&flagKey != 0,
		seq:     binary.BigEndian.Uint32(b[1:5]),
		pts:     int64(binary.BigEndian.Uint64(b[5:13])),
		capture: int64(binary.BigEndian.Uint64(b[13:21])),
		sent:    int64(binary.BigEndian.Uint64(b[21:29])),
	}, nil
}

// Options is the client's request: what to capture and how to encode it.
// Zero values mean "host default".
type Options struct {
	// FPS is the requested frame rate (default 60, max 240). A software
	// encoder that cannot keep up makes the host lower it.
	FPS int `json:"fps,omitempty"`
	// Bitrate in bits per second; 0 picks one from resolution and frame
	// rate and lets the host adapt it to the link.
	Bitrate int64 `json:"bitrate,omitempty"`
	// MaxHeight downscales (keeping the aspect ratio) so the video is at
	// most this many pixels high. 0 keeps the native size.
	MaxHeight int `json:"max_height,omitempty"`
	// Scale downscales by a factor in (0, 1]. 0 means 1.
	Scale float64 `json:"scale,omitempty"`
	// Display selects a monitor: DisplayAll (-1) is every monitor in one
	// picture (the virtual desktop), 0 the host's default (X11: the entire
	// root window, which is every monitor; Windows/macOS: the primary
	// display), N >= 1 the Nth monitor of HostInfo.Displays.
	Display int `json:"display,omitempty"`
	// ViewOnly asks the host not to accept input on this session.
	ViewOnly bool `json:"view_only,omitempty"`
	// Encoder forces a specific ffmpeg encoder (e.g. "libsvtav1") instead
	// of the host's automatic choice.
	Encoder string `json:"encoder,omitempty"`

	// Codec restricts the video codec to "av1", "hevc" or "h264"; empty
	// lets the host choose (AV1 with a GPU AV1 encoder, else HEVC with a
	// GPU HEVC encoder, else H.264; software AV1 or HEVC only for a viewer
	// that decodes nothing else). A host that predates HEVC refuses "hevc".
	Codec string `json:"codec,omitempty"`
	// Decode lists the codecs the viewer can decode, of "av1" and "h264"
	// only (see "Codecs" above); empty means both. The host never picks a
	// codec outside it.
	Decode []string `json:"decode,omitempty"`
	// Codecs lists every codec the viewer can decode, "hevc" included. A
	// host that knows it uses it instead of Decode. SetDecodable fills
	// both.
	Codecs []string `json:"codecs,omitempty"`
	// Codecs10 lists the codecs the viewer decodes at 10 bits per sample
	// (HEVC Main 10, AV1 Main at 10 bits). With TenBit and no list, any.
	Codecs10 []string `json:"codecs_10bit,omitempty"`
	// TenBit asks for 10-bit video where the encoder and the viewer allow
	// it (see "10-bit" above); off by default.
	TenBit bool `json:"ten_bit,omitempty"`
	// Probe asks only for the host's HostInfo; see Probe.
	Probe bool `json:"probe,omitempty"`
	// Cursor says the client draws the mouse pointer itself: the host may
	// then leave it out of the video and send its shape and position
	// instead (Hello.Cursor says whether it does).
	Cursor bool `json:"cursor,omitempty"`
	// Transport is how the client wants the video sent: TransportAuto
	// (the default: as datagrams where the path carries them),
	// TransportRealtime (as datagrams wherever the session has them) or
	// TransportStream (on the stream). See realtime.go.
	Transport string `json:"transport,omitempty"`
	// Capture is how the client wants the screen captured: "" or
	// CaptureAuto for the host's choice, CaptureCompatible for its most
	// compatible capture (slower, but where the host's faster one shows
	// a wrong picture or none). Only a host whose Hello sets CaptureMode
	// has a choice; the others ignore it.
	Capture string `json:"capture,omitempty"`
	// RealtimeID, when not zero, says the client receives video
	// datagrams on this session and names its stream in them. Open sets
	// it; it is not for applications to choose.
	RealtimeID uint32 `json:"rt_id,omitempty"`

	// ManualAck makes the client application acknowledge frames itself
	// with Session.Ack (the browser viewer acks after decoding). By default
	// Session.Next acknowledges each frame it returns. Not sent to the host.
	ManualAck bool `json:"-"`

	// Waiting, if not nil, is called (from the session's reader) with each
	// report the host sends before its first Hello: while it cannot start
	// its screen yet, it says why in Paused, and WaitingOwner when someone
	// at the host must still allow it. Open may wait a long time then;
	// this lets an application say what it waits for. Not sent to the
	// host; it must not block.
	Waiting func(HostStats) `json:"-"`
}

// Options.Capture and Hello.CaptureMode values.
const (
	CaptureAuto       = "auto"
	CaptureCompatible = "compatible"
)

const (
	defaultFPS = 60
	maxFPS     = 240
	// MinBitrate and MaxBitrate bound a fixed bitrate (Options.Bitrate),
	// in bits per second.
	MinBitrate = 200_000
	MaxBitrate = 400_000_000
	maxDisplay = 64
	// DisplayAll selects every monitor at once; see Options.Display.
	DisplayAll = -1
)

// normalize validates untrusted options and fills in defaults.
func (o *Options) normalize() error {
	switch {
	case o.FPS == 0:
		o.FPS = defaultFPS
	case o.FPS < 1 || o.FPS > maxFPS:
		return fmt.Errorf("fps %d out of range 1..%d", o.FPS, maxFPS)
	}
	if o.Bitrate != 0 && (o.Bitrate < MinBitrate || o.Bitrate > MaxBitrate) {
		return fmt.Errorf("bitrate %d out of range %d..%d", o.Bitrate, MinBitrate, MaxBitrate)
	}
	if o.MaxHeight != 0 && (o.MaxHeight < 64 || o.MaxHeight > 8640) {
		return fmt.Errorf("max height %d out of range 64..8640", o.MaxHeight)
	}
	if o.Scale == 0 {
		o.Scale = 1
	}
	if math.IsNaN(o.Scale) || o.Scale < 0.05 || o.Scale > 1 {
		return fmt.Errorf("scale %v out of range 0.05..1", o.Scale)
	}
	if o.Display < DisplayAll || o.Display > maxDisplay {
		return fmt.Errorf("display %d out of range %d..%d", o.Display, DisplayAll, maxDisplay)
	}
	if o.Encoder != "" && !knownEncoder(o.Encoder) {
		return fmt.Errorf("unknown encoder %q", o.Encoder)
	}
	if !validTransport(o.Transport) {
		return fmt.Errorf("unknown transport %q (want auto, realtime or stream)", o.Transport)
	}
	switch o.Capture {
	case CaptureAuto:
		o.Capture = ""
	case "", CaptureCompatible:
	default:
		return fmt.Errorf("unknown capture %q (want auto or compatible)", o.Capture)
	}
	if !validCodec(o.Codec) && o.Codec != "" {
		return fmt.Errorf("unknown codec %q (want av1, hevc or h264)", o.Codec)
	}
	for _, list := range [][]string{o.Decode, o.Codecs, o.Codecs10} {
		if len(list) > 8 {
			return errors.New("too many decodable codecs")
		}
		for _, c := range list {
			if !validCodec(c) {
				return fmt.Errorf("unknown codec %q (want av1, hevc or h264)", c)
			}
		}
	}
	return nil
}

func validCodec(c string) bool { return c == codecAV1 || c == codecH264 || c == codecHEVC }

// SetDecodable records what the viewer decodes: codecs (any of "av1",
// "hevc", "h264") and, of those, the ones it decodes at 10 bits. It fills
// Codecs, and Decode for hosts that predate HEVC (see "Codecs" above).
// Unknown names and repeats are left out.
func (o *Options) SetDecodable(codecs, codecs10 []string) {
	o.Codecs, o.Decode, o.Codecs10 = nil, nil, nil
	for _, c := range codecs {
		if validCodec(c) && !slices.Contains(o.Codecs, c) {
			o.Codecs = append(o.Codecs, c)
			if c != codecHEVC {
				o.Decode = append(o.Decode, c)
			}
		}
	}
	for _, c := range codecs10 {
		if slices.Contains(o.Codecs, c) && !slices.Contains(o.Codecs10, c) {
			o.Codecs10 = append(o.Codecs10, c)
		}
	}
}

// decodable is the list of codecs the viewer decodes, nil if it did not
// say (AV1 and H.264 then; see encRequest.allows).
func (o Options) decodable() []string {
	if len(o.Codecs) > 0 {
		return slices.Clone(o.Codecs)
	}
	return slices.Clone(o.Decode)
}

// decodes10 reports whether the viewer decodes codec at 10 bits.
func (o Options) decodes10(codec string) bool {
	if len(o.Codecs10) == 0 {
		return o.TenBit
	}
	return slices.Contains(o.Codecs10, codec)
}

// DisplayInfo is one monitor of the host, in screen pixels.
type DisplayInfo struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Names of the host controls, as used in Hello.Unsupported.
const (
	ControlType       = "type"         // type text
	ControlLock       = "lock"         // lock the screen
	ControlBlockInput = "block_input"  // disable the physical keyboard and mouse
	ControlBlackout   = "blackout"     // hide the physical screen
	ControlCtrlAltDel = "ctrl_alt_del" // the secure attention sequence
	// ControlPrivacy is privacy mode: a cover on the physical screen that
	// the capture does not see, with local input blocked where the host
	// can (docs/design/privacy-mode.md).
	ControlPrivacy = "privacy"
	// ControlAllMonitors is the all-monitors view (DisplayAll).
	ControlAllMonitors = "all_monitors"
	// ControlAnnotate is drawing on the host's screen (annotate.go).
	ControlAnnotate = "annotate"
	// ControlTalk is talking to the host: the viewer's microphone on the
	// host's speakers (the "desktop.talk" service, talk.go).
	ControlTalk = "talk"
)

// HostInfo is the answer to a probe: what a session on this host would
// offer, without starting one.
type HostInfo struct {
	OS string `json:"os"`
	// ScreenWidth/ScreenHeight are the whole screen in pixels (0 if the
	// host does not know); Displays are its monitors, when known.
	ScreenWidth  int           `json:"screen_width,omitempty"`
	ScreenHeight int           `json:"screen_height,omitempty"`
	Displays     []DisplayInfo `json:"displays,omitempty"`
	// Encoders maps each codec the host can encode ("av1", "hevc",
	// "h264") to the encoder it would use.
	Encoders map[string]string `json:"encoders"`
	// Input reports whether a session could send input; InputError says
	// why not.
	Input      bool   `json:"input"`
	InputError string `json:"input_error,omitempty"`
	// Unsupported maps the controls this host cannot offer to the reason.
	Unsupported map[string]string `json:"unsupported,omitempty"`
	Warning     string            `json:"warning,omitempty"`
}

// Hello describes the video stream that follows.
type Hello struct {
	Width   int   `json:"width"`
	Height  int   `json:"height"`
	FPS     int   `json:"fps"`
	Bitrate int64 `json:"bitrate"`
	// Codec is the WebCodecs codec string: av01.P.LLT.DD for AV1,
	// avc1.PPCCLL for H.264, hvc1.P.C.TLL.CC for HEVC.
	Codec string `json:"codec"`
	// CodecConfig is the codec's MP4 configuration record: av1C for AV1,
	// avcC for H.264, hvcC for HEVC (for the last two also the WebCodecs
	// "description" that makes a decoder take length-prefixed NAL units).
	CodecConfig []byte `json:"codec_config,omitempty"`
	// BitDepth is 10 for a 10-bit stream; 0 means 8.
	BitDepth int `json:"bit_depth,omitempty"`
	// TenBitAvailable says the session can switch to 10-bit (or is
	// 10-bit): the encoder can and the client decodes the codec at 10
	// bits. A config control with TenBit switches.
	TenBitAvailable bool `json:"ten_bit_available,omitempty"`
	// CodecFallback says the host takes the "decode_error" control (see
	// "Decoder failure" above). Older hosts do not set it.
	CodecFallback bool   `json:"codec_fallback,omitempty"`
	Encoder       string `json:"encoder"`
	// Hardware is true for GPU encoders.
	Hardware bool `json:"hardware"`
	// ScreenWidth/ScreenHeight are the captured area in host pixels, when
	// the host knows them.
	ScreenWidth  int `json:"screen_width,omitempty"`
	ScreenHeight int `json:"screen_height,omitempty"`
	// Input reports whether the host accepts input on this session;
	// InputError says why not. It can change during the session: when
	// the host's owner switches keyboard and mouse off, the host releases
	// whatever the client holds, ignores input from then on and sends a
	// new Hello with Input false; switched back on, another Hello brings
	// input back.
	Input      bool   `json:"input"`
	InputError string `json:"input_error,omitempty"`
	// Warning is a non-fatal problem worth showing (e.g. capturing an
	// XWayland display).
	Warning string `json:"warning,omitempty"`
	// Display is the monitor requested (see Options.Display) and Displays
	// the host's monitors, when it knows them. AllDisplays is true when the
	// picture covers every monitor, however that was requested.
	Display     int           `json:"display"`
	Displays    []DisplayInfo `json:"displays,omitempty"`
	AllDisplays bool          `json:"all_displays,omitempty"`
	// Unsupported maps the host controls (Control* names) that this host
	// cannot offer to the reason why.
	Unsupported map[string]string `json:"unsupported,omitempty"`
	// Generation counts encoder (re)starts.
	Generation int `json:"generation"`
	// Cursor is true when the video of this generation leaves the mouse
	// pointer out and the host sends it in 'C' frames instead, for a
	// client that asked with Options.Cursor. ScreenWidth and ScreenHeight
	// are then set: cursor positions and images are in those pixels.
	Cursor bool `json:"cursor,omitempty"`
	// Relative is true when the host takes relative pointer movement
	// (InputMoveBy) and buttons that act where the pointer is (Rel).
	Relative bool `json:"relative,omitempty"`
	// Transport is how the video is sent now: TransportRealtime (as
	// datagrams) or TransportStream. A host that sets it takes the
	// "transport" and "rt_report" controls; an older host leaves it empty
	// and streams.
	Transport string `json:"transport,omitempty"`
	// ROI says the host takes the "roi" control (see "Regions" above).
	// Older hosts never set it.
	ROI bool `json:"roi,omitempty"`
	// CaptureMode, set by a host with more than one way to capture the
	// screen (the Windows unattended-access service with
	// Desktop Duplication), is the capture the client chose: CaptureAuto
	// or CaptureCompatible. Such a host takes Config.Capture; older hosts
	// and hosts without a choice leave it empty.
	CaptureMode string `json:"capture_mode,omitempty"`
	// Privacy says the host takes the "privacy" control on this session
	// (privacy mode; it is false whenever Unsupported names it). Older
	// hosts never set it. PrivacyOn says the cover is up for this session;
	// a host that drops it on its own (the owner switched input off) says
	// so in the Hello that follows.
	Privacy   bool `json:"privacy,omitempty"`
	PrivacyOn bool `json:"privacy_on,omitempty"`
	// PrivacyEnded, in the first Hello after the host ended this
	// session's privacy mode on its own, says why: PrivacyEndedLocked,
	// PrivacyEndedSecure or PrivacyEndedQuiet (others may come; show a
	// general message for those).
	PrivacyEnded string `json:"privacy_ended,omitempty"`
	// Annotate says the host takes the "annotate" control on this
	// session: the viewer can draw on the host's screen (annotate.go). It
	// is false whenever Unsupported names it; older hosts never set it.
	Annotate bool `json:"annotate,omitempty"`
	// Talk says the host serves "desktop.talk" (talk.go) and, as far as
	// it knows without starting a player, can play what this session
	// says; it is false whenever Unsupported names it. Older hosts never
	// set it.
	Talk bool `json:"talk,omitempty"`
	// Region, when set, is the part of the screen the frames after this
	// Hello show, in host screen pixels: that part scaled to Width x
	// Height. nil means the whole screen.
	Region *Region `json:"region,omitempty"`
}

// Region is a rectangle of the host's screen, in pixels from the captured
// area's top-left.
type Region struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// whole reports whether r stands for the whole screen (no region).
func (r Region) whole() bool { return r.W <= 0 || r.H <= 0 }

// IsH264 reports whether the stream is H.264.
func (h Hello) IsH264() bool { return codecFamily(h.Codec) == codecH264 }

// IsHEVC reports whether the stream is HEVC.
func (h Hello) IsHEVC() bool { return codecFamily(h.Codec) == codecHEVC }

// codecBitDepth is the bit depth a WebCodecs codec string announces: the
// last field of an AV1 one, 10 for the Main 10 profile of HEVC, else 8.
func codecBitDepth(codec string) int {
	switch codecFamily(codec) {
	case codecAV1:
		if f := strings.Split(codec, "."); len(f) >= 4 {
			if d, err := strconv.Atoi(f[3]); err == nil {
				return d
			}
		}
	case codecHEVC:
		if f := strings.Split(codec, "."); len(f) >= 2 && strings.TrimLeft(f[1], "ABC") == "2" {
			return 10
		}
	}
	return 8
}

// codecFamily is the codec ("av1", "hevc", "h264") of a WebCodecs codec
// string, or "".
func codecFamily(codec string) string {
	if len(codec) < 5 || codec[4] != '.' {
		return ""
	}
	switch codec[:4] {
	case "av01":
		return codecAV1
	case "avc1":
		return codecH264
	case "hvc1", "hev1":
		return codecHEVC
	}
	return ""
}

// Reply is the host's answer to a control sent with an id.
type Reply struct {
	ID    uint32 `json:"id"`
	Type  string `json:"type"`
	Error string `json:"error,omitempty"`
}

// HostStats is the host's periodic report.
type HostStats struct {
	FPS        float64 `json:"fps"`         // frames sent per second
	Bitrate    int64   `json:"bitrate"`     // current encoder target, bits/s
	SendRate   int64   `json:"send_rate"`   // bits/s actually sent
	Dropped    uint64  `json:"dropped"`     // frames dropped so far
	InFlight   int     `json:"in_flight"`   // unacknowledged frames
	PipelineMS float64 `json:"pipeline_ms"` // capture -> encoded, when known
	Restarts   int     `json:"restarts"`    // encoder restarts so far
	// RestartWhy is why the running encoder was started (the session's
	// start, a lower frame rate on congestion, a probe back up, ...), in
	// English; older hosts leave it out.
	RestartWhy string `json:"restart_why,omitempty"`
	// CaptureMS and EncodeMS split PipelineMS where the frame goes into
	// the encoder: capture, colour conversion and scaling up to there,
	// and the encoder from there (zero when the host cannot tell; older
	// hosts never set them).
	CaptureMS float64 `json:"capture_ms,omitempty"`
	EncodeMS  float64 `json:"encode_ms,omitempty"`
	// ForcedKeys counts the key frames the running encoder was asked for
	// (served without a restart, see keyforce.go).
	ForcedKeys int `json:"forced_keys,omitempty"`
	// AckMS is the smoothed time from sending a frame to its ack (round
	// trip plus the viewer's decode), WindowMS how much video may be
	// unacknowledged (see flow.go).
	AckMS float64 `json:"ack_ms,omitempty"`
	// Paused says why the host cannot capture its screen right now (the
	// session goes on and the picture resumes when it can; "" otherwise).
	// On Windows: the secure desktop of a UAC prompt, the lock screen or
	// Ctrl+Alt+Del, which only the unattended service can capture.
	Paused string `json:"paused,omitempty"`
	// PrivacyEnded, once, says the host ended this session's privacy
	// mode on its own and why (as Hello.PrivacyEnded, which a host that
	// sends it here leaves out of the next Hello). It comes in a stats
	// frame sent at once, not with the next Hello: a Hello waits for the
	// next key frame, which a capture restarting on Windows' secure
	// desktop can hold up for seconds.
	PrivacyEnded string `json:"privacy_ended,omitempty"`
	// WaitingOwner is set with Paused when the screen waits for someone
	// at the host to allow it (a phone whose owner has not yet accepted
	// the system's screen recording prompt). Older clients ignore it.
	WaitingOwner bool    `json:"waiting_owner,omitempty"`
	WindowMS     float64 `json:"window_ms,omitempty"`
	// Transport is the video's transport now (TransportRealtime or
	// TransportStream; "" from an older host). In real-time mode LossPct
	// is the share of shards the client reports lost (smoothed) and
	// FECPct the parity the host adds to the data, both in percent.
	Transport string  `json:"transport,omitempty"`
	LossPct   float64 `json:"loss_pct,omitempty"`
	FECPct    float64 `json:"fec_pct,omitempty"`
	// Capture names how the screen is captured ("ddagrab", "gdigrab",
	// "console-session helper (GDI)"); FramesTotal is the frames sent
	// in the session so far; RestartCounts counts the encoder restarts by
	// cause (RestartWhy without its numbers). Older hosts leave them out.
	Capture       string         `json:"capture,omitempty"`
	FramesTotal   uint64         `json:"frames_total,omitempty"`
	RestartCounts map[string]int `json:"restart_counts,omitempty"`
	// The frame rate in place (rate.go): RateInPlace says the running
	// encoder takes frame rates by command (its filter chain is one where
	// that is known to work), PassesFPS is the frame rate it is held to
	// below the one it was started for (0: it codes every frame),
	// RateChanges how often the frame rate was changed without a restart
	// so far, and RateWhy why it last was. Older hosts leave them out.
	RateInPlace bool   `json:"rate_in_place,omitempty"`
	PassesFPS   int    `json:"passes_fps,omitempty"`
	RateChanges int    `json:"rate_changes,omitempty"`
	RateWhy     string `json:"rate_why,omitempty"`
	// From a capture that times itself (the unattended service's
	// console-session helper), over its last second or so: captures a
	// second (CapFPS) and how many of them changed (CapChangedFPS), the
	// average capture (GrabMS), the time a frame takes from the capture
	// to ffmpeg's input (PipeMS: the pipe from the helper, then the write
	// into ffmpeg), and frames not fed to ffmpeg because a newer one came
	// first (CapDropped).
	CapFPS        float64 `json:"cap_fps,omitempty"`
	CapChangedFPS float64 `json:"cap_changed_fps,omitempty"`
	GrabMS        float64 `json:"grab_ms,omitempty"`
	PipeMS        float64 `json:"pipe_ms,omitempty"`
	CapDropped    int     `json:"cap_dropped,omitempty"`
}

type pong struct {
	T    int64 `json:"t"`    // client time echoed back
	Host int64 `json:"host"` // host Unix microseconds when answering
}

type errorMsg struct {
	Error string `json:"error"`
}

// Control is one client -> host message. Type selects which fields matter.
type Control struct {
	Type string `json:"type"`

	// ID, when not zero, makes the host answer with a Reply.
	ID uint32 `json:"id,omitempty"`

	Seq uint32 `json:"seq,omitempty"` // ack
	T   int64  `json:"t,omitempty"`   // ping: client clock, echoed
	// Dropped, on an ack: the frame was not consumed but given up (lost on
	// the way, or dropped for want of a key frame after one was), so the
	// time the ack took says nothing about the path. Older hosts ignore it.
	Dropped bool `json:"dropped,omitempty"`

	// config
	FPS       int     `json:"fps,omitempty"`
	Bitrate   int64   `json:"bitrate,omitempty"`
	MaxHeight int     `json:"max_height,omitempty"`
	Scale     float64 `json:"scale,omitempty"`
	Display   *int    `json:"display,omitempty"`
	TenBit    *bool   `json:"ten_bit,omitempty"`
	Capture   string  `json:"capture,omitempty"`

	// decode_error: the codec string of the stream the client failed to
	// decode.
	Codec string `json:"codec,omitempty"`

	// transport: the transport wanted (Options.Transport); rt_report:
	// what arrived.
	Transport string    `json:"transport,omitempty"`
	RT        *rtReport `json:"rt,omitempty"`

	// roi: the region wanted, in host screen pixels (X, Y and these); W
	// 0 asks for the whole screen.
	W float64 `json:"w,omitempty"`
	H float64 `json:"h,omitempty"`

	// host controls
	Text string      `json:"text,omitempty"` // type
	On   bool        `json:"on,omitempty"`   // block_input, blackout, privacy
	Ann  *Annotation `json:"ann,omitempty"`  // annotate

	// input; see InputEvent
	X      float64 `json:"x,omitempty"`
	Y      float64 `json:"y,omitempty"`
	Button int     `json:"button,omitempty"`
	Down   bool    `json:"down,omitempty"`
	DX     float64 `json:"dx,omitempty"`
	DY     float64 `json:"dy,omitempty"`
	Code   string  `json:"code,omitempty"`
	Rel    bool    `json:"rel,omitempty"`
}

// Control types.
const (
	ctlAck      = "ack"
	ctlKeyframe = "keyframe"
	ctlConfig   = "config"
	ctlPing     = "ping"
	// ctlBehind: the consumer fell behind and is skipping to the next key
	// frame. The host treats it like congestion.
	ctlBehind = "behind"
	// ctlCursor: On asks the host to leave the pointer out of the video
	// and send it in 'C' frames (as Options.Cursor does at the start),
	// off to draw it into the video again. The host restarts its encoder
	// to apply it; the next Hello says what it does.
	ctlCursor = "cursor"
	// ctlDecodeError: the client cannot decode the stream whose codec
	// string is Codec; only to a host whose Hello sets CodecFallback.
	ctlDecodeError = "decode_error"
	// ctlTransport: switch the video to Transport; ctlRTReport: the
	// client's report of the shards that arrived. Only to a host whose
	// Hello sets Transport (see realtime.go).
	ctlTransport = "transport"
	ctlRTReport  = "rt_report"
	// ctlROI: show the region X, Y, W, H of the screen (see "Regions"
	// above); only to a host whose Hello sets ROI.
	ctlROI = "roi"
	// Host controls; each is answered with a Reply.
	ctlType       = ControlType
	ctlLock       = ControlLock
	ctlBlockInput = ControlBlockInput
	ctlBlackout   = ControlBlackout
	ctlPrivacy    = ControlPrivacy
	ctlAnnotate   = ControlAnnotate
)

// maxTypeText bounds the text of one "type" control, in bytes.
const maxTypeText = 16 << 10

// Annotation is one "annotate" control: a piece of a stroke drawn on the
// host's screen, or clearing or undoing the session's own strokes (see
// annotate.go).
type Annotation struct {
	// Op is AnnotStroke, AnnotClear or AnnotUndo.
	Op string `json:"op"`
	// ID names the stroke (not zero): the client picks it, unique within
	// its session, and every piece of one stroke carries it.
	ID uint32 `json:"id,omitempty"`
	// Tool is AnnotPen, AnnotArrow or AnnotHighlight, Color is "#rrggbb"
	// and Width the line's width in host screen pixels (brought into
	// 1..annotMaxWidth). The stroke's first piece sets them.
	Tool  string  `json:"tool,omitempty"`
	Color string  `json:"color,omitempty"`
	Width float64 `json:"width,omitempty"`
	// Pts are the points this piece adds, as fractions (0..1) of the
	// whole captured area from its top-left, like InputEvent's X and Y;
	// at most AnnotMaxChunk of them.
	Pts [][2]float64 `json:"pts,omitempty"`
	// Final says the stroke is complete: nothing more is added to it.
	Final bool `json:"final,omitempty"`
}

// Annotation ops and tools.
const (
	AnnotStroke = "stroke"
	AnnotClear  = "clear"
	AnnotUndo   = "undo"

	AnnotPen       = "pen"
	AnnotArrow     = "arrow"
	AnnotHighlight = "highlight"
)

// AnnotMaxChunk bounds the points of one piece of a stroke.
const AnnotMaxChunk = 256

// annotMaxWidth bounds a stroke's width, in host screen pixels.
const annotMaxWidth = 64

// check validates an annotation from the network and brings its width
// into range.
func (a *Annotation) check() error {
	switch a.Op {
	case AnnotStroke:
	case AnnotClear, AnnotUndo:
		if len(a.Pts) > 0 {
			return fmt.Errorf("annotate: %s carries no points", a.Op)
		}
		return nil
	default:
		return fmt.Errorf("annotate: unknown op %q (want stroke, clear or undo)", a.Op)
	}
	if a.ID == 0 {
		return errors.New("annotate: a stroke needs an id")
	}
	switch a.Tool {
	case AnnotPen, AnnotArrow, AnnotHighlight:
	default:
		return fmt.Errorf("annotate: unknown tool %q (want pen, arrow or highlight)", a.Tool)
	}
	if _, err := parseAnnotColor(a.Color); err != nil {
		return err
	}
	if math.IsNaN(a.Width) || math.IsInf(a.Width, 0) {
		return errors.New("annotate: the width is not a number")
	}
	a.Width = min(max(a.Width, 1), annotMaxWidth)
	if len(a.Pts) > AnnotMaxChunk {
		return fmt.Errorf("annotate: %d points in one piece (at most %d)", len(a.Pts), AnnotMaxChunk)
	}
	if len(a.Pts) == 0 && !a.Final {
		return errors.New("annotate: a piece of a stroke without points")
	}
	for _, p := range a.Pts {
		// NaN fails both comparisons.
		if !(p[0] >= 0 && p[0] <= 1 && p[1] >= 0 && p[1] <= 1) {
			return errors.New("annotate: a point outside the screen (want fractions 0..1)")
		}
	}
	return nil
}

// parseAnnotColor reads "#rrggbb", nothing else.
func parseAnnotColor(s string) (color.RGBA, error) {
	bad := fmt.Errorf("annotate: colour %q is not #rrggbb", s)
	if len(s) != 7 || s[0] != '#' {
		return color.RGBA{}, bad
	}
	var v [3]uint8
	for i := range v {
		hi, ok1 := hexDigit(s[1+2*i])
		lo, ok2 := hexDigit(s[2+2*i])
		if !ok1 || !ok2 {
			return color.RGBA{}, bad
		}
		v[i] = hi<<4 | lo
	}
	return color.RGBA{v[0], v[1], v[2], 255}, nil
}

func hexDigit(c byte) (uint8, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// Input event kinds (InputEvent.Kind and Control.Type).
const (
	InputMove       = "move"        // X, Y
	InputButton     = "button"      // Button, Down (and X, Y)
	InputWheel      = "wheel"       // DX, DY in notches (positive: right/down)
	InputKey        = "key"         // Code, Down
	InputReleaseAll = "release_all" // release every key/button held
	// InputMoveBy moves the pointer by DX, DY host pixels from where it
	// is, like a mouse (a pointer locked by the client). Only for a host
	// whose Hello sets Relative.
	InputMoveBy = "move_by"
)

// maxMoveBy bounds one relative move, in pixels on each axis.
const maxMoveBy = 4096

// InputEvent is one pointer or keyboard event.
type InputEvent struct {
	Kind string
	// X, Y are the pointer position as fractions of the video frame, 0..1
	// from the top-left, so they stay valid whatever the scaling.
	X, Y float64
	// Button follows DOM MouseEvent.button: 0 left, 1 middle, 2 right,
	// 3 back, 4 forward.
	Button int
	Down   bool
	// DX, DY are wheel notches (positive scrolls right/down), or for
	// InputMoveBy the movement in host pixels (positive: right/down).
	DX, DY float64
	// Code is a DOM KeyboardEvent.code value such as "KeyA" or "ShiftLeft".
	Code string
	// Rel makes a button act where the pointer is, without moving it to
	// X, Y first (a pointer locked by the client). Only for a host whose
	// Hello sets Relative.
	Rel bool
}

func (e InputEvent) control() Control {
	return Control{Type: e.Kind, X: e.X, Y: e.Y, Button: e.Button, Down: e.Down, DX: e.DX, DY: e.DY, Code: e.Code, Rel: e.Rel}
}

func (c Control) input() InputEvent {
	return InputEvent{Kind: c.Type, X: c.X, Y: c.Y, Button: c.Button, Down: c.Down, DX: c.DX, DY: c.DY, Code: c.Code, Rel: c.Rel}
}

func isInput(t string) bool {
	switch t {
	case InputMove, InputButton, InputWheel, InputKey, InputReleaseAll, InputMoveBy:
		return true
	}
	return false
}

// Config changes encoding parameters mid-session; zero fields keep the
// current value. The host restarts the encoder to apply it.
type Config struct {
	FPS       int
	Bitrate   int64
	MaxHeight int
	Scale     float64
	// Display switches to another monitor (see Options.Display; DisplayAll
	// shows every monitor); nil keeps the current one.
	Display *int
	// TenBit switches 10-bit video on or off (see Hello.TenBitAvailable);
	// nil keeps it as it is.
	TenBit *bool
	// Capture switches the capture (see Options.Capture; CaptureAuto for
	// the host's choice) on a host whose Hello sets CaptureMode; ""
	// keeps it.
	Capture string
}
