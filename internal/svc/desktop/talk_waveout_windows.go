package desktop

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

// waveOut on the default output (WAVE_MAPPER), without cgo: the waveDevice
// of talk_windows.go. Buffers are polled for WHDR_DONE rather than
// signalled by a callback, as the WASAPI capture is (audio_wasapi_windows.go).
// The headers and the sound they point at are Go memory, which the
// collector does not move; waveOut keeps a pointer to them while they play,
// so the device holds them (hdrs, data) until close has reset it.

var (
	winmm                      = windows.NewLazySystemDLL("winmm.dll")
	procWaveOutOpen            = winmm.NewProc("waveOutOpen")
	procWaveOutClose           = winmm.NewProc("waveOutClose")
	procWaveOutPrepareHeader   = winmm.NewProc("waveOutPrepareHeader")
	procWaveOutUnprepareHeader = winmm.NewProc("waveOutUnprepareHeader")
	procWaveOutWrite           = winmm.NewProc("waveOutWrite")
	procWaveOutReset           = winmm.NewProc("waveOutReset")
)

const (
	waveMapper   = 0xFFFFFFFF // WAVE_MAPPER: the default output
	callbackNull = 0
	whdrDone     = 0x1
	whdrPrepared = 0x2
)

// waveFormatEx is WAVEFORMATEX; its fields fall at the same offsets as in
// the C declaration.
type waveFormatEx struct {
	formatTag      uint16
	channels       uint16
	samplesPerSec  uint32
	avgBytesPerSec uint32
	blockAlign     uint16
	bitsPerSample  uint16
	size           uint16
}

// waveHdr is WAVEHDR.
type waveHdr struct {
	data     uintptr
	length   uint32
	recorded uint32
	user     uintptr
	flags    uint32
	loops    uint32
	next     uintptr
	reserved uintptr
}

type waveOut struct {
	h      uintptr
	hdrs   []*waveHdr
	data   [][]byte
	queued []bool
}

func mmErr(what string, r uintptr) error {
	if r == 0 {
		return nil
	}
	return fmt.Errorf("waveOut: %s failed (MMRESULT %d)", what, r)
}

// openWaveOut opens the default output for 16-bit PCM at 48 kHz with
// slots buffers of size bytes.
func openWaveOut(channels, slots, size int) (*waveOut, error) {
	if err := procWaveOutOpen.Find(); err != nil {
		return nil, fmt.Errorf("waveOut: %w", err)
	}
	f := waveFormatEx{formatTag: waveFormatPCM, channels: uint16(channels), samplesPerSec: audioSampleRate,
		blockAlign: uint16(2 * channels), bitsPerSample: 16}
	f.avgBytesPerSec = f.samplesPerSec * uint32(f.blockAlign)
	w := &waveOut{hdrs: make([]*waveHdr, slots), data: make([][]byte, slots), queued: make([]bool, slots)}
	r, _, _ := procWaveOutOpen.Call(uintptr(unsafe.Pointer(&w.h)), waveMapper, uintptr(unsafe.Pointer(&f)), 0, 0, callbackNull)
	if err := mmErr("opening the default output", r); err != nil {
		return nil, fmt.Errorf("%w; is there an enabled output device (Sound settings > Output) and is the Windows Audio service running?", err)
	}
	for i := range w.hdrs {
		w.hdrs[i] = new(waveHdr)
		w.data[i] = make([]byte, size)
	}
	return w, nil
}

func (w *waveOut) call(p *windows.LazyProc, i int) uintptr {
	r, _, _ := p.Call(w.h, uintptr(unsafe.Pointer(w.hdrs[i])), unsafe.Sizeof(waveHdr{}))
	return r
}

func (w *waveOut) idle(i int) bool {
	return !w.queued[i] || atomic.LoadUint32(&w.hdrs[i].flags)&whdrDone != 0
}

func (w *waveOut) submit(i int, buf []byte) error {
	h := w.hdrs[i]
	if atomic.LoadUint32(&h.flags)&whdrPrepared != 0 {
		if err := mmErr("releasing a buffer", w.call(procWaveOutUnprepareHeader, i)); err != nil {
			return err
		}
	}
	n := copy(w.data[i], buf)
	*h = waveHdr{data: uintptr(unsafe.Pointer(&w.data[i][0])), length: uint32(n)}
	if err := mmErr("preparing a buffer", w.call(procWaveOutPrepareHeader, i)); err != nil {
		return err
	}
	if err := mmErr("playing a buffer", w.call(procWaveOutWrite, i)); err != nil {
		w.call(procWaveOutUnprepareHeader, i)
		return err
	}
	w.queued[i] = true
	return nil
}

// close stops playing at once and frees the device.
func (w *waveOut) close() {
	procWaveOutReset.Call(w.h)
	for i, h := range w.hdrs {
		if atomic.LoadUint32(&h.flags)&whdrPrepared != 0 {
			w.call(procWaveOutUnprepareHeader, i)
		}
	}
	procWaveOutClose.Call(w.h)
	runtime.KeepAlive(w)
}
