package desktop

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// VideoToolbox through purego, in the host process
// (docs/design/macos-videotoolbox.md). The host is built with
// CGO_ENABLED=0, so every call goes through purego, as ScreenCaptureKit's
// do (sck_darwin.go). Rules that come from that:
//
//   - The output callback takes one of purego's callback slots, which are
//     few and never freed: vtOutputCB is made once per process. Its
//     refcon is a small integer (never a Go pointer) that finds the
//     encoder in vtSessions; a callback for an encoder that is gone finds
//     nothing.
//   - C never holds Go memory: a frame is copied into an IOSurface pixel
//     buffer of the encoder's own pool before VT sees it (this costs the
//     copy the design keeps for its step 5; it rules out its risk 4, a
//     wrapped buffer outliving the hub's frame, and the 15-argument
//     CVPixelBufferCreateWithPlanarBytes).
//   - The callback runs on a VideoToolbox thread: it copies what it needs
//     out of the sample buffer, hands it on without blocking and returns.

type vtCMTime struct {
	Value     int64
	Timescale int32
	Flags     uint32
	Epoch     int64
}

const (
	vtCodecH264 = 0x61766331 // 'avc1'
	vtCodecHEVC = 0x68766331 // 'hvc1'

	vtPix420v = 0x34323076 // '420v': NV12, video range
	vtPixx420 = 0x78343230 // 'x420': 10-bit 4:2:0 bi-planar, video range

	vtCMTimeValid = 1

	kVTEncodeInfoFrameDropped = 1 << 1
	kVTInvalidSessionErr      = -12903

	cfNumberSInt64 = 4
	cfNumberDouble = 13 // kCFNumberDoubleType
	cfStringUTF8   = 0x08000100

	cvAttachShouldPropagate    = 1
	cvAttachShouldNotPropagate = 0
)

// vtOut is what an encoder delivers: the codec's configuration record (avcC
// or hvcC) when it changes, then each coded frame as length-prefixed NAL
// units, with the sequence number and time the frame was given with.
type vtOut struct {
	config bool
	data   []byte
	seq    int64
	ptsUS  int64
	key    bool
	// encAt is when the frame went into VT.
	encAt time.Time
	// dropped: VT dropped the frame (rate control); data is nil. force:
	// it was to be a forced key frame.
	dropped bool
	force   bool
}

// vtConfig is what a VT session is made with.
type vtConfig struct {
	hevc bool
	// srcW×srcH is the size of the frames given (the hub's), w×h the
	// stream's.
	srcW, srcH int
	w, h       int
	fps        int
	bitrate    int64
	// burst is DataRateLimits' bound: at most burstBytes in burstSecs.
	burstBytes int64
	burstSecs  float64
	gop        int
	tenBit     bool
	// lowLatency asks for low-latency rate control (which skips frames
	// after a large one).
	lowLatency bool
}

// vtRect is a crop of the source, in its pixels (zero: the whole frame).
type vtRect struct{ x, y, w, h int }

func (r vtRect) whole() bool { return r.w == 0 || r.h == 0 }

// vtFailForTest makes every session's VT encoder fail to start, at its
// real size, after the probe passed (tests of the fallback).
var vtFailForTest atomic.Bool

var (
	vtOnce sync.Once
	vtErr  error

	vtMu       sync.Mutex
	vtSessions = map[uintptr]*vtEncoder{}
	vtNextID   uintptr
	vtCallback uintptr

	// CoreFoundation
	vtCFRelease          func(uintptr)
	cfRetain             func(uintptr) uintptr
	cfNumberCreate       func(alloc uintptr, typ int, v unsafe.Pointer) uintptr
	cfDictionaryCreate   func(alloc uintptr, keys, values *uintptr, n int, kcb, vcb uintptr) uintptr
	cfDictionaryGetValue func(d, k uintptr) uintptr
	cfArrayCreate        func(alloc uintptr, values *uintptr, n int, cb uintptr) uintptr
	cfArrayGetCount      func(a uintptr) int
	cfArrayGetValueAt    func(a uintptr, i int) uintptr
	cfStringCreate       func(alloc uintptr, s string, enc uint32) uintptr
	cfDataGetBytePtr     func(d uintptr) unsafe.Pointer
	cfDataGetLength      func(d uintptr) int
	cfEqual              func(a, b uintptr) bool
	cfBooleanGetValue    func(b uintptr) bool

	// CoreMedia
	cmSampleBufferGetFormatDescription func(uintptr) uintptr
	cmSampleBufferGetDataBuffer        func(uintptr) uintptr
	cmSampleBufferGetAttachmentsArray  func(sbuf uintptr, create bool) uintptr
	cmFormatDescriptionGetExtension    func(fd, key uintptr) uintptr
	cmBlockBufferGetDataLength         func(uintptr) uintptr
	cmBlockBufferCopyDataBytes         func(bb, offset, length uintptr, dst unsafe.Pointer) int32

	// CoreVideo
	cvPixelBufferPoolCreate       func(alloc, poolAttrs, pbAttrs uintptr, out *uintptr) int32
	cvPixelBufferPoolCreatePB     func(alloc, pool uintptr, out *uintptr) int32
	cvPixelBufferLock             func(pb uintptr, flags uint64) int32
	cvPixelBufferUnlock           func(pb uintptr, flags uint64) int32
	cvPixelBufferPlaneBase        func(pb, plane uintptr) unsafe.Pointer
	cvPixelBufferPlaneBytesPerRow func(pb, plane uintptr) uintptr
	cvPixelBufferPlaneHeight      func(pb, plane uintptr) uintptr
	cvBufferSetAttachment         func(buf, key, value uintptr, mode uint32)
	cvBufferRemoveAttachment      func(buf, key uintptr)
	cvPixelBufferPoolRelease      func(uintptr)
	cvPixelBufferRelease          func(uintptr)

	// VideoToolbox
	vtCompressionSessionCreate       func(alloc uintptr, w, h int32, codec uint32, spec, srcAttrs, dataAlloc, cb, refcon uintptr, out *uintptr) int32
	vtSessionSetProperty             func(s, key, value uintptr) int32
	vtCompressionSessionPrepare      func(s uintptr) int32
	vtCompressionSessionEncodeFrame  func(s, pb uintptr, pts, dur vtCMTime, props, refcon uintptr, flags *uint32) int32
	vtCompressionSessionComplete     func(s uintptr, until vtCMTime) int32
	vtCompressionSessionInvalidate   func(s uintptr)
	vtCompressionSessionGetPool      func(s uintptr) uintptr
	vtPixelTransferSessionCreate     func(alloc uintptr, out *uintptr) int32
	vtPixelTransferSessionTransfer   func(s, src, dst uintptr) int32
	vtPixelTransferSessionInvalidate func(s uintptr)

	// Constants: CFTypeRefs read from the frameworks, and a few made here.
	vtK = map[string]uintptr{}
	// vtKeyCB, vtValCB, vtArrCB are the addresses of
	// kCFTypeDictionaryKeyCallBacks, ...ValueCallBacks and
	// kCFTypeArrayCallBacks.
	vtKeyCB, vtValCB, vtArrCB uintptr
	vtForceKey                uintptr // {ForceKeyFrame: true}, made once
	vtStrAvcC, vtStrHvcC      uintptr
)

// vtLoad loads VideoToolbox and the callback, once.
func vtLoad() error {
	vtOnce.Do(func() { vtErr = vtLoadOnce() })
	return vtErr
}

func vtLoadOnce() error {
	libs := map[string]string{
		"cf": "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation",
		"cm": "/System/Library/Frameworks/CoreMedia.framework/CoreMedia",
		"cv": "/System/Library/Frameworks/CoreVideo.framework/CoreVideo",
		"vt": "/System/Library/Frameworks/VideoToolbox.framework/VideoToolbox",
	}
	h := map[string]uintptr{}
	for k, p := range libs {
		lib, err := purego.Dlopen(p, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return fmt.Errorf("VideoToolbox is not available: load %s: %w", p, err)
		}
		h[k] = lib
	}
	for _, f := range []struct {
		lib, name string
		fptr      any
	}{
		{"cf", "CFRelease", &vtCFRelease},
		{"cf", "CFRetain", &cfRetain},
		{"cf", "CFNumberCreate", &cfNumberCreate},
		{"cf", "CFDictionaryCreate", &cfDictionaryCreate},
		{"cf", "CFDictionaryGetValue", &cfDictionaryGetValue},
		{"cf", "CFArrayCreate", &cfArrayCreate},
		{"cf", "CFArrayGetCount", &cfArrayGetCount},
		{"cf", "CFArrayGetValueAtIndex", &cfArrayGetValueAt},
		{"cf", "CFStringCreateWithCString", &cfStringCreate},
		{"cf", "CFDataGetBytePtr", &cfDataGetBytePtr},
		{"cf", "CFDataGetLength", &cfDataGetLength},
		{"cf", "CFEqual", &cfEqual},
		{"cf", "CFBooleanGetValue", &cfBooleanGetValue},
		{"cm", "CMSampleBufferGetFormatDescription", &cmSampleBufferGetFormatDescription},
		{"cm", "CMSampleBufferGetDataBuffer", &cmSampleBufferGetDataBuffer},
		{"cm", "CMSampleBufferGetSampleAttachmentsArray", &cmSampleBufferGetAttachmentsArray},
		{"cm", "CMFormatDescriptionGetExtension", &cmFormatDescriptionGetExtension},
		{"cm", "CMBlockBufferGetDataLength", &cmBlockBufferGetDataLength},
		{"cm", "CMBlockBufferCopyDataBytes", &cmBlockBufferCopyDataBytes},
		{"cv", "CVPixelBufferPoolCreate", &cvPixelBufferPoolCreate},
		{"cv", "CVPixelBufferPoolCreatePixelBuffer", &cvPixelBufferPoolCreatePB},
		{"cv", "CVPixelBufferLockBaseAddress", &cvPixelBufferLock},
		{"cv", "CVPixelBufferUnlockBaseAddress", &cvPixelBufferUnlock},
		{"cv", "CVPixelBufferGetBaseAddressOfPlane", &cvPixelBufferPlaneBase},
		{"cv", "CVPixelBufferGetBytesPerRowOfPlane", &cvPixelBufferPlaneBytesPerRow},
		{"cv", "CVPixelBufferGetHeightOfPlane", &cvPixelBufferPlaneHeight},
		{"cv", "CVBufferSetAttachment", &cvBufferSetAttachment},
		{"cv", "CVBufferRemoveAttachment", &cvBufferRemoveAttachment},
		{"cv", "CVPixelBufferPoolRelease", &cvPixelBufferPoolRelease},
		{"cv", "CVPixelBufferRelease", &cvPixelBufferRelease},
		{"vt", "VTCompressionSessionCreate", &vtCompressionSessionCreate},
		{"vt", "VTSessionSetProperty", &vtSessionSetProperty},
		{"vt", "VTCompressionSessionPrepareToEncodeFrames", &vtCompressionSessionPrepare},
		{"vt", "VTCompressionSessionEncodeFrame", &vtCompressionSessionEncodeFrame},
		{"vt", "VTCompressionSessionCompleteFrames", &vtCompressionSessionComplete},
		{"vt", "VTCompressionSessionInvalidate", &vtCompressionSessionInvalidate},
		{"vt", "VTCompressionSessionGetPixelBufferPool", &vtCompressionSessionGetPool},
		{"vt", "VTPixelTransferSessionCreate", &vtPixelTransferSessionCreate},
		{"vt", "VTPixelTransferSessionTransferImage", &vtPixelTransferSessionTransfer},
		{"vt", "VTPixelTransferSessionInvalidate", &vtPixelTransferSessionInvalidate},
	} {
		sym, err := purego.Dlsym(h[f.lib], f.name)
		if err != nil {
			return fmt.Errorf("macOS symbol %s: %w", f.name, err)
		}
		purego.RegisterFunc(f.fptr, sym)
	}
	// CFTypeRef constants: the symbol is the address of the reference.
	// Optional ones (newer macOS) may be missing.
	optional := map[string]bool{
		"kVTVideoEncoderSpecification_EnableLowLatencyRateControl": true,
		"kVTProfileLevel_H264_ConstrainedHigh_AutoLevel":           true,
		"kVTPixelTransferPropertyKey_RealTime":                     true,
		"kVTCompressionPropertyKey_MaxFrameDelayCount":             true,
	}
	for _, c := range []struct{ lib, name string }{
		{"cf", "kCFBooleanTrue"}, {"cf", "kCFBooleanFalse"},
		{"cv", "kCVPixelBufferPixelFormatTypeKey"}, {"cv", "kCVPixelBufferWidthKey"}, {"cv", "kCVPixelBufferHeightKey"},
		{"cv", "kCVPixelBufferIOSurfacePropertiesKey"},
		{"cv", "kCVImageBufferCleanApertureKey"},
		{"cv", "kCVImageBufferCleanApertureWidthKey"}, {"cv", "kCVImageBufferCleanApertureHeightKey"},
		{"cv", "kCVImageBufferCleanApertureHorizontalOffsetKey"}, {"cv", "kCVImageBufferCleanApertureVerticalOffsetKey"},
		{"cv", "kCVImageBufferColorPrimariesKey"}, {"cv", "kCVImageBufferTransferFunctionKey"}, {"cv", "kCVImageBufferYCbCrMatrixKey"},
		{"cv", "kCVImageBufferColorPrimaries_ITU_R_709_2"}, {"cv", "kCVImageBufferTransferFunction_ITU_R_709_2"}, {"cv", "kCVImageBufferYCbCrMatrix_ITU_R_709_2"},
		{"cm", "kCMFormatDescriptionExtension_SampleDescriptionExtensionAtoms"},
		{"cm", "kCMSampleAttachmentKey_NotSync"},
		{"vt", "kVTVideoEncoderSpecification_RequireHardwareAcceleratedVideoEncoder"},
		{"vt", "kVTVideoEncoderSpecification_EnableLowLatencyRateControl"},
		{"vt", "kVTCompressionPropertyKey_RealTime"},
		{"vt", "kVTCompressionPropertyKey_ProfileLevel"},
		{"vt", "kVTCompressionPropertyKey_AllowFrameReordering"},
		{"vt", "kVTCompressionPropertyKey_MaxFrameDelayCount"},
		{"vt", "kVTCompressionPropertyKey_ExpectedFrameRate"},
		{"vt", "kVTCompressionPropertyKey_MaxKeyFrameInterval"},
		{"vt", "kVTCompressionPropertyKey_AverageBitRate"},
		{"vt", "kVTCompressionPropertyKey_DataRateLimits"},
		{"vt", "kVTCompressionPropertyKey_ColorPrimaries"},
		{"vt", "kVTCompressionPropertyKey_TransferFunction"},
		{"vt", "kVTCompressionPropertyKey_YCbCrMatrix"},
		{"vt", "kVTEncodeFrameOptionKey_ForceKeyFrame"},
		{"vt", "kVTProfileLevel_H264_High_AutoLevel"},
		{"vt", "kVTProfileLevel_H264_ConstrainedHigh_AutoLevel"},
		{"vt", "kVTProfileLevel_HEVC_Main_AutoLevel"},
		{"vt", "kVTProfileLevel_HEVC_Main10_AutoLevel"},
		{"vt", "kVTPixelTransferPropertyKey_ScalingMode"},
		{"vt", "kVTScalingMode_CropSourceToCleanAperture"},
		{"vt", "kVTPixelTransferPropertyKey_RealTime"},
	} {
		sym, err := purego.Dlsym(h[c.lib], c.name)
		if err != nil || sym == 0 {
			if optional[c.name] {
				continue
			}
			return fmt.Errorf("macOS symbol %s: %v", c.name, err)
		}
		vtK[c.name] = **(**uintptr)(unsafe.Pointer(&sym))
	}
	for _, c := range []struct {
		name string
		p    *uintptr
	}{{"kCFTypeDictionaryKeyCallBacks", &vtKeyCB}, {"kCFTypeDictionaryValueCallBacks", &vtValCB}, {"kCFTypeArrayCallBacks", &vtArrCB}} {
		sym, err := purego.Dlsym(h["cf"], c.name)
		if err != nil || sym == 0 {
			return fmt.Errorf("macOS symbol %s: %v", c.name, err)
		}
		*c.p = sym
	}
	vtStrAvcC = cfStringCreate(0, "avcC", cfStringUTF8)
	vtStrHvcC = cfStringCreate(0, "hvcC", cfStringUTF8)
	vtForceKey = cfDict(map[uintptr]uintptr{vtK["kVTEncodeFrameOptionKey_ForceKeyFrame"]: vtK["kCFBooleanTrue"]})
	vtCallback = purego.NewCallback(vtOutputCB)
	return nil
}

// cfDict makes an immutable CFDictionary; the caller releases it. Values
// are retained by the dictionary.
func cfDict(m map[uintptr]uintptr) uintptr {
	keys := make([]uintptr, 0, len(m))
	vals := make([]uintptr, 0, len(m))
	for k, v := range m {
		keys = append(keys, k)
		vals = append(vals, v)
	}
	var kp, vp *uintptr
	if len(keys) > 0 {
		kp, vp = &keys[0], &vals[0]
	}
	return cfDictionaryCreate(0, kp, vp, len(keys), vtKeyCB, vtValCB)
}

func cfInt(v int64) uintptr     { return cfNumberCreate(0, cfNumberSInt64, unsafe.Pointer(&v)) }
func cfFloat(v float64) uintptr { return cfNumberCreate(0, cfNumberDouble, unsafe.Pointer(&v)) }
func cfBool(b bool) uintptr {
	if b {
		return vtK["kCFBooleanTrue"]
	}
	return vtK["kCFBooleanFalse"]
}

// vtEncoder is one VT compression session, with its source pool and,
// when frames are cropped or scaled, a transfer session. encode and the
// set* calls are made by one goroutine (the feeder).
type vtEncoder struct {
	id   uintptr
	cfg  vtConfig
	sess uintptr
	// src is the pool of source-size buffers frames are copied into; xfer
	// crops and scales them into the session's own buffers (nil when the
	// source goes in as it is).
	src  uintptr
	xfer uintptr
	crop vtRect
	// aperture is crop's clean aperture, made when the crop is set (0:
	// none).
	aperture uintptr
	// lowLatency: the session was made with low-latency rate control.
	lowLatency bool

	// out takes the encoder's output; false: it could not, and a
	// configuration record is then sent again with the next frame.
	out func(vtOut) bool

	mu       sync.Mutex
	ring     [256]vtPending
	lastFD   uintptr // the last format description, retained
	err      error   // the first error from the callback
	closed   bool
	inFlight int
}

type vtPending struct {
	seq   int64
	ptsUS int64
	at    time.Time
	force bool
}

// newVTEncoder makes a VT session for cfg; out receives its output on a
// VideoToolbox thread and must not block.
func newVTEncoder(cfg vtConfig, out func(vtOut) bool) (*vtEncoder, error) {
	if err := vtLoad(); err != nil {
		return nil, err
	}
	if cfg.w <= 0 || cfg.h <= 0 || cfg.srcW <= 0 || cfg.srcH <= 0 {
		return nil, errors.New("VideoToolbox: no frame size")
	}
	e := &vtEncoder{cfg: cfg, out: out}
	vtMu.Lock()
	vtNextID++
	e.id = vtNextID
	vtSessions[e.id] = e
	vtMu.Unlock()
	if err := e.create(); err != nil {
		e.close()
		return nil, err
	}
	return e, nil
}

func (e *vtEncoder) create() error {
	codec := uint32(vtCodecH264)
	if e.cfg.hevc {
		codec = vtCodecHEVC
	}
	pix := int64(vtPix420v)
	if e.cfg.tenBit {
		pix = vtPixx420
	}
	surf := cfDict(nil)
	defer vtCFRelease(surf)
	attrs := map[uintptr]uintptr{
		vtK["kCVPixelBufferPixelFormatTypeKey"]:     cfInt(pix),
		vtK["kCVPixelBufferWidthKey"]:               cfInt(int64(e.cfg.w)),
		vtK["kCVPixelBufferHeightKey"]:              cfInt(int64(e.cfg.h)),
		vtK["kCVPixelBufferIOSurfacePropertiesKey"]: surf,
	}
	srcAttrs := cfDict(attrs)
	for k, v := range attrs {
		if k != vtK["kCVPixelBufferIOSurfacePropertiesKey"] {
			vtCFRelease(v)
		}
	}
	defer vtCFRelease(srcAttrs)
	hw := vtK["kVTVideoEncoderSpecification_RequireHardwareAcceleratedVideoEncoder"]
	ll := vtK["kVTVideoEncoderSpecification_EnableLowLatencyRateControl"]
	var st int32 = -1
	// Low-latency rate control first, as the iOS encoder does; a session
	// that cannot be made that way is made without it.
	for _, low := range []bool{true, false} {
		if low && (ll == 0 || !e.cfg.lowLatency) {
			continue
		}
		m := map[uintptr]uintptr{hw: cfBool(true)}
		if low {
			m[ll] = cfBool(true)
		}
		spec := cfDict(m)
		var s uintptr
		st = vtCompressionSessionCreate(0, int32(e.cfg.w), int32(e.cfg.h), codec, spec, srcAttrs, 0, vtCallback, e.id, &s)
		vtCFRelease(spec)
		if st == 0 && s != 0 {
			e.sess, e.lowLatency = s, low
			break
		}
	}
	if e.sess == 0 {
		return fmt.Errorf("VideoToolbox: no hardware %s encoder session (OSStatus %d)", vtCodecName(e.cfg.hevc), st)
	}
	set := func(name string, v uintptr, release bool) {
		if k := vtK[name]; k != 0 {
			if st := vtSessionSetProperty(e.sess, k, v); st != 0 {
				slog.Debug("desktop: VideoToolbox property not taken", "key", name, "status", st)
			}
		}
		if release {
			vtCFRelease(v)
		}
	}
	set("kVTCompressionPropertyKey_RealTime", cfBool(true), false)
	profile := "kVTProfileLevel_H264_High_AutoLevel"
	switch {
	case e.cfg.hevc && e.cfg.tenBit:
		profile = "kVTProfileLevel_HEVC_Main10_AutoLevel"
	case e.cfg.hevc:
		profile = "kVTProfileLevel_HEVC_Main_AutoLevel"
	case e.lowLatency && vtK["kVTProfileLevel_H264_ConstrainedHigh_AutoLevel"] != 0:
		profile = "kVTProfileLevel_H264_ConstrainedHigh_AutoLevel"
	}
	set("kVTCompressionPropertyKey_ProfileLevel", vtK[profile], false)
	set("kVTCompressionPropertyKey_AllowFrameReordering", cfBool(false), false)
	set("kVTCompressionPropertyKey_MaxFrameDelayCount", cfInt(0), true)
	set("kVTCompressionPropertyKey_ExpectedFrameRate", cfInt(int64(max(e.cfg.fps, 1))), true)
	if e.cfg.gop > 0 {
		set("kVTCompressionPropertyKey_MaxKeyFrameInterval", cfInt(int64(e.cfg.gop)), true)
	}
	set("kVTCompressionPropertyKey_ColorPrimaries", vtK["kCVImageBufferColorPrimaries_ITU_R_709_2"], false)
	set("kVTCompressionPropertyKey_TransferFunction", vtK["kCVImageBufferTransferFunction_ITU_R_709_2"], false)
	set("kVTCompressionPropertyKey_YCbCrMatrix", vtK["kCVImageBufferYCbCrMatrix_ITU_R_709_2"], false)
	e.setBitrate(e.cfg.bitrate, e.cfg.burstBytes, e.cfg.burstSecs)
	if st := vtCompressionSessionPrepare(e.sess); st != 0 {
		return fmt.Errorf("VideoToolbox: prepare to encode: OSStatus %d", st)
	}

	// The source pool: buffers of the hub's size and format.
	sattrs := map[uintptr]uintptr{
		vtK["kCVPixelBufferPixelFormatTypeKey"]: cfInt(vtPix420v),
		vtK["kCVPixelBufferWidthKey"]:           cfInt(int64(e.cfg.srcW)),
		vtK["kCVPixelBufferHeightKey"]:          cfInt(int64(e.cfg.srcH)),
	}
	surf2 := cfDict(nil)
	sattrs[vtK["kCVPixelBufferIOSurfacePropertiesKey"]] = surf2
	pa := cfDict(sattrs)
	for _, v := range sattrs {
		vtCFRelease(v)
	}
	st = cvPixelBufferPoolCreate(0, 0, pa, &e.src)
	vtCFRelease(pa)
	if st != 0 || e.src == 0 {
		return fmt.Errorf("VideoToolbox: source buffer pool: CVReturn %d", st)
	}
	if e.needXfer() {
		if err := e.makeXfer(); err != nil {
			return err
		}
	}
	return nil
}

func vtCodecName(hevc bool) string {
	if hevc {
		return "HEVC"
	}
	return "H.264"
}

// needXfer says whether frames are cropped, scaled or converted on their
// way in.
func (e *vtEncoder) needXfer() bool {
	return !e.crop.whole() || e.cfg.srcW != e.cfg.w || e.cfg.srcH != e.cfg.h || e.cfg.tenBit
}

func (e *vtEncoder) makeXfer() error {
	if e.xfer != 0 {
		return nil
	}
	if st := vtPixelTransferSessionCreate(0, &e.xfer); st != 0 || e.xfer == 0 {
		e.xfer = 0
		return fmt.Errorf("VideoToolbox: pixel transfer session: OSStatus %d", st)
	}
	vtSessionSetProperty(e.xfer, vtK["kVTPixelTransferPropertyKey_ScalingMode"], vtK["kVTScalingMode_CropSourceToCleanAperture"])
	if k := vtK["kVTPixelTransferPropertyKey_RealTime"]; k != 0 {
		vtSessionSetProperty(e.xfer, k, cfBool(true))
	}
	return nil
}

// setBitrate changes the session's average bitrate and burst bound, in
// place.
func (e *vtEncoder) setBitrate(bitrate, burstBytes int64, burstSecs float64) {
	if bitrate <= 0 {
		return
	}
	e.cfg.bitrate, e.cfg.burstBytes, e.cfg.burstSecs = bitrate, burstBytes, burstSecs
	v := cfInt(bitrate)
	if st := vtSessionSetProperty(e.sess, vtK["kVTCompressionPropertyKey_AverageBitRate"], v); st != 0 {
		slog.Debug("desktop: VideoToolbox bitrate not taken", "status", st)
	}
	vtCFRelease(v)
	if burstBytes > 0 && burstSecs > 0 {
		vals := []uintptr{cfInt(burstBytes), cfFloat(burstSecs)}
		arr := cfArrayCreate(0, &vals[0], 2, vtArrCB)
		vtCFRelease(vals[0])
		vtCFRelease(vals[1])
		if st := vtSessionSetProperty(e.sess, vtK["kVTCompressionPropertyKey_DataRateLimits"], arr); st != 0 {
			slog.Debug("desktop: VideoToolbox data rate limits not taken", "status", st)
		}
		vtCFRelease(arr)
	}
}

// setFPS tells the session the rate frames now come at.
func (e *vtEncoder) setFPS(fps int) {
	if fps <= 0 {
		return
	}
	v := cfInt(int64(fps))
	vtSessionSetProperty(e.sess, vtK["kVTCompressionPropertyKey_ExpectedFrameRate"], v)
	vtCFRelease(v)
}

// setCrop makes the next frames show r of the source (zero: all of it),
// scaled to the stream's size.
func (e *vtEncoder) setCrop(r vtRect) error {
	if r == e.crop {
		return nil
	}
	e.crop = r
	if e.aperture != 0 {
		vtCFRelease(e.aperture)
		e.aperture = 0
	}
	if !r.whole() {
		w, h := e.cfg.srcW, e.cfg.srcH
		nums := []uintptr{cfInt(int64(r.w)), cfInt(int64(r.h)),
			cfFloat(float64(r.x) + float64(r.w)/2 - float64(w)/2), cfFloat(float64(r.y) + float64(r.h)/2 - float64(h)/2)}
		e.aperture = cfDict(map[uintptr]uintptr{
			vtK["kCVImageBufferCleanApertureWidthKey"]:            nums[0],
			vtK["kCVImageBufferCleanApertureHeightKey"]:           nums[1],
			vtK["kCVImageBufferCleanApertureHorizontalOffsetKey"]: nums[2],
			vtK["kCVImageBufferCleanApertureVerticalOffsetKey"]:   nums[3],
		})
		for _, n := range nums {
			vtCFRelease(n) // the dictionary holds them
		}
	}
	if e.needXfer() {
		return e.makeXfer()
	}
	return nil
}

// encode copies one NV12 frame of the source size into a buffer of the
// encoder and hands it to VT, as a key frame if force. seq comes back with
// its output.
func (e *vtEncoder) encode(nv12 []byte, seq, ptsUS int64, force bool) error {
	e.mu.Lock()
	err := e.err
	e.mu.Unlock()
	if err != nil {
		return err
	}
	w, h := e.cfg.srcW, e.cfg.srcH
	if len(nv12) < w*h*3/2 {
		return fmt.Errorf("VideoToolbox: frame of %d bytes for %dx%d", len(nv12), w, h)
	}
	var pb uintptr
	if st := cvPixelBufferPoolCreatePB(0, e.src, &pb); st != 0 || pb == 0 {
		return fmt.Errorf("VideoToolbox: no source buffer: CVReturn %d", st)
	}
	defer cvPixelBufferRelease(pb)
	if st := cvPixelBufferLock(pb, 0); st != 0 {
		return fmt.Errorf("VideoToolbox: lock source buffer: CVReturn %d", st)
	}
	ok := true
	for plane, rows := range []int{h, h / 2} {
		base := cvPixelBufferPlaneBase(pb, uintptr(plane))
		stride := int(cvPixelBufferPlaneBytesPerRow(pb, uintptr(plane)))
		ph := int(cvPixelBufferPlaneHeight(pb, uintptr(plane)))
		if base == nil || stride < w || ph < rows {
			ok = false
			break
		}
		dst := unsafe.Slice((*byte)(base), stride*ph)
		src := nv12[:w*h]
		if plane == 1 {
			src = nv12[w*h : w*h*3/2]
		}
		if stride == w {
			copy(dst, src[:w*rows])
		} else {
			for y := 0; y < rows; y++ {
				copy(dst[y*stride:y*stride+w], src[y*w:(y+1)*w])
			}
		}
	}
	cvPixelBufferUnlock(pb, 0)
	if !ok {
		return errors.New("VideoToolbox: source buffer has an unexpected layout")
	}
	cvBufferSetAttachment(pb, vtK["kCVImageBufferColorPrimariesKey"], vtK["kCVImageBufferColorPrimaries_ITU_R_709_2"], cvAttachShouldPropagate)
	cvBufferSetAttachment(pb, vtK["kCVImageBufferTransferFunctionKey"], vtK["kCVImageBufferTransferFunction_ITU_R_709_2"], cvAttachShouldPropagate)
	cvBufferSetAttachment(pb, vtK["kCVImageBufferYCbCrMatrixKey"], vtK["kCVImageBufferYCbCrMatrix_ITU_R_709_2"], cvAttachShouldPropagate)

	// Pool buffers come back with what was attached to them: a crop set
	// for an earlier frame must not stay.
	cvBufferRemoveAttachment(pb, vtK["kCVImageBufferCleanApertureKey"])
	in := pb
	if e.needXfer() {
		if e.aperture != 0 {
			// Read by the transfer only, not handed on to the encoder.
			cvBufferSetAttachment(pb, vtK["kCVImageBufferCleanApertureKey"], e.aperture, cvAttachShouldNotPropagate)
		}
		pool := vtCompressionSessionGetPool(e.sess)
		if pool == 0 {
			return errors.New("VideoToolbox: the session has no buffer pool (it was invalidated)")
		}
		var dst uintptr
		if st := cvPixelBufferPoolCreatePB(0, pool, &dst); st != 0 || dst == 0 {
			return fmt.Errorf("VideoToolbox: no encoder buffer: CVReturn %d", st)
		}
		defer cvPixelBufferRelease(dst)
		if st := vtPixelTransferSessionTransfer(e.xfer, pb, dst); st != 0 {
			return fmt.Errorf("VideoToolbox: crop and scale: OSStatus %d", st)
		}
		in = dst
	}

	now := time.Now()
	e.mu.Lock()
	e.ring[seq%int64(len(e.ring))] = vtPending{seq: seq, ptsUS: ptsUS, at: now, force: force}
	e.inFlight++
	e.mu.Unlock()
	props := uintptr(0)
	if force {
		props = vtForceKey
	}
	period := int64(1_000_000 / max(e.cfg.fps, 1))
	var flags uint32
	st := vtCompressionSessionEncodeFrame(e.sess, in,
		vtCMTime{Value: ptsUS, Timescale: 1_000_000, Flags: vtCMTimeValid},
		vtCMTime{Value: period, Timescale: 1_000_000, Flags: vtCMTimeValid},
		props, uintptr(seq), &flags)
	if st != 0 {
		e.mu.Lock()
		e.inFlight--
		e.mu.Unlock()
		if st == kVTInvalidSessionErr {
			return errVTInvalid
		}
		return fmt.Errorf("VideoToolbox: encode: OSStatus %d", st)
	}
	return nil
}

var errVTInvalid = errors.New("VideoToolbox: the session was invalidated (sleep or a GPU change)")

// failed reports the first error VT reported in the callback.
func (e *vtEncoder) failed() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

// close ends the session: frames in flight are finished (and delivered),
// then the session goes. Safe to call more than once.
func (e *vtEncoder) close() {
	if e.sess != 0 {
		vtCompressionSessionComplete(e.sess, vtCMTime{})
	}
	vtMu.Lock()
	delete(vtSessions, e.id)
	vtMu.Unlock()
	e.mu.Lock()
	e.closed = true
	fd := e.lastFD
	e.lastFD = 0
	e.mu.Unlock()
	if e.sess != 0 {
		vtCompressionSessionInvalidate(e.sess)
		vtCFRelease(e.sess)
		e.sess = 0
	}
	if e.xfer != 0 {
		vtPixelTransferSessionInvalidate(e.xfer)
		vtCFRelease(e.xfer)
		e.xfer = 0
	}
	if e.src != 0 {
		cvPixelBufferPoolRelease(e.src)
		e.src = 0
	}
	if e.aperture != 0 {
		vtCFRelease(e.aperture)
		e.aperture = 0
	}
	if fd != 0 {
		vtCFRelease(fd)
	}
}

// vtOutputCB is VTCompressionOutputCallback: (outputCallbackRefCon,
// sourceFrameRefCon, OSStatus, VTEncodeInfoFlags, CMSampleBufferRef).
// Narrow arguments are declared uintptr and narrowed here.
func vtOutputCB(refcon, frameRef, status, infoFlags, sbuf uintptr) uintptr {
	vtMu.Lock()
	e := vtSessions[refcon]
	vtMu.Unlock()
	if e == nil {
		return 0
	}
	e.output(int64(frameRef), int32(uint32(status)), uint32(infoFlags), sbuf)
	return 0
}

func (e *vtEncoder) output(seq int64, status int32, flags uint32, sbuf uintptr) {
	e.mu.Lock()
	e.inFlight--
	p := e.ring[seq%int64(len(e.ring))]
	if p.seq != seq {
		p = vtPending{seq: seq}
	}
	if e.closed {
		e.mu.Unlock()
		return
	}
	if status != 0 {
		if e.err == nil {
			if status == kVTInvalidSessionErr {
				e.err = errVTInvalid
			} else {
				e.err = fmt.Errorf("VideoToolbox: encoding failed: OSStatus %d", status)
			}
		}
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()
	if sbuf == 0 || flags&kVTEncodeInfoFrameDropped != 0 {
		e.out(vtOut{seq: seq, ptsUS: p.ptsUS, encAt: p.at, dropped: true, force: p.force})
		return
	}
	if fd := cmSampleBufferGetFormatDescription(sbuf); fd != 0 {
		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			return
		}
		changed := e.lastFD == 0 || !cfEqual(e.lastFD, fd)
		if changed {
			if e.lastFD != 0 {
				vtCFRelease(e.lastFD)
			}
			e.lastFD = cfRetain(fd)
		}
		e.mu.Unlock()
		if changed {
			cfg := vtConfigRecord(fd, e.cfg.hevc)
			if cfg == nil {
				e.mu.Lock()
				if e.err == nil {
					e.err = errors.New("VideoToolbox: the stream has no avcC or hvcC record")
				}
				e.mu.Unlock()
				return
			}
			if !e.out(vtOut{config: true, data: cfg, seq: seq, ptsUS: p.ptsUS}) {
				// Lost: the next frame's description counts as new.
				e.mu.Lock()
				if e.lastFD != 0 {
					vtCFRelease(e.lastFD)
					e.lastFD = 0
				}
				e.mu.Unlock()
			}
		}
	}
	bb := cmSampleBufferGetDataBuffer(sbuf)
	if bb == 0 {
		return
	}
	n := cmBlockBufferGetDataLength(bb)
	data := make([]byte, n)
	if n > 0 {
		if st := cmBlockBufferCopyDataBytes(bb, 0, n, unsafe.Pointer(&data[0])); st != 0 {
			e.mu.Lock()
			if e.err == nil {
				e.err = fmt.Errorf("VideoToolbox: copy the coded frame: OSStatus %d", st)
			}
			e.mu.Unlock()
			return
		}
	}
	e.out(vtOut{data: data, seq: seq, ptsUS: p.ptsUS, encAt: p.at, key: vtIsSync(sbuf)})
}

// vtConfigRecord copies the avcC or hvcC record out of a format
// description.
func vtConfigRecord(fd uintptr, hevc bool) []byte {
	atoms := cmFormatDescriptionGetExtension(fd, vtK["kCMFormatDescriptionExtension_SampleDescriptionExtensionAtoms"])
	if atoms == 0 {
		return nil
	}
	key := vtStrAvcC
	if hevc {
		key = vtStrHvcC
	}
	d := cfDictionaryGetValue(atoms, key)
	if d == 0 {
		return nil
	}
	n := cfDataGetLength(d)
	p := cfDataGetBytePtr(d)
	if n <= 0 || p == nil {
		return nil
	}
	return append([]byte(nil), unsafe.Slice((*byte)(p), n)...)
}

// vtIsSync says whether a coded frame is a sync (key) frame: it is unless
// its attachments say NotSync.
func vtIsSync(sbuf uintptr) bool {
	arr := cmSampleBufferGetAttachmentsArray(sbuf, false)
	if arr == 0 || cfArrayGetCount(arr) == 0 {
		return true
	}
	d := cfArrayGetValueAt(arr, 0)
	if d == 0 {
		return true
	}
	v := cfDictionaryGetValue(d, vtK["kCMSampleAttachmentKey_NotSync"])
	return v == 0 || !cfBooleanGetValue(v)
}
