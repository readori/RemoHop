package mobile

// Host mode: the phone itself can be viewed, and with its owner's consent
// controlled, from any RemoHop client (the desktop app, the browser
// console, the CLI, another phone).
//
// It runs an in-process host daemon (internal/hostd) with the policy of the
// desktop app's "This computer" and of quick support:
//
//   - every login waits for the owner's answer on the phone (AskAll), and
//     is refused when nobody answers in HostAskTimeout;
//   - only the generated temporary password logs in (TempPasswordOnly), and
//     no pairing token is issued (NoPairing), so a controller cannot come
//     back later on its own;
//   - an allowed login sees the screen (and basic system information);
//     controlling it is a separate tick in the approval (DecideHostRequest).
//     Nothing else a desktop host offers (shell, files, port forwarding, ...)
//     is served at all: the phone's host serves its own short list of
//     services (phoneServices).
//
// The host shares this device's identity with the controller side (one
// device, one key, one ID) and registers with the rendezvous server the
// app is configured with; without one it is reachable by address on the
// local network (HostStateJSON lists the addresses).
//
// Screen and input are native: the app hands the core a ScreenSource
// (Android: MediaProjection into a hardware H.264 MediaCodec encoder)
// that pushes its output back with PushScreenFrame, and an InputInjector
// (Android: an accessibility service the owner enables). Both are
// platform-neutral, so iOS can feed the same interface (view-only, with
// ReplayKit). The core speaks the desktop wire protocol to the viewers
// (internal/svc/desktop's Screen), so every client works unchanged.
//
// The app learns what happens from a HostListener: HostChanged with the
// whole state (HostStateJSON's document) whenever it changes, and
// HostRequest when a request starts waiting, for the approval dialog.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/signal"
	"github.com/readori/RemoHop/internal/svc/desktop"
	"github.com/readori/RemoHop/internal/svc/hint"
	"github.com/readori/RemoHop/internal/svc/sysinfo"
	"github.com/readori/RemoHop/internal/wire"
)

// HostAskTimeout is how long a connection request waits for the owner.
const HostAskTimeout = 60 * time.Second

// HostAnswerHold is how long a request still waits, at least, once its
// owner has started to allow it (HoldHostRequest): long enough for the
// system's own screen recording prompt that follows Allow on Android.
const HostAnswerHold = 30 * time.Second

// Phases of host mode (HostStateJSON "phase").
const (
	hostOff      = "off"       // not running
	hostStarting = "starting"  // running, not registered with the server yet
	hostReady    = "ready"     // reachable by ID (online says whether registered right now)
	hostNoServer = "no_server" // running without a rendezvous server: by address only
	hostError    = "error"     // could not start, or stopped by itself
)

// HostListener receives host-mode events. The app implements it; its
// methods are called from the core's goroutines and must return quickly.
type HostListener interface {
	// HostChanged reports the whole state, as HostStateJSON returns it,
	// whenever something in it changed (at most a few times a second; once
	// a second while a request waits, for its countdown).
	HostChanged(state string)
	// HostRequest reports a request that has just started waiting for the
	// owner: one entry of the state's "requests".
	HostRequest(request string)
}

// ScreenSource is the native screen capture and encoder. See
// internal/svc/desktop.ScreenSource, which it is.
type ScreenSource interface {
	// StartScreen starts capturing and encoding (or applies new limits):
	// long edge at most maxSize pixels, at most fps frames per second,
	// bitrate bits per second. The output comes back via PushScreenFrame.
	// An error says why the screen cannot be captured right now.
	StartScreen(maxSize, fps int, bitrate int64) error
	// StopScreen stops capturing (nobody watches).
	StopScreen()
	// RequestKeyframe asks for an IDR frame soon.
	RequestKeyframe()
	// SetBitrate changes the target bitrate of the running encoder.
	SetBitrate(bitrate int64)
}

// InputInjector delivers a controller's input on the device (Android: the
// accessibility service). Coordinates are fractions of the shared picture,
// 0..1 from its top-left corner, whatever its size or rotation: mapping
// them onto the display is the injector's job.
type InputInjector interface {
	// Unavailable says why input cannot be delivered now ("" when it can),
	// e.g. that the accessibility service is off.
	Unavailable() string
	// Move moves the pointer (a finger already down drags).
	Move(x, y float64) error
	// Button presses or releases a mouse button (DOM numbering: 0 left,
	// 1 middle, 2 right, 3 back, 4 forward) at x, y.
	Button(button int, down bool, x, y float64) error
	// Wheel scrolls by dx, dy notches (positive: right, down) where the
	// pointer is.
	Wheel(dx, dy float64) error
	// Key presses or releases a key named by its DOM KeyboardEvent.code.
	Key(code string, down bool) error
	// TypeText enters text into the focused field.
	TypeText(text string) error
	// ReleaseAll lets go of everything held.
	ReleaseAll()
}

var (
	hostMu       sync.Mutex
	hostRun      *hostState
	hostListener HostListener
	hostPhase    = hostOff
	hostErr      string
	nativeScreen ScreenSource
	nativeInput  InputInjector
	// hostConfigHook lets tests adjust the host's configuration.
	hostConfigHook func(*hostd.Config)
)

// hostState is one run of the host.
type hostState struct {
	h       *hostd.Host
	screen  *desktop.Screen
	reg     *peer.Registry
	cancel  context.CancelFunc
	done    chan struct{}
	started time.Time
	server  string
	wake    chan struct{}

	mu        sync.Mutex
	firstSeen map[int]bool // approval N -> the device never asked before
	// ask: approval N is for the owner to answer (onApproval said so).
	// Only those are listed as requests: not a device let in again
	// without asking, and not a request in the moment between the host
	// listing it and telling onApproval about it.
	ask map[int]bool
	// lastN is the latest approval onApproval was told of. The host
	// numbers approvals in order and lists each before it tells us, so
	// one at or below lastN that it no longer lists is over.
	lastN int
	// returning: approval N is a device the owner allowed in this sharing
	// that is asked again because the screen is not shared any more; the
	// value is whether it could control the phone then.
	returning map[int]bool
	own       string // the owner's own password given to the host ("": temporary)
	readmit   map[string]readmission
}

// readmission lets a device the owner allowed come back without asking
// again, while host mode stays on: a viewing phone whose app went to the
// background loses its session (iOS suspends it) and logs in again when it
// returns, and the owner should not have to approve it a second time. It
// lasts while the device is connected and for the owner's readmission
// time after (SetHostReadmit: ReadmitWindow unless chosen otherwise, or for
// as long as host mode runs), and ends when the owner disconnects it. The
// device must still prove the same key and know the password.
//
// It lives in memory only, for one run of host mode: it is not kept across
// a restart of the app (host mode is off then anyway, and the screen
// sharing it needs on Android cannot outlive the process either), and
// turning host mode off ends it. The one exception is the share carry
// (saveCarry, where it is kept: not on Android unless chosen), which hands
// it to the next sharing.
type readmission struct {
	control bool
	label   string    // the device's name as last seen, for the owner (HostStateJSON "allowed")
	away    time.Time // when its last session ended; zero while connected
}

// ReadmitWindow is how long after its session ended a device the owner
// allowed may log in again without being asked, unless the owner chose
// another time (SetHostReadmit).
const ReadmitWindow = 10 * time.Minute

// ReadmitAlways, as SetHostReadmit's minutes, lets an allowed device come
// back for as long as host mode runs (unattended).
const ReadmitAlways = -1

// maxReadmitMinutes bounds a chosen readmission time (a year).
const maxReadmitMinutes = 366 * 24 * 60

// expired reports whether a's time ran out at now, with window (0: never).
func (a readmission) expired(now time.Time, window time.Duration) bool {
	return !a.away.IsZero() && window > 0 && now.Sub(a.away) > window
}

// SetHostListener sets (or with nil clears) the receiver of host events.
func SetHostListener(l HostListener) {
	hostMu.Lock()
	hostListener = l
	run := hostRun
	hostMu.Unlock()
	if run != nil {
		run.poke()
	}
}

// Whether the app shares the screen right now (SetHostScreenSharing):
// screenUnknown until it says, then screenOn or screenOff.
const (
	screenUnknown int32 = iota
	screenOn
	screenOff
)

var screenSharing atomic.Int32

// SetHostScreenSharing tells the core whether the owner's screen sharing
// runs right now (Android: whether the app holds a MediaProjection the
// owner allowed). While it does not, a device the owner allowed earlier in
// this sharing is not let in again silently: it would get a session with
// no picture and nobody at the phone asked to share the screen again.
// Instead the owner is asked as for any request (the request's
// "returning" says why), and allowing it starts the sharing again. An app
// that never calls this (iOS, whose host runs only while the screen is
// broadcast) keeps silent readmission as it was.
//
// With unattended readmission (ReadmitAlways) the Android app keeps the
// sharing running, paused, while nobody is connected, so it stays on and
// an allowed device comes back without anyone at the phone; when the
// system ends the sharing anyway, the app calls HostSharingEnded.
func SetHostScreenSharing(on bool) {
	v := screenOff
	if on {
		v = screenOn
	}
	if screenSharing.Swap(v) != v {
		hostMu.Lock()
		run := hostRun
		hostMu.Unlock()
		if run != nil {
			run.poke()
		}
	}
}

// screenSharingOff reports whether the app said its screen sharing is off.
func screenSharingOff() bool { return screenSharing.Load() == screenOff }

// SetScreenSource sets (nil clears) the native screen capture.
func SetScreenSource(s ScreenSource) {
	hostMu.Lock()
	nativeScreen = s
	hostMu.Unlock()
}

// AudioSource is the native microphone capture and Opus encoder. The
// encoded packets come back via PushAudioPacket.
type AudioSource interface {
	// StartAudio starts capturing and encoding: channels (1) at 48000 Hz,
	// Opus frames of frameMS milliseconds. An error refuses the listener.
	StartAudio(channels, frameMS int) error
	// StopAudio stops capturing (nobody listens).
	StopAudio()
}

// errMicrophoneOff is what listeners are told when the owner turned the
// microphone off.
var errMicrophoneOff = errors.New("the phone's owner turned the microphone off")

// errNoMicrophone is what listeners are told on a phone whose app set no
// AudioSource.
var errNoMicrophone = errors.New("this phone has no microphone capture")

var (
	// microphoneOn: the owner lets the microphone be shared. It is on by
	// default; the app turns it off when the owner says so. micMu
	// serialises SetHostMicrophone.
	microphoneOn atomic.Bool
	micMu        sync.Mutex
	nativeAudio  AudioSource
	hostAudio    = desktop.NewProvidedAudio(desktop.ProvidedAudioConfig{
		Channels: 1,
		Source:   "phone microphone",
		Ready: func() error {
			hostMu.Lock()
			defer hostMu.Unlock()
			if nativeAudio == nil {
				return errNoMicrophone
			}
			return nil
		},
		Start: func(channels, frameMS int) error {
			hostMu.Lock()
			a := nativeAudio
			hostMu.Unlock()
			if a == nil {
				return errNoMicrophone
			}
			return a.StartAudio(channels, frameMS)
		},
		Stop: func() {
			hostMu.Lock()
			a := nativeAudio
			hostMu.Unlock()
			if a != nil {
				a.StopAudio()
			}
		},
	})
)

func init() { microphoneOn.Store(true) }

// SetAudioSource sets (nil clears) the native microphone capture.
func SetAudioSource(a AudioSource) {
	hostMu.Lock()
	nativeAudio = a
	hostMu.Unlock()
}

// SetHostMicrophone tells the core whether the owner lets the microphone
// be shared (default: on). Off ends live audio streams with an error and
// refuses new ones; the audio service is offered only while it is on.
func SetHostMicrophone(on bool) {
	micMu.Lock()
	defer micMu.Unlock()
	if microphoneOn.Swap(on) == on {
		return
	}
	hostMu.Lock()
	run := hostRun
	hostMu.Unlock()
	if on {
		hostAudio.Reopen()
	} else {
		hostAudio.CloseAll(errMicrophoneOff)
	}
	if run != nil {
		// Off keeps the handler: a request then gets the owner-turned-off
		// error rather than "unknown service".
		run.reg.Handle(desktop.AudioServiceName, hostAudio.Serve)
	}
	if run != nil {
		run.poke()
	}
}

// PushAudioPacket hands the core one Opus packet from the native encoder.
// captureMicros is when it was captured, in Unix microseconds (0 if
// unknown). The bytes are copied.
func PushAudioPacket(data []byte, captureMicros int64) error {
	if !microphoneOn.Load() {
		return errMicrophoneOff
	}
	var t time.Time
	if captureMicros > 0 {
		// Not on this clock (as PushFrame): a time far off would make
		// every packet too old, or none.
		if d := time.Now().UnixMicro() - captureMicros; d >= -50_000 && d <= 10e6 {
			t = time.UnixMicro(captureMicros)
		}
	}
	hostAudio.Push(data, t)
	return nil
}

// SetInputInjector sets (nil clears) the native input injector.
func SetInputInjector(i InputInjector) {
	hostMu.Lock()
	nativeInput = i
	hasInput.Store(i != nil)
	hostMu.Unlock()
}

// PushScreenFrame hands the core one buffer of the native encoder's
// output: H.264 in Annex B form, the parameter sets alone (codec config)
// or an access unit (with or without the parameter sets in front).
// captureMicros is when the picture was captured, in Unix microseconds
// (0 if unknown). The bytes are copied.
func PushScreenFrame(data []byte, captureMicros int64) error {
	hostMu.Lock()
	run := hostRun
	hostMu.Unlock()
	if run == nil {
		return errors.New("mobile: host mode is off")
	}
	return run.screen.PushFrame(data, captureMicros)
}

// SetScreenInfo reports the screen's size in pixels and rotation in
// degrees (0, 90, 180, 270) whenever it changes.
func SetScreenInfo(width, height, rotation int) {
	hostMu.Lock()
	screenInfo = [3]int{width, height, rotation}
	run := hostRun
	hostMu.Unlock()
	if run != nil {
		run.screen.SetScreenInfo(width, height, rotation)
	}
}

var screenInfo [3]int

// screenProxy is the Screen's source: whatever native source is set now.
type screenProxy struct{}

func (screenProxy) src() ScreenSource {
	hostMu.Lock()
	defer hostMu.Unlock()
	return nativeScreen
}

func (p screenProxy) StartScreen(maxSize, fps int, bitrate int64) error {
	s := p.src()
	if s == nil {
		return errors.New("screen sharing is not available on this device")
	}
	err := s.StartScreen(maxSize, fps, bitrate)
	if err != nil && strings.Contains(err.Error(), notSharingYet) {
		// The owner has not accepted the system's screen recording
		// prompt yet: viewers are told they wait for someone at the
		// phone, not for a fault.
		return waitingForOwner{err}
	}
	return err
}

// waitingForOwner is the native error, as it reads, marked as
// desktop.ErrWaitingForOwner.
type waitingForOwner struct{ error }

func (e waitingForOwner) Unwrap() []error { return []error{e.error, desktop.ErrWaitingForOwner} }

// notSharingYet is in the error the Android app's StartScreen returns
// until its owner allows screen recording (ScreenCapture.kt).
const notSharingYet = "has not started screen sharing"

// SetScreenCodec implements desktop.CodecSource: the hub says which codec
// the next StartScreen must produce. It is kept for HostScreenCodec, which
// the native encoder reads before it starts.
func (screenProxy) SetScreenCodec(codec string) {
	hostMu.Lock()
	screenCodec = codec
	hostMu.Unlock()
}

func (p screenProxy) StopScreen() {
	if s := p.src(); s != nil {
		s.StopScreen()
	}
}

func (p screenProxy) RequestKeyframe() {
	if s := p.src(); s != nil {
		s.RequestKeyframe()
	}
}

func (p screenProxy) SetBitrate(b int64) {
	if s := p.src(); s != nil {
		s.SetBitrate(b)
	}
}

// inputProxy is the Screen's input sink: the native injector set now.
type inputProxy struct{}

func (inputProxy) inj() InputInjector {
	hostMu.Lock()
	defer hostMu.Unlock()
	return nativeInput
}

func (p inputProxy) Unavailable() string {
	i := p.inj()
	if i == nil {
		return "this device cannot be controlled, only viewed"
	}
	return cli.Sanitize(i.Unavailable())
}

func (p inputProxy) Inject(ev desktop.InputEvent) error {
	i := p.inj()
	if i == nil {
		return errors.New("no input injector")
	}
	switch ev.Kind {
	case desktop.InputMove:
		return i.Move(ev.X, ev.Y)
	case desktop.InputButton:
		return i.Button(ev.Button, ev.Down, ev.X, ev.Y)
	case desktop.InputWheel:
		return i.Wheel(ev.DX, ev.DY)
	case desktop.InputKey:
		return i.Key(ev.Code, ev.Down)
	case desktop.InputReleaseAll:
		i.ReleaseAll()
		return nil
	}
	return fmt.Errorf("unknown input event %q", ev.Kind)
}

func (p inputProxy) TypeText(text string) error {
	if i := p.inj(); i != nil {
		return i.TypeText(text)
	}
	return errors.New("no input injector")
}

func (p inputProxy) ReleaseAll() {
	if i := p.inj(); i != nil {
		i.ReleaseAll()
	}
}

// offeredFeatures are what the phone's host can offer at all: the screen
// and system information, and control only while an input injector is set
// (iOS sets none: its host is view-only, and control is not even offered,
// so viewers are not invited to ask for it).
func offeredFeatures() map[perm.Feature]bool {
	m := map[perm.Feature]bool{perm.Screen: true, perm.Info: true}
	if controlOffered() {
		m[perm.Input] = true
	}
	return m
}

// controlOffered reports whether an input injector is set. Lock-free: the
// host's policy asks from its own goroutines, StartHost among them.
func controlOffered() bool { return hasInput.Load() }

var hasInput atomic.Bool

// Screen options (SetScreenOptions), applied when host mode starts.
var (
	screenEncoder = "mediacodec"
	screenMaxFPS  = 60
	// screenCodecs: what the native encoder offers; screenCodec: what the
	// hub last asked it for.
	screenCodecs = []string{"h264"}
	screenCodec  = "h264"
)

// SetScreenCodecs lists the codecs the native encoder offers, comma
// separated, with the desktop protocol's names ("h264", "hevc"). Unknown
// names are ignored; an empty result means "h264". It applies from the next
// StartHost.
func SetScreenCodecs(list string) {
	var out []string
	for _, c := range strings.Split(list, ",") {
		c = strings.ToLower(strings.TrimSpace(c))
		if (c == "h264" || c == "hevc") && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		out = []string{"h264"}
	}
	hostMu.Lock()
	screenCodecs = out
	hostMu.Unlock()
}

// HostScreenCodec is the codec the native encoder is to produce, "h264"
// until the hub chooses otherwise (all viewers decode HEVC).
func HostScreenCodec() string {
	hostMu.Lock()
	defer hostMu.Unlock()
	return screenCodec
}

// SetScreenOptions names the native video encoder, as viewers see it (e.g.
// "mediacodec" on Android, the default, or "videotoolbox" on iOS), and caps
// the frame rate the core asks of it and plans bitrates for (1..60; 0
// keeps 60). It applies from the next StartHost.
func SetScreenOptions(encoder string, maxFPS int) {
	hostMu.Lock()
	defer hostMu.Unlock()
	if e := cli.Sanitize(auth.CleanText(encoder, 32)); e != "" {
		screenEncoder = e
	}
	switch {
	case maxFPS <= 0 || maxFPS > 60:
		screenMaxFPS = 60
	default:
		screenMaxFPS = maxFPS
	}
}

// phoneServices is the phone host's registry: the provided screen as the
// desktop service, system information, and the host's own housekeeping
// services. Everything else the process happens to link (the controller
// side links the shell, file and clipboard packages) is not served.
func phoneServices(screen *desktop.Screen) *peer.Registry {
	keep := map[string]bool{hostd.ServicePing: true, hostd.ServicePair: true, hostd.ServiceLimits: true, hostd.ServiceAccess: true, "sysinfo": true}
	reg := peer.HostServices.Wrapped(func(name string, h peer.Handler) peer.Handler {
		if keep[name] {
			return h
		}
		return nil
	})
	reg.Handle(desktop.ServiceName, screen.Serve)
	if microphoneOn.Load() {
		reg.Handle(desktop.AudioServiceName, hostAudio.Serve)
	}
	reg.Handle(hint.ServiceName, hint.Handler(deliverHint, func() bool { return HostHintsOn() && currentHintListener() != nil }))
	// The platform probe finds no display on a phone (no X server, no
	// console), and a client then opens its Terminal tab first, which the
	// phone does not serve: its screen is what it shares.
	reg.Handle("sysinfo", sysinfo.Handler(phoneInfo))
	// A computer also serves single actions on its screen, which the
	// command line and AI agents use (remohop ID click, press, type,
	// screenshot). A phone takes control and shares its screen only in a
	// remote desktop session, where its owner sees who is connected and
	// what is allowed. Say so, rather than "unknown service".
	reg.Handle(inputService, phoneDesktopOnly)
	reg.Handle(screenshotService, phoneDesktopOnly)
	return reg
}

// The services of single actions on a screen (internal/svc/input and
// internal/svc/screenshot; the names are tested to match). Not imported:
// the phone serves neither.
const (
	inputService      = "input"
	screenshotService = "screenshot"
)

// errPhoneDesktopOnly is how a phone answers them.
const errPhoneDesktopOnly = "this phone is controlled and viewed only in a remote desktop session (remohop ID desktop, or the Desktop tab of an app); single actions such as click, press, type and screenshot are not available on a phone"

// phoneDesktopOnly answers a request for one of those services with
// errPhoneDesktopOnly, in the reply both services read first ({"error"}).
func phoneDesktopOnly(_ context.Context, _ *peer.Conn, s peer.Stream, _ json.RawMessage) error {
	return wire.WriteJSON(s, map[string]string{"error": errPhoneDesktopOnly})
}

// phoneInfo adjusts the phone's description for viewers. It has a screen,
// and its host name says nothing ("localhost"): the phone's name does.
func phoneInfo(i *sysinfo.Info) {
	i.Display = true
	if n := pairLabel(); n != "" {
		i.Hostname = n
	}
}

// HintListener receives the text hints viewers send to the phone's owner.
// The app implements it; its methods may be called from any goroutine.
type HintListener interface {
	// HostHint reports a hint from the viewer called from (its label, or its
	// short identity), already cleaned and at most 120 characters.
	HostHint(from, text string)
}

var (
	hintMu       sync.Mutex
	hintListener HintListener
)

// SetHintListener sets (nil clears) the receiver of viewers' hints.
func SetHintListener(l HintListener) {
	hintMu.Lock()
	hintListener = l
	hintMu.Unlock()
}

func currentHintListener() HintListener {
	hintMu.Lock()
	defer hintMu.Unlock()
	return hintListener
}

// deliverHint passes a viewer's hint on to the listener.
func deliverHint(c *peer.Conn, text string) error {
	l := currentHintListener()
	if l == nil {
		return hint.ErrOff
	}
	from := ""
	if s := hostd.SessionOf(c); s != nil {
		from = sessionLabel(s)
		if from == "" {
			from = auth.Fingerprint(s.Auth.ClientKey)
		}
	}
	l.HostHint(from, text)
	return nil
}

// hostHintsFile holds the owner's choice about viewers' hints ("on" or
// "off"; absent: on), kept in the configuration directory like
// hostReadmitFile so a host in another process follows it.
const hostHintsFile = "host-hints"

// SetHostHints turns on or off accepting hints from viewers. Reported as
// HostStateJSON's "hints".
func SetHostHints(on bool) error {
	d, err := configDir()
	if err != nil {
		return err
	}
	path := filepath.Join(d, hostHintsFile)
	if on {
		if err = os.Remove(path); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		err = config.WriteFileAtomic(path, []byte("off\n"), 0o600)
	}
	if err != nil {
		return err
	}
	hostMu.Lock()
	run := hostRun
	hostMu.Unlock()
	if run != nil {
		run.poke()
	} else {
		notifyHost(nil)
	}
	return nil
}

// HostHintsOn reports whether viewers' hints are accepted (default: yes).
func HostHintsOn() bool {
	d, err := configDir()
	if err != nil {
		return true
	}
	b, err := os.ReadFile(filepath.Join(d, hostHintsFile))
	return err != nil || strings.TrimSpace(string(b)) != "off"
}

// StartHost starts host mode. It is safe to call while it runs.
func StartHost() error {
	d, err := configDir()
	if err != nil {
		return err
	}
	hostMu.Lock()
	defer hostMu.Unlock()
	if hostRun != nil {
		return nil
	}
	log := quietLogger()
	// A new hub starts in H.264 and calls SetScreenCodec only when it
	// switches, so what the last run chose must not outlive it.
	screenCodec = "h264"
	screen := desktop.NewScreen(desktop.ScreenConfig{Source: screenProxy{}, Input: inputProxy{}, Encoder: screenEncoder, MaxFPS: screenMaxFPS, Codecs: slices.Clone(screenCodecs), Logger: log})
	screen.SetScreenInfo(screenInfo[0], screenInfo[1], screenInfo[2])
	reg := phoneServices(screen)
	run := &hostState{screen: screen, reg: reg, started: time.Now(), wake: make(chan struct{}, 1), firstSeen: map[int]bool{},
		ask: map[int]bool{}, returning: map[int]bool{}, readmit: map[string]readmission{}}
	onApproval := func(a hostd.Approval) {
		if testHookApproval != nil {
			testHookApproval()
		}
		run.onApproval(a)
	}
	hc := hostd.Config{
		Dir:        d,
		AskTimeout: HostAskTimeout,
		NoPairing:  true,
		Logger:     log,
		OnApproval: onApproval,
		Services:   reg,
		Locals:     localAddrs,
		Password:   ownHostPassword(d),
		// Not on phones for now: iOS needs a multicast entitlement, and
		// Android a multicast lock, for mDNS.
		NoLANDiscovery: true,
		Overrides: &hostd.Overrides{AskAll: true, TempPasswordOnly: true, Features: func() map[perm.Feature]bool {
			return offeredFeatures()
		}},
	}
	addr, opts, err := signal.Resolve("")
	switch {
	case errors.Is(err, signal.ErrNotConfigured):
		// No server: reachable by address only.
	case err != nil:
		return hostFailLocked(err)
	default:
		if addr == "" {
			addr = signal.Display("", opts)
		}
		hc.Signal, hc.SignalOptions = addr, opts
	}
	if hostConfigHook != nil {
		hostConfigHook(&hc)
	}
	run.own = hc.Password
	h, err := hostd.New(hc)
	if err != nil {
		return hostFailLocked(err)
	}
	if keepAcrossShares() {
		run.restoreCarry(h, time.Now())
	}
	// The carry serves one start only, fresh or stale.
	deleteShareCarry()
	ctx, cancel := context.WithCancel(context.Background())
	run.h, run.cancel, run.done, run.server = h, cancel, make(chan struct{}), hc.Signal
	h.OnChange(run.poke)
	hostRun, hostPhase, hostErr = run, hostStarting, ""
	go func() {
		defer close(run.done)
		err := h.Run(ctx)
		screen.Close()
		hostMu.Lock()
		if hostRun == run {
			hostRun = nil
			if ctx.Err() == nil {
				if err == nil {
					err = errors.New("the host stopped unexpectedly")
				}
				hostPhase, hostErr = hostError, cli.Sanitize(err.Error())
				log.Error("host mode stopped", "err", err)
			}
		}
		hostMu.Unlock()
		notifyHost(nil)
	}()
	go run.watch(ctx)
	log.Info("host mode on", "server", hc.Signal)
	return nil
}

func hostFailLocked(err error) error {
	hostPhase, hostErr = hostError, cli.Sanitize(err.Error())
	quietLogger().Error("host mode could not start", "err", err)
	go notifyHost(nil)
	return err
}

// StopHost stops host mode and ends every session. Safe when it is off.
//
// The owner turned sharing off (the app's switch, the notification's Stop,
// iOS's broadcast ending), so each session is told that a person ended it
// (hostd.ReasonDisconnectedOnPhone), not the host's "host shutting down",
// which a client takes for a restart and reconnects to.
func StopHost() { StopHostWithReason("") }

// StopHostWithReason is StopHost with the owner's reason: "locked" (the
// phone was locked) ends the sessions with hostd.ReasonPhoneLocked; anything
// else, "" included, with hostd.ReasonDisconnectedOnPhone.
func StopHostWithReason(reason string) {
	end := hostd.ReasonDisconnectedOnPhone
	if reason == "locked" {
		end = hostd.ReasonPhoneLocked
	}
	hostMu.Lock()
	run := hostRun
	hostRun, hostPhase, hostErr = nil, hostOff, ""
	hostMu.Unlock()
	if run != nil {
		sessions := run.h.Sessions()
		if keepAcrossShares() {
			run.saveCarry(sessions, time.Now())
		}
		for _, s := range sessions {
			run.h.Disconnect(s.ID(), end)
		}
		run.cancel()
		<-run.done
		quietLogger().Info("host mode off")
	}
	notifyHost(nil)
}

// saveCarry stores the temporary password (never the owner's own) and the
// devices still readmitted at now, for the next sharing. With the owner's
// own password, the devices are tied to it instead (shareCarry.tieToOwn).
// The carry holds the temporary password: nothing here logs it.
func (r *hostState) saveCarry(sessions []*hostd.Session, now time.Time) {
	pw, mode := r.h.TempPassword()
	r.mu.Lock()
	own := r.own
	r.mu.Unlock()
	c := shareCarry{Password: pw, Stopped: now}
	switch {
	case pw != "":
	case mode == "fixed" && auth.NormalizePassword(own) != "":
		if err := c.tieToOwn(own); err != nil {
			deleteShareCarry()
			return
		}
	default:
		deleteShareCarry()
		return
	}
	connected := map[string]bool{}
	for _, s := range sessions {
		connected[auth.Fingerprint(s.Auth.ClientKey)] = true
	}
	window := readmitWindow()
	r.mu.Lock()
	for id, a := range r.readmit {
		seen := a.away
		if connected[id] || seen.IsZero() {
			seen = now
		} else if a.expired(now, window) {
			continue
		}
		c.Devices = append(c.Devices, carriedDevice{Fingerprint: id, Name: a.label, Control: a.control, LastSeen: seen})
	}
	r.mu.Unlock()
	sort.Slice(c.Devices, func(i, j int) bool { return c.Devices[i].Fingerprint < c.Devices[j].Fingerprint })
	if err := saveShareCarry(c); err != nil {
		quietLogger().Warn("host mode: could not keep the share state", "err", err)
	}
}

// restoreCarry applies a fresh carry to the new host h and to r.readmit.
// ReadmitAlways (window 0) counts as always fresh. A carry tied to the
// owner's own password brings its devices back only while the host uses
// that same password.
func (r *hostState) restoreCarry(h *hostd.Host, now time.Time) {
	c, ok := loadShareCarry()
	if !ok || (c.Password == "" && c.OwnHash == "") {
		return
	}
	window := readmitWindow()
	if window != 0 && !c.fresh(now, window) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.Password == "" {
		if !c.ownMatches(r.own) {
			return
		}
	} else if err := h.SetTempPassword(c.Password); err != nil {
		quietLogger().Warn("host mode: carried password not usable")
		return
	}
	for _, d := range c.Devices {
		if d.Fingerprint == "" {
			continue
		}
		a := readmission{control: d.Control, label: d.Name, away: d.LastSeen}
		if a.away.IsZero() || a.away.After(now) {
			a.away = now
		}
		if a.expired(now, window) {
			continue
		}
		r.readmit[d.Fingerprint] = a
	}
}

// HostRunning reports whether host mode runs.
func HostRunning() bool {
	hostMu.Lock()
	defer hostMu.Unlock()
	return hostRun != nil
}

func runningHost() (*hostState, error) {
	hostMu.Lock()
	defer hostMu.Unlock()
	if hostRun == nil {
		return nil, errors.New("mobile: host mode is off")
	}
	return hostRun, nil
}

func (r *hostState) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// watch sends HostChanged whenever the state document changes.
func (r *hostState) watch(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last := ""
	for {
		r.refreshReadmit(time.Now())
		if s, err := HostStateJSON(); err == nil && s != last {
			last = s
			notifyHost(&s)
		}
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
			// Coalesce bursts (a login changes several things at once).
			time.Sleep(50 * time.Millisecond)
		case <-t.C:
		}
	}
}

// refreshReadmit keeps the readmission of each connected device open and
// notes when one's sessions all ended; those whose time (readmitWindow, as
// the owner chose it now) ran out go. It also forgets what it noted about
// requests that are no longer waiting.
func (r *hostState) refreshReadmit(now time.Time) {
	r.mu.Lock()
	told := r.lastN
	r.mu.Unlock()
	connected := map[string]bool{}
	for _, s := range r.h.Sessions() {
		connected[auth.Fingerprint(s.Auth.ClientKey)] = true
	}
	waiting := map[int]bool{}
	for _, p := range r.h.Pending() {
		waiting[p.N] = true
	}
	window := readmitWindow()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range []map[int]bool{r.firstSeen, r.ask, r.returning} {
		for n := range m {
			// One above told may not be listed yet: keep it.
			if !waiting[n] && n <= told {
				delete(m, n)
			}
		}
	}
	for id, a := range r.readmit {
		switch {
		case connected[id]:
			a.away = time.Time{}
		case a.expired(now, window):
			delete(r.readmit, id)
			continue
		case a.away.IsZero():
			a.away = now
		}
		r.readmit[id] = a
	}
}

// readmitted reports whether identity may log in again without asking, and
// with control or not.
func (r *hostState) readmitted(identity string, now time.Time) (control, ok bool) {
	if identity == "" {
		return false, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.readmit[identity]
	if !ok || a.expired(now, readmitWindow()) {
		return false, false
	}
	return a.control, true
}

// setReadmit lets identity come back without asking, with control or not;
// label is its name for the owner ("" keeps the one it had).
func (r *hostState) setReadmit(identity, label string, control bool) {
	if identity == "" {
		return
	}
	r.mu.Lock()
	if label == "" {
		label = r.readmit[identity].label
	}
	r.readmit[identity] = readmission{control: control, label: label}
	r.mu.Unlock()
}

// allowed lists the devices that may log in again without asking at now,
// by name; connected says which have a session right now.
func (r *hostState) allowed(now time.Time, connected map[string]bool) []hostAllowed {
	window := readmitWindow()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []hostAllowed{}
	for id, a := range r.readmit {
		if a.expired(now, window) {
			continue
		}
		label := a.label
		if label == "" {
			label = id
		}
		out = append(out, hostAllowed{Identity: id, Label: label, Control: a.control, Connected: connected[id]})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Label != out[j].Label {
			return out[i].Label < out[j].Label
		}
		return out[i].Identity < out[j].Identity
	})
	return out
}

// noteReadmit is setReadmit that can be taken back: undo puts back what
// identity had before (nothing, or its earlier readmission), unless
// something changed it since.
func (r *hostState) noteReadmit(identity, label string, control bool) (undo func()) {
	if identity == "" {
		return func() {}
	}
	r.mu.Lock()
	prev, had := r.readmit[identity]
	r.mu.Unlock()
	r.setReadmit(identity, label, control)
	r.mu.Lock()
	set := r.readmit[identity]
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if cur, ok := r.readmit[identity]; !ok || cur != set {
			return
		}
		if had {
			r.readmit[identity] = prev
		} else {
			delete(r.readmit, identity)
		}
	}
}

func (r *hostState) forget(identity string) {
	r.mu.Lock()
	delete(r.readmit, identity)
	r.mu.Unlock()
}

func (r *hostState) forgetAll() {
	r.mu.Lock()
	clear(r.readmit)
	r.mu.Unlock()
}

// notifyHost calls the listener's HostChanged with state (computed if nil).
func notifyHost(state *string) {
	hostMu.Lock()
	l := hostListener
	hostMu.Unlock()
	if l == nil {
		return
	}
	if state == nil {
		s, err := HostStateJSON()
		if err != nil {
			return
		}
		state = &s
	}
	l.HostChanged(*state)
}

// testHookApproval, if set, runs when the host has listed an approval and
// before onApproval hears of it: a test can stretch that moment.
var testHookApproval func()

// onApproval runs for every login (and access request) that waits for the
// owner.
func (r *hostState) onApproval(p hostd.Approval) {
	r.mu.Lock()
	r.lastN = max(r.lastN, p.N)
	r.mu.Unlock()
	login := len(p.Access) == 0 && p.Action == ""
	offered := offeredFeatures()
	if !login && !slices.ContainsFunc(p.Access, func(f perm.Feature) bool { return offered[f] }) {
		// Asks only for what the phone does not offer at all.
		go r.h.Decide(p.N, false)
		return
	}
	if login {
		control, ok := r.readmitted(p.Identity, time.Now())
		switch {
		case ok && screenSharingOff():
			// Let in now, it would wait for a picture that only the owner
			// can start, and nothing would ask them to: ask as for any
			// request, saying it was allowed before (and with control or
			// not, which the approval offers again).
			quietLogger().Info("host request: allowed earlier in this sharing, but the screen is not shared now; asking the owner", "n", p.N, "control", control)
			r.mu.Lock()
			r.returning[p.N] = control
			r.mu.Unlock()
		case ok:
			quietLogger().Info("host request allowed again: the owner allowed this device in this sharing", "n", p.N, "control", control)
			go func() {
				r.h.DecideWith(p.N, true, hostFeatures(control && controlOffered()))
				r.poke()
			}()
			return
		}
		first := markSeen(p.Identity)
		r.mu.Lock()
		r.firstSeen[p.N] = first
		r.mu.Unlock()
	}
	r.mu.Lock()
	r.ask[p.N] = true
	r.mu.Unlock()
	req := r.requestOf(p, time.Now())
	hostMu.Lock()
	l := hostListener
	hostMu.Unlock()
	if l != nil {
		b, _ := json.Marshal(req)
		go l.HostRequest(string(b))
	}
	r.poke()
}

// hostRequest is a request as HostStateJSON lists it.
type hostRequest struct {
	N        int    `json:"n"`
	Name     string `json:"name,omitempty"`
	Device   string `json:"device,omitempty"`
	Identity string `json:"identity"`
	From     string `json:"from,omitempty"`
	Auth     string `json:"auth"`
	// Left is how many seconds remain before it is refused, and Deadline
	// when that is, in Unix milliseconds: the host's own deadline, which a
	// countdown should follow (it moves when the owner starts to answer,
	// HoldHostRequest).
	Left     int   `json:"left"`
	Deadline int64 `json:"deadline"`
	// FirstSeen: this device never asked before.
	FirstSeen bool `json:"first_seen"`
	// Access is set for a connected session that asks for more
	// ("input"); Session is its ID.
	Access  []string `json:"access,omitempty"`
	Session int      `json:"session,omitempty"`
	// Returning: the owner allowed this device earlier in this sharing; it
	// is asked again because the screen is not shared any more. Control:
	// it could control the phone then (the approval offers it again).
	Returning bool `json:"returning,omitempty"`
	Control   bool `json:"control,omitempty"`
}

// hostAllowed is a device that may log in again without asking
// (readmission), so the owner sees who that is: the ongoing notification
// and the "This device" page list them while unattended.
type hostAllowed struct {
	Identity  string `json:"identity"`
	Label     string `json:"label"`
	Control   bool   `json:"control"`
	Connected bool   `json:"connected"`
}

// hostSession is a connected device.
type hostSession struct {
	ID       int    `json:"id"`
	Label    string `json:"label"`
	Device   string `json:"device,omitempty"`
	Identity string `json:"identity"`
	From     string `json:"from,omitempty"`
	Path     string `json:"path"`
	Seconds  int    `json:"seconds"`
	// Since is when it connected, in Unix milliseconds, for a duration
	// that counts on between two state reports.
	Since   int64 `json:"since"`
	Control bool  `json:"control"`
}

// hostDoc is HostStateJSON's document.
type hostDoc struct {
	On       bool   `json:"on"`
	Phase    string `json:"phase"`
	Error    string `json:"error,omitempty"`
	ID       string `json:"id,omitempty"`
	Password string `json:"password,omitempty"`
	// PasswordMode: "temporary" (new at every start) or "fixed" (the
	// owner's own, SetHostFixedPassword); Password is the one in force.
	PasswordMode string   `json:"password_mode"`
	Online       bool     `json:"online"`
	Server       string   `json:"server,omitempty"`
	Addresses    []string `json:"addresses,omitempty"`
	Waited       int      `json:"waited,omitempty"`
	Device       string   `json:"device,omitempty"`
	Viewers      int      `json:"viewers"`
	Microphone   bool     `json:"microphone"`
	Control      bool     `json:"control_available"`
	NoControl    string   `json:"control_unavailable,omitempty"`
	// Offered: the phone offers control at all (an input injector is set);
	// without, the approval should not show a control choice.
	Offered bool `json:"control_offered"`
	// ReadmitMinutes: how long an allowed device that dropped out may come
	// back without asking (SetHostReadmit; ReadmitAlways: as long as host
	// mode runs), also while host mode is off.
	ReadmitMinutes int           `json:"readmit_minutes"`
	Timeout        int           `json:"ask_timeout"`
	Requests       []hostRequest `json:"requests"`
	Sessions       []hostSession `json:"sessions"`
	// Allowed: the devices that may log in again without asking now.
	Allowed []hostAllowed `json:"allowed"`
	// Unattended: host mode runs with ReadmitAlways and some device is
	// allowed, so it may come back with nobody at the phone (Android keeps
	// the screen sharing running, paused, for it).
	Unattended bool `json:"unattended"`
	// ScreenOff: the app said its screen sharing is off right now
	// (SetHostScreenSharing, HostSharingEnded; Android only), so a device
	// the owner allowed is asked again until the sharing is allowed again.
	ScreenOff bool `json:"screen_off,omitempty"`
	// Codec: what the native encoder is to produce now ("h264" or "hevc").
	Codec string `json:"codec"`
	// Hints: viewers may send text hints (SetHostHints).
	Hints bool `json:"hints"`
	// KeepAcrossShares: the temporary password and allowed devices carry to the next sharing.
	KeepAcrossShares bool `json:"keep_across_shares"`
}

func (r *hostState) requestOf(p hostd.Approval, now time.Time) hostRequest {
	deadline := approvalDeadline(p)
	left := int((deadline.Sub(now) + time.Second - 1) / time.Second)
	r.mu.Lock()
	first := r.firstSeen[p.N]
	control, returning := r.returning[p.N]
	r.mu.Unlock()
	q := hostRequest{N: p.N, Name: cleanLabel(p.Name), Device: cleanLabel(p.Device), Identity: p.Identity, From: addrOnly(p.From),
		Auth: string(p.Auth), Left: max(left, 0), Deadline: deadline.UnixMilli(), FirstSeen: first, Session: p.Session,
		Returning: returning, Control: control && returning}
	for _, f := range p.Access {
		q.Access = append(q.Access, string(f))
	}
	return q
}

// approvalDeadline is when p is refused unanswered: the host's deadline, or
// for a host that sets none, HostAskTimeout after it started.
func approvalDeadline(p hostd.Approval) time.Time {
	if p.Deadline.IsZero() {
		return p.Since.Add(HostAskTimeout)
	}
	return p.Deadline
}

func cleanLabel(s string) string { return cli.Sanitize(auth.CleanText(s, auth.MaxTokenName)) }

func addrOnly(ap netip.AddrPort) string {
	if !ap.IsValid() {
		return ""
	}
	return ap.Addr().String()
}

// HostStateJSON returns host mode's state as one JSON object:
//
//	on, phase (off, starting, ready, no_server, error), error,
//	id (formatted "123 456 789"), password (the password in force:
//	the temporary one, or the owner's own), password_mode ("temporary"
//	or "fixed": SetHostFixedPassword, also while host mode is off),
//	online (registered with the server right now), server, addresses
//	(ip:port this device is reachable at on its networks: shown when
//	there is no server or the host is offline), waited (seconds since
//	start while starting), device (this device's name), viewers (open
//	screen streams), control_available and control_unavailable (whether
//	the input injector works, and why not), control_offered (an
//	injector is set: offer control at all), readmit_minutes
//	(SetHostReadmit, also while host mode is off), ask_timeout (seconds),
//	requests [{n, name, device, identity, from, auth, left, deadline
//	(Unix ms), first_seen, access, session, returning, control}],
//	sessions [{id, label, device, identity, from, path, seconds, since
//	(Unix ms), control}], allowed [{identity, label, control,
//	connected}] (the devices that may come back without asking) and
//	unattended (readmit_minutes is ReadmitAlways and allowed is not
//	empty), codec ("h264" or "hevc": what the encoder is to produce)
//	and hints (viewers may send hints: SetHostHints).
func HostStateJSON() (string, error) {
	hostMu.Lock()
	run, phase, herr := hostRun, hostPhase, hostErr
	hostMu.Unlock()
	doc := hostDoc{Phase: phase, Error: herr, Timeout: int(HostAskTimeout / time.Second), Requests: []hostRequest{}, Sessions: []hostSession{},
		Allowed: []hostAllowed{}, PasswordMode: "temporary"}
	own := ""
	if d, err := configDir(); err == nil {
		own = ownHostPassword(d)
	}
	if own != "" {
		doc.PasswordMode = "fixed"
	}
	why := inputProxy{}.Unavailable()
	doc.Control, doc.NoControl, doc.Offered = why == "", why, controlOffered()
	doc.ReadmitMinutes = HostReadmitMinutes()
	doc.Codec = HostScreenCodec()
	doc.Microphone = microphoneOn.Load()
	doc.Hints = HostHintsOn()
	doc.KeepAcrossShares = keepAcrossShares()
	if run != nil {
		now := time.Now()
		hs := run.h.Status()
		doc.On, doc.Online, doc.Password, doc.Server = true, hs.Online, hs.Password, run.server
		if own != "" && run.h.PasswordMode() == "fixed" {
			doc.Password = own
		}
		doc.Device = pairLabel()
		doc.Viewers = run.screen.Viewers()
		switch {
		case hs.ID != "":
			doc.Phase, doc.ID = hostReady, signal.FormatID(hs.ID)
		case run.server == "":
			doc.Phase = hostNoServer
		default:
			doc.Phase = hostStarting
			doc.Waited = int(now.Sub(run.started) / time.Second)
		}
		if doc.Phase == hostNoServer || !doc.Online {
			doc.Addresses = append(doc.Addresses, hs.Direct...)
		}
		for _, p := range run.h.Pending() {
			run.mu.Lock()
			ask := run.ask[p.N]
			run.mu.Unlock()
			if !ask {
				continue // being let in again, or not through onApproval yet
			}
			doc.Requests = append(doc.Requests, run.requestOf(p, now))
		}
		connected := map[string]bool{}
		for _, s := range run.h.Sessions() {
			all, fs := s.Features()
			id := auth.Fingerprint(s.Auth.ClientKey)
			connected[id] = true
			label := sessionLabel(s)
			if label == "" {
				label = id
			}
			doc.Sessions = append(doc.Sessions, hostSession{ID: s.ID(), Label: label, Device: cleanLabel(s.Auth.ClientName), Identity: id,
				From: addrOnly(s.Remote), Path: s.Path(), Seconds: int(now.Sub(s.Started) / time.Second), Since: s.Started.UnixMilli(),
				Control: all || slices.Contains(fs, perm.Input)})
		}
		sort.Slice(doc.Sessions, func(i, j int) bool { return doc.Sessions[i].ID < doc.Sessions[j].ID })
		doc.Allowed = run.allowed(now, connected)
		doc.Unattended = doc.ReadmitMinutes == ReadmitAlways && len(doc.Allowed) > 0
		doc.ScreenOff = screenSharingOff()
	}
	b, err := json.Marshal(doc)
	return string(b), err
}

// sessionLabel is a session's device name, or its pairing name ("" when it
// has neither).
func sessionLabel(s *hostd.Session) string {
	if l := cleanLabel(s.Auth.ClientName); l != "" {
		return l
	}
	return cleanLabel(s.Auth.TokenName)
}

// approvalLabel is the name of the device a request comes from ("" when it
// gives none), as the request shows it.
func approvalLabel(p *hostd.Approval) string {
	if l := cleanLabel(p.Device); l != "" {
		return l
	}
	return cleanLabel(p.Name)
}

// hostFeatures is what an allowed login gets: the screen and system
// information (view only), and the input with control.
func hostFeatures(control bool) []perm.Feature {
	f := []perm.Feature{perm.Screen, perm.Info}
	if control {
		f = append(f, perm.Input)
	}
	return f
}

// DecideHostRequest answers request n. For a login, control says whether
// the device may also control the phone (otherwise it only views). For an
// access request of a connected session, allow grants what it asked for.
// The phone offers no file transfer or clipboard: there is no files
// choice.
func DecideHostRequest(n int, allow, control bool) error {
	run, err := runningHost()
	if err != nil {
		return err
	}
	var p *hostd.Approval
	for _, x := range run.h.Pending() {
		if x.N == n {
			p = &x
			break
		}
	}
	if p == nil {
		return errors.New("that request is no longer waiting")
	}
	// The device may come back without asking from the moment the answer
	// lets it in: it is noted first, so that a connection that drops at
	// once (before the answer returns) is not asked about again. Undone if
	// the answer does not go through.
	undo := func() {}
	if len(p.Access) > 0 || p.Action != "" {
		if allow && slices.Contains(p.Access, perm.Input) && controlOffered() {
			undo = run.noteReadmit(p.Identity, approvalLabel(p), true)
		}
		err = run.h.Decide(n, allow)
	} else {
		if allow {
			undo = run.noteReadmit(p.Identity, approvalLabel(p), control && controlOffered())
		}
		err = run.h.DecideWith(n, allow, hostFeatures(control && controlOffered()))
	}
	if err != nil {
		undo()
	}
	quietLogger().Info("host request answered", "n", n, "allow", allow, "control", control)
	run.poke()
	return err
}

// HostRequestLeftMillis is how long request n still waits for the owner's
// answer, in milliseconds; 0 when it no longer waits (answered, refused at
// its deadline, or its device gave up). The apps ask before they start
// what follows an Allow, such as the screen recording prompt, so that
// nothing starts for a request that has expired.
func HostRequestLeftMillis(n int) int64 {
	run, err := runningHost()
	if err != nil {
		return 0
	}
	now := time.Now()
	for _, p := range run.h.Pending() {
		if p.N == n {
			return max(approvalDeadline(p).Sub(now).Milliseconds(), 0)
		}
	}
	return 0
}

// HoldHostRequest tells the core that the owner has started to allow
// request n and needs a moment (Android asks them to allow screen
// recording in a prompt of its own after Allow): the request then waits
// at least HostAnswerHold more, within the host's limit, and its deadline
// in the state moves. An error says it no longer waits.
func HoldHostRequest(n int) error {
	run, err := runningHost()
	if err != nil {
		return err
	}
	until, err := run.h.ExtendApproval(n, HostAnswerHold)
	if err != nil {
		return errors.New("that request is no longer waiting")
	}
	quietLogger().Info("host request: the owner is answering; it waits longer", "n", n, "left", time.Until(until).Round(time.Second))
	run.poke()
	return nil
}

// SetHostSessionControl gives connected session id control of the phone,
// or takes it away (it keeps viewing).
func SetHostSessionControl(id int, control bool) error {
	run, err := runningHost()
	if err != nil {
		return err
	}
	err = run.h.SetSessionFeatures(id, false, hostFeatures(control))
	if err == nil {
		if identity, label := run.sessionDevice(id); identity != "" {
			run.setReadmit(identity, label, control)
		}
	}
	run.poke()
	return err
}

// sessionIdentity is the key fingerprint of connected session id ("" when gone).
func (r *hostState) sessionIdentity(id int) string {
	identity, _ := r.sessionDevice(id)
	return identity
}

// sessionDevice is the key fingerprint and the name of connected session
// id ("" when gone).
func (r *hostState) sessionDevice(id int) (identity, label string) {
	for _, s := range r.h.Sessions() {
		if s.ID() == id {
			return auth.Fingerprint(s.Auth.ClientKey), sessionLabel(s)
		}
	}
	return "", ""
}

// DisconnectHostSession ends connected session id; 0 ends them all.
func DisconnectHostSession(id int) error {
	run, err := runningHost()
	if err != nil {
		return err
	}
	defer run.poke()
	// The owner ended it: the device asks again next time.
	if id == 0 {
		// Every device asks again, also one whose session had just
		// dropped by itself (its connection closed first): it kept the
		// readmission, and came back without asking.
		run.forgetAll()
		for _, s := range run.h.Sessions() {
			run.h.Disconnect(s.ID(), hostd.ReasonDisconnectedOnPhone)
		}
		return nil
	}
	run.forget(run.sessionIdentity(id))
	return run.h.Disconnect(id, hostd.ReasonDisconnectedOnPhone)
}

// HostSharingEnded tells the core that the system ended the screen sharing
// by itself, not through the owner's Stop (Android: the MediaProjection
// stopped from the status bar's screen sharing chip, because the phone
// locked, or because another app started sharing the screen). Every
// session ends: its picture is gone. The screen counts as not shared from
// now on (SetHostScreenSharing(false)).
//
// With unattended readmission (ReadmitAlways) the devices the owner
// allowed stay remembered: while the screen is not shared their next login
// asks the owner (marked returning, with Allow on the notification), and
// once the owner allows the sharing again they come back without asking,
// as before. With a time limit they are forgotten, as by
// DisconnectHostSession(0). Either way nobody gets a session until someone
// at the phone allows the screen to be shared again.
func HostSharingEnded() error {
	SetHostScreenSharing(false)
	run, err := runningHost()
	if err != nil {
		return err
	}
	defer run.poke()
	keep := HostReadmitMinutes() == ReadmitAlways
	if !keep {
		run.forgetAll()
	}
	quietLogger().Info("host mode: the system ended the screen sharing", "kept_allowed", keep)
	for _, s := range run.h.Sessions() {
		run.h.Disconnect(s.ID(), hostd.ReasonDisconnectedOnPhone)
	}
	return nil
}

// hostPasswordFile holds the owner's own fixed password for host mode
// (SetHostFixedPassword), readable only by the app. Without it, a new
// temporary password is made at every start.
const hostPasswordFile = "host-password"

// ownHostPassword is the owner's fixed password, or "".
func ownHostPassword(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, hostPasswordFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b)) // as typed; the host normalises
}

// WeakPasswordPrefix starts SetHostFixedPassword's refusal of a password
// that breaks the rule, so the apps can tell it apart (and say the rule in
// their own words) without matching English text.
const WeakPasswordPrefix = "weak_password"

// SetHostFixedPassword sets the owner's own password for host mode, kept
// across starts, instead of a new temporary one at every start; "" goes
// back to temporary passwords. Every login still waits for the owner's
// answer. The rule is hostd.CheckOwnPassword (8 characters, two of
// letters, digits and others); a refusal's message says what is missing.
// It applies at once when host mode is on.
func SetHostFixedPassword(password string) error {
	d, err := configDir()
	if err != nil {
		return err
	}
	pw := strings.TrimSpace(password) // kept as typed, for the owner to read
	if auth.NormalizePassword(pw) == "" {
		pw = ""
	}
	path := filepath.Join(d, hostPasswordFile)
	if pw == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else {
		if err := hostd.CheckOwnPassword(pw); err != nil {
			return fmt.Errorf("%s: %w", WeakPasswordPrefix, err)
		}
		if err := config.WriteFileAtomic(path, []byte(pw), 0o600); err != nil {
			return err
		}
	}
	hostMu.Lock()
	run := hostRun
	hostMu.Unlock()
	if run != nil {
		run.mu.Lock()
		run.own = pw
		run.mu.Unlock()
		return run.h.SetFixedPassword(pw)
	}
	notifyHost(nil)
	return nil
}

// ReloadHostPassword gives the running host the owner's own password as
// saved in the configuration directory now, if it changed there since the
// host started or last got one; nothing when host mode is off (StartHost
// reads it anyway). It is for a host in another process than the one that
// calls SetHostFixedPassword, sharing its configuration directory (iOS:
// the app sets the password, its broadcast extension runs the host). Cheap
// when nothing changed: one small file read.
func ReloadHostPassword() error {
	d, err := configDir()
	if err != nil {
		return err
	}
	hostMu.Lock()
	run := hostRun
	hostMu.Unlock()
	if run == nil {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(d, hostPasswordFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err // unreadable is not "removed": keep the password in force
	}
	pw := strings.TrimSpace(string(b)) // as ownHostPassword reads it
	if auth.NormalizePassword(pw) == "" {
		pw = ""
	}
	run.mu.Lock()
	same := run.own == pw
	run.own = pw
	run.mu.Unlock()
	if same {
		return nil
	}
	return run.h.SetFixedPassword(pw)
}

// RegenerateHostPassword replaces the temporary password.
func RegenerateHostPassword() error {
	run, err := runningHost()
	if err != nil {
		return err
	}
	if err := run.h.RotatePassword(); err != nil {
		return err
	}
	return deleteShareCarry()
}

// hostReadmitFile holds the owner's readmission time in minutes
// (SetHostReadmit); without it, ReadmitWindow. A file in the configuration
// directory rather than a setting in memory, so that a host in another
// process (iOS: the broadcast extension) follows the app's choice at its
// next second.
const hostReadmitFile = "host-readmit"

// SetHostReadmit sets how long a device the owner allowed may log in again
// without being asked after its session ended (its app went to the
// background, its network dropped): minutes, or ReadmitAlways for as long
// as host mode runs (unattended); 0 goes back to ReadmitWindow. It is kept
// across starts and applies at once, also to devices that are away now.
// Either way it ends for a device when the owner disconnects it and for
// all when host mode stops; a new device is always asked, and every device
// still needs the key it was allowed with and the password. The devices it
// lets in are listed in HostStateJSON's "allowed".
func SetHostReadmit(minutes int) error {
	if minutes != ReadmitAlways && (minutes < 0 || minutes > maxReadmitMinutes) {
		return fmt.Errorf("mobile: readmission time %d minutes is out of range", minutes)
	}
	d, err := configDir()
	if err != nil {
		return err
	}
	path := filepath.Join(d, hostReadmitFile)
	if minutes == 0 {
		if err = os.Remove(path); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		err = config.WriteFileAtomic(path, []byte(strconv.Itoa(minutes)+"\n"), 0o600)
	}
	if err != nil {
		return err
	}
	quietLogger().Info("host mode: readmission time set", "minutes", minutes)
	hostMu.Lock()
	run := hostRun
	hostMu.Unlock()
	if run != nil {
		run.refreshReadmit(time.Now())
		run.poke()
	} else {
		notifyHost(nil)
	}
	return nil
}

// HostReadmitMinutes is the readmission time SetHostReadmit set: minutes,
// or ReadmitAlways.
func HostReadmitMinutes() int {
	d, err := configDir()
	if err != nil {
		return int(ReadmitWindow / time.Minute)
	}
	b, err := os.ReadFile(filepath.Join(d, hostReadmitFile))
	if err != nil {
		return int(ReadmitWindow / time.Minute)
	}
	m, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || m == 0 || (m != ReadmitAlways && (m < 0 || m > maxReadmitMinutes)) {
		return int(ReadmitWindow / time.Minute)
	}
	return m
}

// readmitWindow is HostReadmitMinutes as a duration; 0 for ReadmitAlways.
func readmitWindow() time.Duration {
	m := HostReadmitMinutes()
	if m == ReadmitAlways {
		return 0
	}
	return time.Duration(m) * time.Minute
}

// hostSeenFile remembers the devices that asked to connect before, by key
// fingerprint, for the "new device" mark of a request.
const hostSeenFile = "host-seen.json"

// maxSeen bounds the remembered devices.
const maxSeen = 256

var seenMu sync.Mutex

// markSeen records identity and reports whether it was new.
func markSeen(identity string) bool {
	seenMu.Lock()
	defer seenMu.Unlock()
	d, err := configDir()
	if err != nil {
		return true
	}
	path := filepath.Join(d, hostSeenFile)
	seen := map[string]int64{}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &seen)
	}
	_, known := seen[identity]
	seen[identity] = time.Now().Unix()
	if len(seen) > maxSeen {
		type kv struct {
			k string
			t int64
		}
		all := make([]kv, 0, len(seen))
		for k, t := range seen {
			all = append(all, kv{k, t})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].t > all[j].t })
		seen = map[string]int64{}
		for _, e := range all[:maxSeen] {
			seen[e.k] = e.t
		}
	}
	if b, err := json.Marshal(seen); err == nil {
		if err := config.WriteFileAtomic(path, b, 0o600); err != nil {
			slog.Debug("mobile: could not save the seen devices", "err", err)
		}
	}
	return !known
}
