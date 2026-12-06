package desktop

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// ScreenCaptureKit through purego (docs/design/macos-screencapturekit.md).
//
// The host is built with CGO_ENABLED=0, so SCK is driven through purego's
// objc package, in the host process. Two rules come from purego:
//
//   - Every method of a registered class takes one of purego's callback
//     slots, which are limited and never freed, so the output class
//     (RemoHopSCKOutput, both SCStreamOutput and SCStreamDelegate) is
//     registered once per process. Blocks take a slot per function type
//     only (purego's block cache), so each call that takes a completion
//     block makes one of its own, with its own result channel: an answer
//     that comes after its call gave up goes nowhere.
//   - The output callbacks run on dispatch threads. They find their stream
//     in sckStreams by the SCStream pointer, copy what they need out of the
//     sample buffer and return; nothing is kept after they return.

// sckHandler receives what one SCStream delivers.
type sckHandler interface {
	// sample is called on the stream's dispatch queue for each sample
	// buffer of the given output type (sckOutputScreen or
	// sckOutputAudio). The buffer is valid only during the call.
	sample(sbuf uintptr, typ int)
	// stopped is called when SCK stopped the stream by itself (the
	// display went away, the permission was withdrawn, ...).
	stopped(err error)
}

// SCStreamOutputType values.
const (
	sckOutputScreen = 0
	sckOutputAudio  = 1
)

// sckAnswer is how long SCK may take to answer a call.
const sckAnswer = 10 * time.Second

type sckCMTime struct {
	Value     int64
	Timescale int32
	Flags     uint32
	Epoch     int64
}

type sckASBD struct {
	SampleRate       float64
	FormatID         uint32
	FormatFlags      uint32
	BytesPerPacket   uint32
	FramesPerPacket  uint32
	BytesPerFrame    uint32
	ChannelsPerFrame uint32
	BitsPerChannel   uint32
	Reserved         uint32
}

// sckBufferList is an AudioBufferList with room for two buffers (planar
// stereo).
type sckBufferList struct {
	N   uint32
	_   uint32
	Buf [2]sckAudioBuffer
}

type sckAudioBuffer struct {
	Channels uint32
	Size     uint32
	Data     *float32
}

// Audio format flags (CoreAudioBaseTypes.h).
const (
	kAudioFormatLinearPCM          = 0x6c70636d // 'lpcm'
	kAudioFormatFlagIsFloat        = 1 << 0
	kAudioFormatFlagIsBigEndian    = 1 << 1
	kAudioFormatFlagIsNonInterleav = 1 << 5
	// kCMSampleBufferFlag_AudioBufferList_Assure16ByteAlignment
	sckAssure16ByteAlignment = 1
)

var (
	sckOnce sync.Once
	sckErr  error

	sckOutputClass objc.Class
	// The dispatch queues the outputs run on, made once: serial, one for
	// the pictures and one for the sound of every stream.
	sckScreenDispatch, sckAudioDispatch uintptr

	sckMu      sync.Mutex
	sckStreams = map[objc.ID]sckHandler{}
	// sckEnded holds the streams SCK stopped by itself (didStopWithError):
	// stopping them again would wait for an answer that never comes.
	sckEnded = map[objc.ID]bool{}
	// sckDisplays is the display each stream captures (0: the first).
	sckDisplays = map[objc.ID]uint32{}

	// sckFilterMu orders the streams' filters: a stream starts with the
	// exclusion that holds when it starts, and sckSetExcluded changes every
	// stream that has started, so none is missed. sckExcluded is the
	// process whose windows no capture shows (the privacy cover), 0 for
	// none; it is read and written under both locks.
	sckFilterMu sync.Mutex
	sckExcluded int

	sckCMSampleBufferGetNumSamples      func(uintptr) int64
	sckCMSampleBufferGetFormatDesc      func(uintptr) uintptr
	sckCMAudioFormatDescriptionGetASBD  func(uintptr) *sckASBD
	sckCMSampleBufferGetAudioBufferList func(sbuf uintptr, sizeNeeded *uintptr, abl *sckBufferList, ablSize uintptr, a1, a2 uintptr, flags uint32, block *uintptr) int32
	sckCMSampleBufferGetImageBuffer     func(uintptr) uintptr
	sckCFRelease                        func(uintptr)
	sckDispatchQueueCreate              func(label string, attr uintptr) uintptr
	sckAutoreleasePoolPush              func() uintptr
	sckAutoreleasePoolPop               func(uintptr)
	sckCVLock                           func(pb uintptr, flags uint64) int32
	sckCVUnlock                         func(pb uintptr, flags uint64) int32
	sckCVPlaneCount                     func(pb uintptr) uintptr
	sckCVPlaneWidth                     func(pb, plane uintptr) uintptr
	sckCVPlaneHeight                    func(pb, plane uintptr) uintptr
	sckCVPlaneBytesPerRow               func(pb, plane uintptr) uintptr
	sckCVPlaneBase                      func(pb, plane uintptr) unsafe.Pointer
)

type sckContent struct {
	content objc.ID // retained; the caller releases it
	err     error
}

// sckLoad loads ScreenCaptureKit and registers the output class, once.
// It fails on macOS before 12.3, which has no ScreenCaptureKit.
func sckLoad() error {
	sckOnce.Do(func() { sckErr = sckLoadOnce() })
	return sckErr
}

func sckLoadOnce() error {
	libs := map[string]string{
		"foundation": "/System/Library/Frameworks/Foundation.framework/Foundation",
		"sck":        "/System/Library/Frameworks/ScreenCaptureKit.framework/ScreenCaptureKit",
		"cm":         "/System/Library/Frameworks/CoreMedia.framework/CoreMedia",
		"cf":         "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation",
		"cv":         "/System/Library/Frameworks/CoreVideo.framework/CoreVideo",
		"objc":       "/usr/lib/libobjc.A.dylib",
		"system":     "/usr/lib/libSystem.B.dylib",
	}
	h := map[string]uintptr{}
	for k, path := range libs {
		lib, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return fmt.Errorf("ScreenCaptureKit is not available (macOS 12.3 or later): load %s: %w", path, err)
		}
		h[k] = lib
	}
	for _, f := range []struct {
		lib, name string
		fptr      any
	}{
		{"cm", "CMSampleBufferGetNumSamples", &sckCMSampleBufferGetNumSamples},
		{"cm", "CMSampleBufferGetFormatDescription", &sckCMSampleBufferGetFormatDesc},
		{"cm", "CMAudioFormatDescriptionGetStreamBasicDescription", &sckCMAudioFormatDescriptionGetASBD},
		{"cm", "CMSampleBufferGetAudioBufferListWithRetainedBlockBuffer", &sckCMSampleBufferGetAudioBufferList},
		{"cm", "CMSampleBufferGetImageBuffer", &sckCMSampleBufferGetImageBuffer},
		{"cf", "CFRelease", &sckCFRelease},
		{"system", "dispatch_queue_create", &sckDispatchQueueCreate},
		{"objc", "objc_autoreleasePoolPush", &sckAutoreleasePoolPush},
		{"objc", "objc_autoreleasePoolPop", &sckAutoreleasePoolPop},
		{"cv", "CVPixelBufferLockBaseAddress", &sckCVLock},
		{"cv", "CVPixelBufferUnlockBaseAddress", &sckCVUnlock},
		{"cv", "CVPixelBufferGetPlaneCount", &sckCVPlaneCount},
		{"cv", "CVPixelBufferGetWidthOfPlane", &sckCVPlaneWidth},
		{"cv", "CVPixelBufferGetHeightOfPlane", &sckCVPlaneHeight},
		{"cv", "CVPixelBufferGetBytesPerRowOfPlane", &sckCVPlaneBytesPerRow},
		{"cv", "CVPixelBufferGetBaseAddressOfPlane", &sckCVPlaneBase},
	} {
		sym, err := purego.Dlsym(h[f.lib], f.name)
		if err != nil {
			return fmt.Errorf("macOS symbol %s: %w", f.name, err)
		}
		purego.RegisterFunc(f.fptr, sym)
	}
	for _, c := range []string{"SCShareableContent", "SCContentFilter", "SCStreamConfiguration", "SCStream"} {
		if objc.GetClass(c) == 0 {
			return fmt.Errorf("ScreenCaptureKit has no %s", c)
		}
	}
	// The protocols may be missing from the runtime (they are Swift-only
	// on some versions); SCK needs only the two methods.
	var protos []*objc.Protocol
	for _, n := range []string{"SCStreamOutput", "SCStreamDelegate"} {
		if p := objc.GetProtocol(n); p != nil {
			protos = append(protos, p)
		}
	}
	cls, err := objc.RegisterClass("RemoHopSCKOutput", objc.GetClass("NSObject"), protos, nil, []objc.MethodDef{
		{Cmd: objc.RegisterName("stream:didOutputSampleBuffer:ofType:"), Fn: func(self objc.ID, cmd objc.SEL, stream objc.ID, sbuf uintptr, typ int) {
			sckMu.Lock()
			hd := sckStreams[stream]
			sckMu.Unlock()
			if hd != nil {
				hd.sample(sbuf, typ)
			}
		}},
		{Cmd: objc.RegisterName("stream:didStopWithError:"), Fn: func(self objc.ID, cmd objc.SEL, stream objc.ID, e objc.ID) {
			sckMu.Lock()
			hd := sckStreams[stream]
			if hd != nil {
				sckEnded[stream] = true
			}
			sckMu.Unlock()
			if hd != nil {
				msg := sckErrText(e)
				if msg == "" {
					msg = "ScreenCaptureKit stopped the capture"
				}
				hd.stopped(errors.New(msg))
			}
		}},
	})
	if err != nil {
		return fmt.Errorf("register the ScreenCaptureKit output class: %w", err)
	}
	sckOutputClass = cls
	sckScreenDispatch = sckDispatchQueueCreate("com.remohop.sck.screen", 0)
	sckAudioDispatch = sckDispatchQueueCreate("com.remohop.sck.audio", 0)
	return nil
}

// sckErrText is an NSError's localized description.
func sckErrText(e objc.ID) string {
	if e == 0 {
		return ""
	}
	return sckGoString(e.Send(objc.RegisterName("localizedDescription")))
}

func sckGoString(s objc.ID) string {
	if s == 0 {
		return ""
	}
	p := objc.Send[*byte](s, objc.RegisterName("UTF8String"))
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

// sckShareableContent returns the shareable content (retained: release
// it), or why SCK refused (no Screen Recording permission, ...).
func sckShareableContent() (objc.ID, error) {
	// A block per call (purego makes the callback once per function
	// type, not per block), so an answer that comes after its call gave up
	// can never be taken for the answer to a later one.
	var mu sync.Mutex
	gaveUp := false
	ch := make(chan sckContent, 1)
	blk := objc.NewBlock(func(_ objc.Block, content objc.ID, e objc.ID) {
		var err error
		if content == 0 {
			err = errors.New(sckErrText(e))
		}
		mu.Lock()
		defer mu.Unlock()
		if gaveUp {
			return
		}
		if content != 0 {
			content.Send(objc.RegisterName("retain"))
		}
		ch <- sckContent{content, err}
	})
	defer blk.Release()
	objc.ID(objc.GetClass("SCShareableContent")).Send(objc.RegisterName("getShareableContentWithCompletionHandler:"), blk)
	select {
	case r := <-ch:
		if r.err != nil {
			return 0, fmt.Errorf("ScreenCaptureKit: %w", r.err)
		}
		return r.content, nil
	case <-time.After(sckAnswer):
		mu.Lock()
		gaveUp = true
		mu.Unlock()
		// An answer that came in between is released here.
		select {
		case r := <-ch:
			if r.content != 0 {
				r.content.Send(objc.RegisterName("release"))
			}
		default:
		}
		return 0, errors.New("ScreenCaptureKit: no list of displays within 10 s")
	}
}

// errSCKNoAnswer is a completion handler that did not answer in time.
var errSCKNoAnswer = errors.New("ScreenCaptureKit did not answer within 10 s")

// sckCall sends a selector that takes only a completion handler
// (startCaptureWithCompletionHandler:, stopCaptureWithCompletionHandler:)
// and waits for its answer, with a block of its own (see
// sckShareableContent).
func sckCall(stream objc.ID, sel string) error {
	ch := make(chan error, 1)
	blk := objc.NewBlock(func(_ objc.Block, e objc.ID) {
		var err error
		if e != 0 {
			err = errors.New(sckErrText(e))
		}
		select {
		case ch <- err:
		default:
		}
	})
	defer blk.Release()
	stream.Send(objc.RegisterName(sel), blk)
	select {
	case err := <-ch:
		return err
	case <-time.After(sckAnswer):
		return fmt.Errorf("%s: %w", sel, errSCKNoAnswer)
	}
}

// sckOutput is the one instance of the output class.
var (
	sckOutputOnce sync.Once
	sckOutputObj  objc.ID
)

func sckOutput() objc.ID {
	sckOutputOnce.Do(func() { sckOutputObj = objc.ID(sckOutputClass).Send(objc.RegisterName("new")) })
	return sckOutputObj
}

// sckStreamConfig describes a stream to start.
type sckStreamConfig struct {
	display uint32 // CGDirectDisplayID; 0 for the first display
	width   int
	height  int
	fps     int
	cursor  bool
	// audio adds the system sound (48 kHz stereo, without the host's own).
	audio bool
}

// sckStream is a running SCStream.
type sckStream struct {
	stream objc.ID
}

// sckStart makes and starts a stream whose output goes to hd.
func sckStart(c sckStreamConfig, hd sckHandler) (*sckStream, error) {
	if err := sckLoad(); err != nil {
		return nil, err
	}
	// The autorelease pool must be popped on the thread that pushed it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := sckAutoreleasePoolPush()
	defer sckAutoreleasePoolPop(pool)
	sckFilterMu.Lock()
	defer sckFilterMu.Unlock()
	excluded := sckExcluded
	content, err := sckContentWith(excluded)
	if err != nil {
		return nil, err
	}
	defer content.Send(objc.RegisterName("release"))
	filter, err := sckFilter(content, c.display, excluded)
	if err != nil {
		return nil, err
	}
	defer filter.Send(objc.RegisterName("release"))
	conf := objc.ID(objc.GetClass("SCStreamConfiguration")).Send(objc.RegisterName("new"))
	defer conf.Send(objc.RegisterName("release"))
	conf.Send(objc.RegisterName("setWidth:"), uintptr(max(c.width, 2)))
	conf.Send(objc.RegisterName("setHeight:"), uintptr(max(c.height, 2)))
	conf.Send(objc.RegisterName("setMinimumFrameInterval:"), sckCMTime{Value: 1, Timescale: int32(max(c.fps, 1)), Flags: 1})
	conf.Send(objc.RegisterName("setPixelFormat:"), uint32(0x34323076)) // '420v': NV12, limited range
	// BT.709, as the hub's frames are labelled (hubColor). The value of
	// kCGDisplayStreamYCbCrMatrix_ITU_R_709_2 is this string.
	matrix := objc.ID(objc.GetClass("NSString")).Send(objc.RegisterName("stringWithUTF8String:"), "ITU_R_709_2")
	conf.Send(objc.RegisterName("setColorMatrix:"), matrix)
	conf.Send(objc.RegisterName("setShowsCursor:"), c.cursor)
	conf.Send(objc.RegisterName("setQueueDepth:"), 3)
	if c.audio {
		if !objc.Send[bool](conf, objc.RegisterName("respondsToSelector:"), objc.RegisterName("setCapturesAudio:")) {
			return nil, errors.New("this macOS cannot capture the system sound with ScreenCaptureKit (macOS 13 or later)")
		}
		conf.Send(objc.RegisterName("setCapturesAudio:"), true)
		conf.Send(objc.RegisterName("setSampleRate:"), 48000)
		conf.Send(objc.RegisterName("setChannelCount:"), 2)
		conf.Send(objc.RegisterName("setExcludesCurrentProcessAudio:"), true)
	}
	out := sckOutput()
	stream := objc.ID(objc.GetClass("SCStream")).Send(objc.RegisterName("alloc")).Send(objc.RegisterName("initWithFilter:configuration:delegate:"), filter, conf, out)
	if stream == 0 {
		return nil, errors.New("ScreenCaptureKit: cannot make a stream")
	}
	s := &sckStream{stream: stream}
	sckMu.Lock()
	sckStreams[stream] = hd
	sckDisplays[stream] = c.display
	sckMu.Unlock()
	fail := func(err error) (*sckStream, error) {
		s.release()
		return nil, err
	}
	// A screen output always: SCK complains about frames it cannot hand
	// over otherwise. A sound-only stream drops them (2x2 at 1 fps).
	var e objc.ID
	if !objc.Send[bool](stream, objc.RegisterName("addStreamOutput:type:sampleHandlerQueue:error:"), out, sckOutputScreen, sckScreenDispatch, unsafe.Pointer(&e)) {
		return fail(fmt.Errorf("ScreenCaptureKit: add the screen output: %s", sckErrText(e)))
	}
	if c.audio {
		if !objc.Send[bool](stream, objc.RegisterName("addStreamOutput:type:sampleHandlerQueue:error:"), out, sckOutputAudio, sckAudioDispatch, unsafe.Pointer(&e)) {
			return fail(fmt.Errorf("ScreenCaptureKit: add the sound output: %s", sckErrText(e)))
		}
	}
	if err := sckCall(stream, "startCaptureWithCompletionHandler:"); err != nil {
		if errors.Is(err, errSCKNoAnswer) {
			// It may still start: stop it, or nobody could, and the
			// recording indicator would stay on until the host exits.
			// stopCapture answers once the start is over either way.
			_ = sckCall(stream, "stopCaptureWithCompletionHandler:")
		}
		return fail(fmt.Errorf("ScreenCaptureKit: start: %w", err))
	}
	return s, nil
}

// stop stops the stream and lets it go. Safe to call twice.
func (s *sckStream) stop() {
	if s.stream == 0 {
		return
	}
	sckMu.Lock()
	ended := sckEnded[s.stream]
	sckMu.Unlock()
	if !ended {
		// An error means it was stopped or gone already: nothing to do.
		_ = sckCall(s.stream, "stopCaptureWithCompletionHandler:")
	}
	s.release()
}

func (s *sckStream) release() {
	if s.stream == 0 {
		return
	}
	sckMu.Lock()
	delete(sckStreams, s.stream)
	delete(sckEnded, s.stream)
	delete(sckDisplays, s.stream)
	sckMu.Unlock()
	s.stream.Send(objc.RegisterName("release"))
	s.stream = 0
}

// sckContentWith returns the shareable content (retained: release it),
// waiting until it lists the process pid when pid is not 0: a process's
// windows show up in it a moment after they were made.
func sckContentWith(pid int) (objc.ID, error) {
	deadline := time.Now().Add(3 * time.Second)
	for {
		content, err := sckShareableContent()
		if err != nil || pid == 0 || sckApp(content, pid) != 0 || processGone(pid) {
			return content, err
		}
		content.Send(objc.RegisterName("release"))
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("ScreenCaptureKit does not list process %d", pid)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// processGone reports whether no process pid exists.
func processGone(pid int) bool {
	return syscall.Kill(pid, 0) == syscall.ESRCH
}

// sckApp is content's SCRunningApplication of the process pid, or 0.
func sckApp(content objc.ID, pid int) objc.ID {
	apps := content.Send(objc.RegisterName("applications"))
	n := objc.Send[int](apps, objc.RegisterName("count"))
	for i := 0; i < n; i++ {
		a := apps.Send(objc.RegisterName("objectAtIndex:"), i)
		if objc.Send[int32](a, objc.RegisterName("processID")) == int32(pid) {
			return a
		}
	}
	return 0
}

// sckFilter makes the filter of a stream of the display id (0: the first)
// from content, leaving out the windows of the process excluded (0: none).
// The caller releases it.
func sckFilter(content objc.ID, id uint32, excluded int) (objc.ID, error) {
	displays := content.Send(objc.RegisterName("displays"))
	n := objc.Send[int](displays, objc.RegisterName("count"))
	if n == 0 {
		return 0, errors.New("ScreenCaptureKit lists no display")
	}
	display := displays.Send(objc.RegisterName("objectAtIndex:"), 0)
	if id != 0 {
		display = 0
		for i := 0; i < n; i++ {
			d := displays.Send(objc.RegisterName("objectAtIndex:"), i)
			if objc.Send[uint32](d, objc.RegisterName("displayID")) == id {
				display = d
				break
			}
		}
		if display == 0 {
			return 0, fmt.Errorf("ScreenCaptureKit does not list display %d", id)
		}
	}
	empty := objc.ID(objc.GetClass("NSArray")).Send(objc.RegisterName("array"))
	alloc := objc.ID(objc.GetClass("SCContentFilter")).Send(objc.RegisterName("alloc"))
	if excluded == 0 {
		return alloc.Send(objc.RegisterName("initWithDisplay:excludingWindows:"), display, empty), nil
	}
	app := sckApp(content, excluded)
	if app == 0 && processGone(excluded) {
		// The cover crashed and the host has not yet let go of it: it
		// has no windows to leave out.
		return alloc.Send(objc.RegisterName("initWithDisplay:excludingWindows:"), display, empty), nil
	}
	if app == 0 {
		alloc.Send(objc.RegisterName("release"))
		return 0, fmt.Errorf("ScreenCaptureKit does not list process %d", excluded)
	}
	apps := objc.ID(objc.GetClass("NSArray")).Send(objc.RegisterName("arrayWithObject:"), app)
	return alloc.Send(objc.RegisterName("initWithDisplay:excludingApplications:exceptingWindows:"), display, apps, empty), nil
}

// sckSetExcluded leaves the windows of the process pid out of every
// capture, the running ones and those started later (0: none). It returns
// once every running stream has its new filter, or with the first error.
func sckSetExcluded(pid int) error {
	if err := sckLoad(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := sckAutoreleasePoolPush()
	defer sckAutoreleasePoolPop(pool)
	sckFilterMu.Lock()
	defer sckFilterMu.Unlock()
	sckMu.Lock()
	sckExcluded = pid
	// Retained: a stream may be stopped and let go meanwhile (a picture
	// stops in the background).
	streams := map[objc.ID]uint32{}
	for st, d := range sckDisplays {
		if !sckEnded[st] {
			st.Send(objc.RegisterName("retain"))
			streams[st] = d
		}
	}
	sckMu.Unlock()
	defer func() {
		for st := range streams {
			st.Send(objc.RegisterName("release"))
		}
	}()
	if len(streams) == 0 {
		return nil
	}
	content, err := sckContentWith(pid)
	if err != nil {
		return err
	}
	defer content.Send(objc.RegisterName("release"))
	for st, d := range streams {
		filter, err := sckFilter(content, d, pid)
		if err != nil {
			return err
		}
		err = sckUpdateFilter(st, filter)
		filter.Send(objc.RegisterName("release"))
		if err != nil && sckRunning(st) {
			return fmt.Errorf("ScreenCaptureKit: change the capture: %w", err)
		}
	}
	return nil
}

// sckRunning reports whether stream is still registered and not stopped
// by SCK: an error from a stream that has gone meanwhile does not count.
func sckRunning(stream objc.ID) bool {
	sckMu.Lock()
	defer sckMu.Unlock()
	_, ok := sckStreams[stream]
	return ok && !sckEnded[stream]
}

// sckUpdateFilter gives a running stream a new filter and waits for SCK
// to take it (updateContentFilter:completionHandler:, macOS 12.3).
func sckUpdateFilter(stream, filter objc.ID) error {
	ch := make(chan error, 1)
	blk := objc.NewBlock(func(_ objc.Block, e objc.ID) {
		var err error
		if e != 0 {
			err = errors.New(sckErrText(e))
		}
		select {
		case ch <- err:
		default:
		}
	})
	defer blk.Release()
	stream.Send(objc.RegisterName("updateContentFilter:completionHandler:"), filter, blk)
	select {
	case err := <-ch:
		return err
	case <-time.After(sckAnswer):
		return errSCKNoAnswer
	}
}
