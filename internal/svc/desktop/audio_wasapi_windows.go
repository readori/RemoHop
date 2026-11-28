package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// WASAPI loopback capture of the default output, without cgo.
//
// The few COM interfaces this needs (IMMDeviceEnumerator, IMMDevice,
// IPropertyStore, IAudioClient, IAudioCaptureClient) are called through
// their vtables with syscall.SyscallN: a COM object is a pointer to a
// pointer to a table of functions, in the order the interface declares
// them, each taking the object as its first argument. Only the methods
// below are used; the indexes are their positions in the Windows SDK
// headers (mmdeviceapi.h, audioclient.h, propsys.h), counting the three
// IUnknown methods first.
//
// Everything runs on one OS thread (runtime.LockOSThread), initialized
// for COM in the multithreaded apartment. The capture is polled every few
// milliseconds rather than event driven, which works the same on every
// Windows 10 and 11 version and needs no callback into Go.

var (
	clsidMMDeviceEnumerator = windows.GUID{Data1: 0xBCDE0395, Data2: 0xE52F, Data3: 0x467C, Data4: [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator  = windows.GUID{Data1: 0xA95664D2, Data2: 0x9614, Data3: 0x4F35, Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidIAudioClient         = windows.GUID{Data1: 0x1CB9AD4C, Data2: 0xDBFA, Data3: 0x4C32, Data4: [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidIAudioCaptureClient  = windows.GUID{Data1: 0xC8ADBD64, Data2: 0xE71E, Data3: 0x48A0, Data4: [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
	// PKEY_Device_FriendlyName.
	pkeyDeviceFriendlyName = propertyKey{fmtid: windows.GUID{Data1: 0xA45C254E, Data2: 0xDF1C, Data3: 0x4EFD, Data4: [8]byte{0x80, 0x20, 0x67, 0xD1, 0x46, 0xA8, 0x50, 0xE0}}, pid: 14}
)

type propertyKey struct {
	fmtid windows.GUID
	pid   uint32
}

// propVariant is a PROPVARIANT: a type tag, padding, and a value as wide
// as two pointers.
type propVariant struct {
	vt        uint16
	_, _, _   uint16
	val, val2 uintptr
}

const vtLPWSTR = 31

// Vtable indexes.
const (
	iunknownRelease = 2

	enumGetDefaultAudioEndpoint = 4

	deviceActivate          = 3
	deviceOpenPropertyStore = 4
	deviceGetID             = 5

	propStoreGetValue = 5

	clientInitialize   = 3
	clientGetMixFormat = 8
	clientStart        = 10
	clientStop         = 11
	clientGetService   = 14

	captureGetBuffer         = 3
	captureReleaseBuffer     = 4
	captureGetNextPacketSize = 5
)

const (
	clsctxAll   = 0x17
	eRender     = 0
	eConsole    = 0
	stgmRead    = 0
	shareShared = 0

	streamLoopback          = 0x00020000
	streamSrcDefaultQuality = 0x08000000
	streamAutoConvertPCM    = 0x80000000

	bufferDiscontinuity  = 0x1
	bufferSilent         = 0x2
	bufferTimestampError = 0x4

	// The capture buffer: 200 ms, so that a late poll loses nothing.
	wasapiBuffer = 200 * time.Millisecond
)

// HRESULTs this code tells apart.
const (
	hrBufferEmpty        = 0x08890001 // AUDCLNT_S_BUFFER_EMPTY
	hrDeviceInvalidated  = 0x88890004 // AUDCLNT_E_DEVICE_INVALIDATED
	hrUnsupportedFormat  = 0x88890008 // AUDCLNT_E_UNSUPPORTED_FORMAT
	hrDeviceInUse        = 0x8889000A // AUDCLNT_E_DEVICE_IN_USE
	hrServiceNotRunning  = 0x88890010 // AUDCLNT_E_SERVICE_NOT_RUNNING
	hrResourcesInvalid   = 0x88890026 // AUDCLNT_E_RESOURCES_INVALIDATED
	hrNotFound           = 0x80070490 // E_NOTFOUND
	hrAccessDenied       = 0x80070005 // E_ACCESSDENIED
	hrSFalse             = 0x00000001 // S_FALSE
	hrRPCChangedMode     = 0x80010106 // RPC_E_CHANGED_MODE
	hrClassNotRegistered = 0x80040154 // REGDB_E_CLASSNOTREG
	hrNoInterface        = 0x80004002 // E_NOINTERFACE
	hrEndpointCreate     = 0x8889000F // AUDCLNT_E_ENDPOINT_CREATE_FAILED
)

// hresultError is a failed COM call.
type hresultError struct {
	op string
	hr uint32
}

func (e *hresultError) Error() string {
	var why string
	switch e.hr {
	case hrNotFound:
		why = "this machine has no active audio output device (speakers or headphones)"
	case hrDeviceInUse:
		why = "an application is using the audio output in exclusive mode"
	case hrDeviceInvalidated, hrResourcesInvalid:
		why = "the audio output device went away or changed"
	case hrServiceNotRunning:
		why = "the Windows Audio service is not running"
	case hrUnsupportedFormat:
		why = "the audio output does not accept this format"
	case hrAccessDenied:
		why = "access denied"
	case hrClassNotRegistered, hrNoInterface:
		why = "WASAPI is not available"
	default:
		why = fmt.Sprintf("HRESULT %#08x", e.hr)
	}
	return "WASAPI " + e.op + ": " + why
}

func hrFailed(r uintptr) bool { return int32(uint32(r)) < 0 }

func hrErr(op string, r uintptr) error {
	if !hrFailed(r) {
		return nil
	}
	err := &hresultError{op: op, hr: uint32(r)}
	switch err.hr {
	case hrDeviceInUse, hrDeviceInvalidated, hrResourcesInvalid, hrEndpointCreate:
		// Passing states: the device may be free or back in a moment.
		return transientError{err}
	}
	return err
}

// comCall calls method idx of the COM object obj.
func comCall(obj unsafe.Pointer, idx int, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(obj)}, args...)...)
	return r
}

func comRelease(obj *unsafe.Pointer) {
	if *obj != nil {
		comCall(*obj, iunknownRelease)
		*obj = nil
	}
}

// refTime passes a REFERENCE_TIME (an int64 of 100 ns units): one
// argument on 64-bit Windows, two (low, high) on 32-bit.
func refTime(d time.Duration) []uintptr {
	v := int64(d / 100)
	if unsafe.Sizeof(uintptr(0)) == 8 {
		return []uintptr{uintptr(v)}
	}
	return []uintptr{uintptr(uint32(v)), uintptr(uint32(uint64(v) >> 32))}
}

var (
	modole32             = windows.NewLazySystemDLL("ole32.dll")
	procCoCreateInstance = modole32.NewProc("CoCreateInstance")
	procPropVariantClear = modole32.NewProc("PropVariantClear")
	modkernel32          = windows.NewLazySystemDLL("kernel32.dll")
	procQPC              = modkernel32.NewProc("QueryPerformanceCounter")
	procQPF              = modkernel32.NewProc("QueryPerformanceFrequency")
)

var qpcFreq = sync.OnceValue(func() int64 {
	var f int64
	procQPF.Call(uintptr(unsafe.Pointer(&f)))
	if f <= 0 {
		f = 1
	}
	return f
})

// qpcNow is the performance counter as a duration: the clock WASAPI stamps
// its packets with (in 100 ns units, converted the same way).
func qpcNow() time.Duration {
	var c int64
	procQPC.Call(uintptr(unsafe.Pointer(&c)))
	f := qpcFreq()
	return time.Duration(c/f)*time.Second + time.Duration((c%f)*int64(time.Second)/f)
}

// withCOM runs f on a locked OS thread initialized for COM.
func withCOM(f func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED)
	var en syscall.Errno
	switch {
	case err == nil, errors.As(err, &en) && uint32(en) == hrSFalse:
		defer windows.CoUninitialize()
	case errors.As(err, &en) && uint32(en) == hrRPCChangedMode:
		// The thread already has another apartment; COM works there too.
	default:
		return fmt.Errorf("WASAPI: initialize COM: %w", err)
	}
	return f()
}

// defaultRender returns the enumerator and the default output device.
func defaultRender() (enum, dev unsafe.Pointer, err error) {
	r, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enum)))
	if err := hrErr("create the device enumerator", r); err != nil {
		return nil, nil, err
	}
	if dev, err = enumDefault(enum); err != nil {
		comRelease(&enum)
		return nil, nil, err
	}
	return enum, dev, nil
}

func enumDefault(enum unsafe.Pointer) (dev unsafe.Pointer, err error) {
	r := comCall(enum, enumGetDefaultAudioEndpoint, eRender, eConsole, uintptr(unsafe.Pointer(&dev)))
	if err := hrErr("find the default output", r); err != nil {
		return nil, err
	}
	return dev, nil
}

func deviceID(dev unsafe.Pointer) (string, error) {
	var p *uint16
	r := comCall(dev, deviceGetID, uintptr(unsafe.Pointer(&p)))
	if err := hrErr("read the device ID", r); err != nil {
		return "", err
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(p))
	return windows.UTF16PtrToString(p), nil
}

// deviceName is the device's friendly name ("Speakers (Realtek(R)
// Audio)"), or "" when it cannot be read.
func deviceName(dev unsafe.Pointer) string {
	var store unsafe.Pointer
	if hrFailed(comCall(dev, deviceOpenPropertyStore, stgmRead, uintptr(unsafe.Pointer(&store)))) {
		return ""
	}
	defer comRelease(&store)
	var pv propVariant
	if hrFailed(comCall(store, propStoreGetValue, uintptr(unsafe.Pointer(&pkeyDeviceFriendlyName)), uintptr(unsafe.Pointer(&pv)))) {
		return ""
	}
	defer procPropVariantClear.Call(uintptr(unsafe.Pointer(&pv)))
	if pv.vt != vtLPWSTR || pv.val == 0 {
		return ""
	}
	return windows.UTF16PtrToString(*(**uint16)(unsafe.Pointer(&pv.val)))
}

// wasapiDefaultName is the default output's name, for the source list.
func wasapiDefaultName() (name string) {
	withCOM(func() error {
		enum, dev, err := defaultRender()
		if err != nil {
			return err
		}
		name = deviceName(dev)
		comRelease(&dev)
		comRelease(&enum)
		return nil
	})
	return name
}

// wasapiAutoConvert asks Windows to deliver 48 kHz stereo float itself
// (AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM) before falling back to the mix
// format and converting here. The end-to-end test switches it to try both.
var wasapiAutoConvert = true

// wasapiLoopback is an open loopback capture (a loopbackDevice). All its
// methods must be called on the thread that opened it.
type wasapiLoopback struct {
	enum, dev, client, capture unsafe.Pointer
	id, desc                   string
	fmt                        pcmFormat
	frameBytes                 int
	scratch                    []byte
}

// openWASAPILoopback opens the loopback of the default output and starts
// it.
func openWASAPILoopback() (loopbackDevice, error) {
	w := &wasapiLoopback{}
	if err := w.open(); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

func (w *wasapiLoopback) open() error {
	var err error
	if w.enum, w.dev, err = defaultRender(); err != nil {
		return err
	}
	if w.id, err = deviceID(w.dev); err != nil {
		return err
	}
	w.desc = deviceName(w.dev)
	if w.desc == "" {
		w.desc = "default output"
	}
	if err := w.activate(); err != nil {
		return err
	}
	var mix *byte
	r := comCall(w.client, clientGetMixFormat, uintptr(unsafe.Pointer(&mix)))
	if err := hrErr("read the mix format", r); err != nil {
		return err
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(mix))
	// A WAVEFORMATEX is 18 bytes followed by cbSize more.
	size := 18 + int(*(*uint16)(unsafe.Add(unsafe.Pointer(mix), 16)))
	mixFormat, perr := parseWaveFormat(unsafe.Slice(mix, size))

	initialize := func(format unsafe.Pointer, flags uintptr) uintptr {
		args := []uintptr{shareShared, flags}
		args = append(args, refTime(wasapiBuffer)...)
		args = append(args, refTime(0)...)
		args = append(args, uintptr(format), 0)
		return comCall(w.client, clientInitialize, args...)
	}
	if wasapiAutoConvert {
		want := loopbackOut.waveFormatExtensible()
		r = initialize(unsafe.Pointer(&want[0]), streamLoopback|streamAutoConvertPCM|streamSrcDefaultQuality)
		runtime.KeepAlive(want)
		if !hrFailed(r) {
			w.fmt = loopbackOut
		} else if err := hrErr("start the loopback", r); errors.As(err, new(transientError)) {
			return err
		} else {
			// Windows would not convert: use a fresh client with the
			// mix format.
			comRelease(&w.client)
			if err := w.activate(); err != nil {
				return err
			}
		}
	}
	if w.fmt.rate == 0 {
		if perr != nil {
			return fmt.Errorf("WASAPI: the output's mix format: %w", perr)
		}
		if err := hrErr("start the loopback", initialize(unsafe.Pointer(mix), streamLoopback)); err != nil {
			return err
		}
		w.fmt = mixFormat
	}
	w.frameBytes = w.fmt.frameBytes()
	r = comCall(w.client, clientGetService, uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&w.capture)))
	if err := hrErr("get the capture client", r); err != nil {
		return err
	}
	return hrErr("start the capture", comCall(w.client, clientStart))
}

func (w *wasapiLoopback) activate() error {
	r := comCall(w.dev, deviceActivate, uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&w.client)))
	return hrErr("open the output device", r)
}

func (w *wasapiLoopback) name() string      { return w.desc }
func (w *wasapiLoopback) format() pcmFormat { return w.fmt }

func (w *wasapiLoopback) read(buf []loopbackPacket) ([]loopbackPacket, error) {
	type span struct{ off, n int }
	var spans []span
	w.scratch = w.scratch[:0]
	start := len(buf)
	for {
		var n uint32
		if err := hrErr("read the capture", comCall(w.capture, captureGetNextPacketSize, uintptr(unsafe.Pointer(&n)))); err != nil {
			return buf, err
		}
		if n == 0 {
			break
		}
		var (
			data          *byte
			frames, flags uint32
			pos, qpc      uint64
		)
		r := comCall(w.capture, captureGetBuffer, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)),
			uintptr(unsafe.Pointer(&flags)), uintptr(unsafe.Pointer(&pos)), uintptr(unsafe.Pointer(&qpc)))
		if uint32(r) == hrBufferEmpty {
			break
		}
		if err := hrErr("read the capture", r); err != nil {
			return buf, err
		}
		p := loopbackPacket{frames: int(frames), pos: pos, discontinuity: flags&bufferDiscontinuity != 0}
		if flags&bufferTimestampError == 0 {
			p.at = time.Duration(qpc) * 100
		}
		sp := span{-1, 0}
		if flags&bufferSilent == 0 && frames > 0 && data != nil {
			sp = span{len(w.scratch), int(frames) * w.frameBytes}
			w.scratch = append(w.scratch, unsafe.Slice(data, sp.n)...)
		}
		comCall(w.capture, captureReleaseBuffer, uintptr(frames))
		buf = append(buf, p)
		spans = append(spans, sp)
	}
	// The scratch buffer may have moved while it grew: point into it now.
	for i, sp := range spans {
		if sp.off >= 0 {
			buf[start+i].data = w.scratch[sp.off : sp.off+sp.n]
		}
	}
	return buf, nil
}

func (w *wasapiLoopback) changed() bool {
	dev, err := enumDefault(w.enum)
	if err != nil {
		return true
	}
	defer comRelease(&dev)
	id, err := deviceID(dev)
	return err != nil || id != w.id
}

func (w *wasapiLoopback) close() {
	if w.client != nil && w.capture != nil {
		comCall(w.client, clientStop)
	}
	comRelease(&w.capture)
	comRelease(&w.client)
	comRelease(&w.dev)
	comRelease(&w.enum)
}

// wasapiFeed is the audioSource feed of the WASAPI loopback.
func wasapiFeed(ctx context.Context, out io.Writer) error {
	return withCOM(func() error {
		return runLoopback(ctx, loopbackEnv{open: openWASAPILoopback, now: qpcNow, sleep: sleepCtx}, out)
	})
}
