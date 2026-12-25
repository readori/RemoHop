package desktop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/ffmpeg"
	"github.com/readori/RemoHop/internal/nowindow"
)

// The host captures and encodes with an ffmpeg subprocess: it is the one way
// to reach hardware AV1 encoders (and screen capture APIs) on every platform
// while remohop stays a pure-Go, cgo-free binary.

// encParams are the per-(re)start encoding parameters.
type encParams struct {
	fps     int
	bitrate int64
	gop     int
	pixels  int // output width*height, or 0 if unknown
	// fast: the path to the viewer has bandwidth to spare (a LAN, or a
	// direct path with a LAN-like round trip; see hostSession.fastPath).
	// The rate-control buffer may then be larger, which is what lets a
	// key frame or a scroll keep its text sharp.
	fast bool
	// tenBit: encode 10 bits per sample (the encoder's pixFmt10 feeds it).
	tenBit bool
	// qsvBoost multiplies Quick Sync's buffer per pixel (qsvVBV) after a
	// key frame did not fit it in this session (0 or 1: as it is).
	qsvBoost int
}

type encoder struct {
	name string
	// codec is the family the viewer must decode: codecAV1, codecHEVC or
	// codecH264.
	codec string
	hw    bool
	// preInput are arguments that must precede -i (device setup).
	preInput func() []string
	// pixFmt is the filter chain tail that converts to what the encoder
	// takes; pixFmt10 the same for 10-bit video ("" where the encoder
	// cannot encode it, or the host does not offer it).
	pixFmt   string
	pixFmt10 string
	args     func(p encParams) []string
	// version is the encoder library's version when it matters ("" if
	// unknown or irrelevant) and warning a caveat about this choice that
	// the client should show.
	version string
	warning string
	// limitedRange: the encoder cannot label a full-range stream, so it
	// is fed limited range (see colorMode).
	limitedRange bool
	// vt: VideoToolbox in this process, not ffmpeg (vt_darwin.go): args is
	// unused, and the encoder is listed where vtListed says so.
	vt bool
}

// vbv sizes the rate-control buffer. It bounds how far a frame may exceed
// its share of the bitrate, and so both what a burst costs in latency on a
// link that runs at the bitrate and how sharp a key frame or a frame with a
// lot of change (scrolling text) can be. With the two frames this used to
// be, every hardware encoder starved its key frames. Measured with x264
// standing in, on a scrolling 1080p60 text clip at 7.5 Mbit/s
// (TestEncoderQuality has the method): the key frame came out at SSIM
// 0.78 (smeared text), 0.87 with a tenth of a second of buffer; a scroll
// at 0.972, 0.991 with it. A tenth of a second (six frames at 60 fps) is
// the default. A fast path gets a quarter of a second, where a 2 Mbit key
// frame takes a few milliseconds on the wire; with the fast path's
// bitrate the key frame reaches 0.979 and a scroll 0.9996.
func vbv(p encParams) string { return strconv.FormatInt(vbvBits(p), 10) }

func vbvBits(p encParams) int64 {
	div := int64(10)
	if p.fast {
		div = 4
	}
	return max(p.bitrate/div, p.bitrate*2/int64(max(p.fps, 1)))
}

// qsvMinVBV and qsvVBVPerPixel set the smallest rate-control buffer for
// Quick Sync (qsvVBV), in bits: a megabit, or half a bit per output pixel
// (1 Mbit at 1080p, 1.8 at 1440p, 4.1 at 2160p).
const (
	qsvMinVBV      = 1_000_000
	qsvVBVPerPixel = 0.5
)

// qsvVBV is vbv for Quick Sync, with a floor. ffmpeg's QSV encoders take
// the buffer each coded frame is written to from the rate-control buffer
// (BufferSizeInKB, libavcodec/qsvenc.c); a frame that does not fit fails
// the encoder for good ("Invalid FrameType", reported as "Error encoding a
// frame: Invalid data found when processing input"). At the lowest
// automatic bitrate (0.6 Mbit/s with a quarter of a second of buffer:
// 19 KB) every hevc_qsv encoder of a session died at its first
// scheduled key frame, frame -g, after the rate control had lowered the
// quantiser over ten seconds of small frames; the first key frame, coded
// with the initial quantiser, fitted.
//
// The floor is not always enough: with ten seconds of a still screen at 10
// fps the rate control can lower the quantiser until the key frame at
// frame -g needs more than half a bit per pixel. A session whose Quick
// Sync encoder failed that way runs the next one with the floor doubled
// (qsvBoost, up to qsvBoostMax times: 4 bits per pixel; see
// failures.go).
func qsvVBV(p encParams) string {
	perPixel := qsvVBVPerPixel * float64(max(p.qsvBoost, 1))
	return strconv.FormatInt(max(vbvBits(p), qsvMinVBV*int64(max(p.qsvBoost, 1)), int64(float64(p.pixels)*perPixel)), 10)
}

// qsvLowDelay is Quick Sync's LowDelayBRC switch. It holds every frame,
// key frames included, close to the average frame size whatever the
// buffer allows, which is what smears the text of a QSV stream after every
// key frame and while scrolling. Where the path has bandwidth to spare it
// is off and the buffer alone bounds the frame sizes.
func qsvLowDelay(p encParams) string {
	if p.fast {
		return "0"
	}
	return "1"
}

func br(p encParams) string { return strconv.FormatInt(p.bitrate, 10) }

// hevcProfile is the HEVC profile for p: Main 10 for 10-bit video.
func hevcProfile(p encParams) []string {
	if p.tenBit {
		return []string{"-profile:v", "main10"}
	}
	return []string{"-profile:v", "main"}
}

// Codec families a session can use.
const (
	codecAV1  = "av1"
	codecH264 = "h264"
	codecHEVC = "hevc"
)

// encoders lists what the host knows how to drive; choose ranks them. Every
// one is configured for low delay: no frame reordering or lookahead,
// CBR-ish rate control, and a key frame every gop frames so a decoder that
// joins late or lost data resyncs quickly. Where the encoder has a switch
// for it, a forced key frame (keyforce.go) is an IDR frame, which is what
// the host and the viewers take as a key frame.
var encoders = []*encoder{
	{
		name:     "av1_nvenc",
		codec:    codecAV1,
		hw:       true,
		pixFmt:   "format=yuv420p",
		pixFmt10: "format=p010le",
		args: func(p encParams) []string {
			return []string{"-c:v", "av1_nvenc", "-preset", "p1", "-tune", "ull", "-zerolatency", "1",
				"-delay", "0", "-rc", "cbr", "-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p),
				"-g", strconv.Itoa(p.gop), "-bf", "0", "-forced-idr", "1"}
		},
	},
	{
		name:     "av1_qsv",
		codec:    codecAV1,
		hw:       true,
		pixFmt:   "format=nv12",
		pixFmt10: "format=p010le",
		args: func(p encParams) []string {
			return []string{"-c:v", "av1_qsv", "-preset", "veryfast", "-low_delay_brc", qsvLowDelay(p), "-async_depth", "1",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", qsvVBV(p), "-g", strconv.Itoa(p.gop), "-bf", "0", "-forced_idr", "1"}
		},
	},
	{
		name:     "av1_vaapi",
		codec:    codecAV1,
		hw:       true,
		preInput: func() []string { return []string{"-vaapi_device", vaapiDevice()} },
		pixFmt:   "format=nv12,hwupload",
		pixFmt10: "format=p010,hwupload",
		args: func(p encParams) []string {
			return []string{"-c:v", "av1_vaapi", "-rc_mode", "CBR", "-async_depth", "1",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p), "-g", strconv.Itoa(p.gop), "-bf", "0"}
		},
	},
	{
		name:     "av1_amf",
		codec:    codecAV1,
		hw:       true,
		pixFmt:   "format=nv12",
		pixFmt10: "format=p010le",
		args: func(p encParams) []string {
			return []string{"-c:v", "av1_amf", "-usage", "lowlatency", "-quality", "speed", "-rc", "cbr",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p), "-g", strconv.Itoa(p.gop),
				"-header_insertion_mode", "gop"}
		},
	},
	{
		// Probed with the settings that are right on every version;
		// selectEncoder replaces args once it knows the library version.
		name:     "libsvtav1",
		codec:    codecAV1,
		pixFmt:   "format=yuv420p",
		pixFmt10: "format=yuv420p10le",
		args:     svtPlan{maxPreset: svtSafePreset}.args,
	},
	{
		name:   "libaom-av1",
		codec:  codecAV1,
		pixFmt: "format=yuv420p",
		args: func(p encParams) []string {
			return []string{"-c:v", "libaom-av1", "-usage", "realtime", "-cpu-used", "8", "-lag-in-frames", "0",
				"-row-mt", "1", "-tiles", "2x2", "-g", strconv.Itoa(p.gop),
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p), "-aom-params", "tune-content=screen"}
		},
	},
	// HEVC, with the settings of the same family's H.264 encoder. Each
	// takes p010 (libx265 yuv420p10le) for Main 10.
	{
		name:     "hevc_nvenc",
		codec:    codecHEVC,
		hw:       true,
		pixFmt:   "format=yuv420p",
		pixFmt10: "format=p010le",
		args: func(p encParams) []string {
			return append([]string{"-c:v", "hevc_nvenc", "-preset", "p1", "-tune", "ull", "-zerolatency", "1",
				"-delay", "0", "-rc", "cbr", "-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p),
				"-g", strconv.Itoa(p.gop), "-bf", "0", "-forced-idr", "1"}, hevcProfile(p)...)
		},
	},
	{
		name:     "hevc_qsv",
		codec:    codecHEVC,
		hw:       true,
		pixFmt:   "format=nv12",
		pixFmt10: "format=p010le",
		args: func(p encParams) []string {
			return append([]string{"-c:v", "hevc_qsv", "-preset", "veryfast", "-low_delay_brc", qsvLowDelay(p), "-async_depth", "1",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", qsvVBV(p),
				"-g", strconv.Itoa(p.gop), "-bf", "0", "-forced_idr", "1"}, hevcProfile(p)...)
		},
	},
	{
		name:     "hevc_vaapi",
		codec:    codecHEVC,
		hw:       true,
		preInput: func() []string { return []string{"-vaapi_device", vaapiDevice()} },
		pixFmt:   "format=nv12,hwupload",
		pixFmt10: "format=p010,hwupload",
		args: func(p encParams) []string {
			return append([]string{"-c:v", "hevc_vaapi", "-rc_mode", "CBR", "-async_depth", "1",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p), "-g", strconv.Itoa(p.gop), "-bf", "0"}, hevcProfile(p)...)
		},
	},
	{
		// header_insertion_mode idr: parameter sets in front of every key
		// frame, as the other encoders write them.
		name:     "hevc_amf",
		codec:    codecHEVC,
		hw:       true,
		pixFmt:   "format=nv12",
		pixFmt10: "format=p010le",
		args: func(p encParams) []string {
			return append([]string{"-c:v", "hevc_amf", "-usage", "ultralowlatency", "-quality", "speed", "-rc", "cbr",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p), "-g", strconv.Itoa(p.gop), "-bf", "0",
				"-header_insertion_mode", "idr"}, hevcProfile(p)...)
		},
	},
	{
		// macOS VideoToolbox in the host process, ahead of the same
		// encoder through ffmpeg (docs/design/macos-videotoolbox.md).
		name:     "vt_hevc",
		codec:    codecHEVC,
		hw:       true,
		pixFmt:   "format=nv12",
		pixFmt10: "format=p010le",
		args:     func(encParams) []string { return nil },
		vt:       true,
	},
	{
		// macOS VideoToolbox; -allow_sw 0 keeps it a hardware encoder.
		name:     "hevc_videotoolbox",
		codec:    codecHEVC,
		hw:       true,
		pixFmt:   "format=nv12",
		pixFmt10: "format=p010le",
		args: func(p encParams) []string {
			return append([]string{"-c:v", "hevc_videotoolbox", "-realtime", "1", "-allow_sw", "0",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p), "-g", strconv.Itoa(p.gop), "-bf", "0"}, hevcProfile(p)...)
		},
	},
	{
		name:     "libx265",
		codec:    codecHEVC,
		pixFmt:   "format=yuv420p",
		pixFmt10: "format=yuv420p10le",
		args:     x265Args,
	},
	{
		name:   "h264_nvenc",
		codec:  codecH264,
		hw:     true,
		pixFmt: "format=yuv420p",
		args: func(p encParams) []string {
			return []string{"-c:v", "h264_nvenc", "-preset", "p1", "-tune", "ull", "-zerolatency", "1",
				"-delay", "0", "-rc", "cbr", "-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p),
				"-g", strconv.Itoa(p.gop), "-bf", "0", "-forced-idr", "1", "-profile:v", "high"}
		},
	},
	{
		name:   "h264_qsv",
		codec:  codecH264,
		hw:     true,
		pixFmt: "format=nv12",
		args: func(p encParams) []string {
			return []string{"-c:v", "h264_qsv", "-preset", "veryfast", "-low_delay_brc", qsvLowDelay(p), "-async_depth", "1",
				"-look_ahead", "0", "-b:v", br(p), "-maxrate", br(p), "-bufsize", qsvVBV(p),
				"-g", strconv.Itoa(p.gop), "-bf", "0", "-forced_idr", "1"}
		},
	},
	{
		name:     "h264_vaapi",
		codec:    codecH264,
		hw:       true,
		preInput: func() []string { return []string{"-vaapi_device", vaapiDevice()} },
		pixFmt:   "format=nv12,hwupload",
		args: func(p encParams) []string {
			return []string{"-c:v", "h264_vaapi", "-rc_mode", "CBR", "-async_depth", "1",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p), "-g", strconv.Itoa(p.gop), "-bf", "0"}
		},
	},
	{
		name:   "h264_amf",
		codec:  codecH264,
		hw:     true,
		pixFmt: "format=nv12",
		args: func(p encParams) []string {
			return []string{"-c:v", "h264_amf", "-usage", "ultralowlatency", "-quality", "speed", "-rc", "cbr",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p), "-g", strconv.Itoa(p.gop), "-bf", "0"}
		},
	},
	{
		name:   "vt_h264",
		codec:  codecH264,
		hw:     true,
		pixFmt: "format=nv12",
		args:   func(encParams) []string { return nil },
		vt:     true,
	},
	{
		// macOS VideoToolbox; -allow_sw 0 keeps it a hardware encoder.
		name:   "h264_videotoolbox",
		codec:  codecH264,
		hw:     true,
		pixFmt: "format=nv12",
		args: func(p encParams) []string {
			return []string{"-c:v", "h264_videotoolbox", "-realtime", "1", "-allow_sw", "0", "-profile:v", "high",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", vbv(p), "-g", strconv.Itoa(p.gop), "-bf", "0"}
		},
	},
	{
		// Windows Media Foundation, restricted to hardware transforms.
		name:   "h264_mf",
		codec:  codecH264,
		hw:     true,
		pixFmt: "format=nv12",
		// ffmpeg's Media Foundation wrapper writes no colour description.
		limitedRange: true,
		args: func(p encParams) []string {
			return []string{"-c:v", "h264_mf", "-hw_encoding", "1", "-rate_control", "cbr", "-scenario", "display_remoting",
				"-b:v", br(p), "-g", strconv.Itoa(p.gop), "-bf", "0"}
		},
	},
	{
		name:   "libx264",
		codec:  codecH264,
		pixFmt: "format=yuv420p",
		args: func(p encParams) []string {
			// zerolatency: no B-frames, no lookahead, no frame threads
			// (sliced threads instead), so a frame leaves the encoder as
			// soon as it is coded. The preset follows the pixel rate;
			// measured on a 4-core x86 box, veryfast encodes 1080p at
			// ~130-160 fps and 4K at ~33, superfast 4K at ~45, ultrafast
			// 4K at ~70.
			// The rate counts at least 50 fps: when the host lowers the
			// frame rate because the encoder falls behind (fitRate), a
			// slower preset would only fall behind again.
			preset := "veryfast"
			switch rate := p.pixels * max(p.fps, 50); {
			case rate >= 3840*2160*50:
				preset = "ultrafast"
			case rate > 1920*1080*60:
				preset = "superfast"
			}
			// A quarter second of VBV: with only a frame or two x264 has
			// to starve every key frame to fit it.
			buf := strconv.FormatInt(p.bitrate/4, 10)
			// x264 budgets bits per frame from the frame rate ffmpeg hands
			// it, and that is whatever the capture device declares: x11grab
			// says the real rate, AVFoundation's screen devices say 1000000
			// (their time base). x264 then starves every frame until the
			// picture is flat grey, so tell it the rate ourselves.
			return []string{"-c:v", "libx264", "-preset", preset, "-tune", "zerolatency", "-bf", "0",
				"-g", strconv.Itoa(p.gop), "-keyint_min", strconv.Itoa(p.gop), "-sc_threshold", "0", "-forced-idr", "1",
				"-b:v", br(p), "-maxrate", br(p), "-bufsize", buf, "-x264-params", "fps=" + strconv.Itoa(p.fps) + "/1"}
		},
	},
	{
		name:   "libopenh264",
		codec:  codecH264,
		pixFmt: "format=yuv420p",
		args: func(p encParams) []string {
			return []string{"-c:v", "libopenh264", "-rc_mode", "bitrate", "-allow_skip_frames", "0",
				"-b:v", br(p), "-maxrate", br(p), "-g", strconv.Itoa(p.gop), "-bf", "0"}
		},
	},
}

// x265Args runs libx265 for the least delay it has: ultrafast, one frame
// thread, no lookahead and no B-frames (the zerolatency tune alone left
// two frames in flight: 74 ms from capture to the viewer at 720p30), closed
// GOPs of IDR key frames with the parameter sets in front of each, and the
// frame rate given explicitly for the reason x264's is. Measured on a
// 4-core x86 box with the bench's changing 1280x720 screen (Xvfb), it took
// 25 ms from capture to the viewer at 720p30, about libx264's 11 ms plus a
// frame, but could not keep 720p60 (48 fps) and took 141 ms at 1080p30,
// where libx264 took 25 and SVT-AV1 87; superfast fell to 22 fps at 720p.
// So it ranks below libx264 and SVT-AV1 (rank). Profile Main 10 follows
// from 10-bit input.
func x265Args(p encParams) []string {
	buf := strconv.FormatInt(p.bitrate/4, 10)
	return []string{"-c:v", "libx265", "-preset", "ultrafast", "-tune", "zerolatency",
		"-g", strconv.Itoa(p.gop), "-keyint_min", strconv.Itoa(p.gop), "-forced-idr", "1",
		"-b:v", br(p), "-maxrate", br(p), "-bufsize", buf,
		"-x265-params", "log-level=error:info=0:frame-threads=1:rc-lookahead=0:bframes=0:open-gop=0:scenecut=0:repeat-headers=1:fps=" + strconv.Itoa(p.fps) + "/1"}
}

// SVT-AV1 in low-delay mode.
//
// Up to 3.0 the library switches on its "rtc" tuning whenever pred-struct=1
// is used, and that tuning contains a shortcut (lpd1_bypass_tx_th_div in the
// light-PD1 path of the fast presets) which decides to code an inter block
// without residual from the cost of its rate alone: the distortion handed to
// the cost function is zero. On a static screen where a small area changes,
// the cheap zero-motion prediction wins and the change is never coded: the
// viewer shows a stale screen until the next key frame. Where the shortcut
// applies depends on the version:
//
//	< 2.2        presets >= 9, but not for screen content: scm=1 avoids it
//	2.2 .. 3.0   presets >= 8 or 9, screen content or not: only the slow
//	             presets are correct
//	3.1 .. 3.x   only with rtc=1 (no longer implied by pred-struct=1)
//	>= 4.0       fixed (the shortcut uses the real distortion)
//
// Verified by encoding and decoding the test pattern of
// TestEncoderTracksSmallChanges with 1.7.0, 2.1.0, 2.2.0, 2.3.0, 3.0.2,
// 3.1.2, 4.0.0 and 4.3.0; rtc=1 is never passed, so 3.1+ behaves like 4.x.
const svtSafePreset = 7

// svtPlan is how to run libsvtav1 for one library version.
type svtPlan struct {
	// maxPreset caps the preset (0: no cap). A capped plan is correct but
	// too slow for 1080p60 in software.
	maxPreset int
}

var svtVersionRE = regexp.MustCompile(`SVT-AV1 Encoder Lib v(\d+)\.(\d+)\.(\d+)`)

// parseSVTVersion finds the library banner SVT-AV1 prints on stderr when an
// encoder is created.
func parseSVTVersion(stderr string) (v [3]int, text string, ok bool) {
	m := svtVersionRE.FindStringSubmatch(stderr)
	if m == nil {
		return v, "", false
	}
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]), true
}

// svtPlanFor picks the plan for a library version; an unknown version gets
// the one that is correct everywhere.
func svtPlanFor(v [3]int, known bool) svtPlan {
	affected := !known || (v[0] == 2 && v[1] >= 2) || (v[0] == 3 && v[1] == 0)
	if affected {
		return svtPlan{maxPreset: svtSafePreset}
	}
	return svtPlan{}
}

func (pl svtPlan) slow() bool { return pl.maxPreset != 0 }

func (pl svtPlan) args(p encParams) []string {
	// The preset trades quality for speed by pixel rate. Measured on a
	// 4-core x86 box with 1.7: preset 12 encodes 1080p at ~70 fps, preset
	// 13 4K at ~40 fps.
	preset := 10
	rate := p.pixels * p.fps
	switch {
	case rate == 0 || rate >= 1920*1080*50:
		preset = 13
	case rate >= 1280*720*24:
		preset = 12
	}
	if pl.maxPreset != 0 {
		preset = min(preset, pl.maxPreset)
	}
	// pred-struct=1 is the low-delay structure (no reordering);
	// lookahead=0 and scd=0 remove the remaining frame delay; rc=2 is CBR,
	// the only rate control low delay supports. scm=1 forces
	// screen-content tools, which is also what keeps versions before 2.2
	// off the broken shortcut described above.
	// fps-num/fps-denom: the frame rate comes from the capture device
	// otherwise, and the 1000000 fps AVFoundation's screen devices declare is
	// refused by the library as a bad parameter.
	return []string{"-c:v", "libsvtav1", "-preset", strconv.Itoa(preset), "-g", strconv.Itoa(p.gop), "-b:v", br(p),
		"-svtav1-params", "pred-struct=1:lookahead=0:scd=0:rc=2:scm=1:fps-num=" + strconv.Itoa(p.fps) + ":fps-denom=1"}
}

func knownEncoder(name string) bool { return lookupEncoder(name) != nil }

func lookupEncoder(name string) *encoder {
	for _, e := range encoders {
		if e.name == name {
			return e
		}
	}
	return nil
}

func vaapiDevice() string {
	if d := os.Getenv("REMOHOP_VAAPI_DEVICE"); d != "" {
		return d
	}
	if m, _ := filepath.Glob("/dev/dri/renderD*"); len(m) > 0 {
		return m[0]
	}
	return "/dev/dri/renderD128"
}

// autoBitrate picks a bitrate for screen content: about 0.06 bits per pixel
// per frame (≈7.5 Mbit/s for 1080p60, ≈30 Mbit/s for 4K60), twice that
// on a fast path (≈15 Mbit/s for 1080p60, ≈27 for 1440p60, ≈60 for
// 4K60). Doubling the bitrate took the 1080p60 text clip of
// TestEncoderQuality from 45 to 56 dB PSNR; the fast path can
// carry it without queueing, and an encoder spends less than its target
// whenever the screen is still. Above 60 fps each further frame counts
// half: at 120 fps consecutive frames differ half as much, so the bits a
// frame needs fall (1080p120 on a fast path gets ≈22 Mbit/s, not 30).
//
// On the local network (pathLAN) it is lanBPP, and the cap maxLANBitrate.
func autoBitrate(pixels, fps int, path pathSpeed) int64 {
	if pixels <= 0 {
		pixels = 1920 * 1080
	}
	bpp, ceiling := 0.06, int64(maxAutoBitrate)
	switch path {
	case pathFast:
		bpp = 0.12
	case pathLAN:
		bpp, ceiling = lanBPP, maxLANBitrate
	}
	rate := float64(fps)
	if rate > 60 {
		rate = 60 + (rate-60)/2
	}
	b := int64(float64(pixels) * rate * bpp)
	return min(max(b, 1_000_000), ceiling)
}

// maxAutoBitrate caps the automatic bitrate (4K at 60 fps on a fast path
// fits below it).
const maxAutoBitrate = 100_000_000

// lanBPP is the automatic bitrate's bits per pixel per frame on the local
// network: ≈37 Mbit/s for 1080p60, ≈66 for 1440p60, ≈149 for 4K60.
// Measured with libx264 on 1080p60 text (TestSharpnessReportXvfb), the
// first key frame of a session came out at 46 dB PSNR against 35 at the
// fast path's 0.12 and 26 at the internet's 0.06, and the still screen
// was at 59 dB after half a second; 0.2 gave 45 and 58, 0.5 gave 54 and
// 60. A still screen costs less than the target, not more (≈5 Mbit/s at
// 1080p60, as on a fast path: the picture settles sooner), so the target
// only matters while much of the screen changes. 0.3 keeps 1080p60 inside
// H.264 level 4.2 (62.5 Mbit/s for the High profile), which every
// hardware decoder of the last decade handles.
const lanBPP = 0.3

// maxLANBitrate caps the automatic bitrate on the local network: 4K60 at
// lanBPP fits below it, and a 5 GHz Wi-Fi link to a phone or laptop
// carries 200 Mbit/s or more; a link that carries less makes the host
// lower the bitrate (onCongestion).
const maxLANBitrate = 150_000_000

// ffmpegPath finds the ffmpeg binary (ffmpeg.Find): $REMOHOP_FFMPEG, then
// PATH, then RemoHop's downloaded copy.
func ffmpegPath() (string, error) {
	f, err := ffmpeg.Find()
	if err != nil {
		return "", errors.New(ffmpegMissing + ": screen sharing needs ffmpeg with an H.264 or AV1 encoder. " + installHint())
	}
	return f.Path, nil
}

// sessionFFmpeg is the ffmpeg a session uses, or "" (and no error) on a
// host without one that can still share its screen with the encoders in
// this process (macOS: ScreenCaptureKit into VideoToolbox, noFFmpegScreen).
// Such a session has no audio and no ffmpeg encoder to fall back to.
func sessionFFmpeg() (string, error) {
	ff, err := ffmpegPath()
	if err != nil && noFFmpegScreen() {
		return "", nil
	}
	return ff, err
}

// ffmpegMissing starts the error of a host without ffmpeg; clients look
// for it (older hosts say it too) to explain what else works.
const ffmpegMissing = "ffmpeg not found on the host"

// FFmpegInstalled reports whether this machine has ffmpeg (named by
// REMOHOP_FFMPEG, on PATH, or RemoHop's copy), which screen sharing needs,
// and if not, how to install it.
func FFmpegInstalled() (ok bool, hint string) {
	if _, err := FindFFmpeg(); err != nil {
		return false, installHint()
	}
	return true, ""
}

func installHint() string {
	if ffmpeg.IsService() {
		return ffmpeg.ServiceHint()
	}
	own := ffmpeg.InstallHint()
	switch runtime.GOOS {
	case "windows":
		if own != "" {
			return own + ", or install it with `winget install Gyan.FFmpeg` (or put ffmpeg.exe on PATH, or set REMOHOP_FFMPEG)."
		}
		return "Install it with `winget install Gyan.FFmpeg` (or put ffmpeg.exe on PATH, or set REMOHOP_FFMPEG)."
	case "darwin":
		if own != "" {
			return own + ", or install it with `brew install ffmpeg` (or set REMOHOP_FFMPEG)."
		}
		return "Install it with `brew install ffmpeg` (or set REMOHOP_FFMPEG)."
	default:
		return "Install it with your package manager (Debian/Ubuntu: `apt install ffmpeg`, Fedora: `dnf install ffmpeg` from RPM Fusion, Arch: `pacman -S ffmpeg`) or set REMOHOP_FFMPEG; ffmpeg 6.0 or newer with libsvtav1 is recommended."
	}
}

// encRequest is what a session asks of the encoder choice.
type encRequest struct {
	// forced names one encoder to use, whatever its rank.
	forced string
	// codec restricts the family ("" for any).
	codec string
	// decode lists the families the viewer can decode (nil: AV1 and H.264,
	// what a viewer that does not say can decode; HEVC only when forced).
	decode []string
	// exclude names encoders not to use (they failed in this session).
	exclude []string
}

func (r encRequest) allows(codec string) bool {
	if r.codec != "" && r.codec != codec {
		return false
	}
	if r.decode == nil {
		return codec != codecHEVC || r.codec == codecHEVC
	}
	return slices.Contains(r.decode, codec)
}

// Encoder classes, from which rank builds the order of preference.
const (
	classAV1HW = iota
	classHEVCHW
	classSVTFast
	classH264HW
	classX264
	classX265
	classAOM
	classSVTSlow
	classOpenH264
)

func classOf(e *encoder, slowSVT bool) int {
	switch {
	case e.codec == codecAV1 && e.hw:
		return classAV1HW
	case e.codec == codecHEVC && e.hw:
		return classHEVCHW
	case e.name == "libx265":
		return classX265
	case e.name == "libsvtav1" && slowSVT:
		return classSVTSlow
	case e.name == "libsvtav1":
		return classSVTFast
	case e.name == "libaom-av1":
		return classAOM
	case e.hw:
		return classH264HW
	case e.name == "libx264":
		return classX264
	}
	return classOpenH264
}

// rank is the order of preference: hardware AV1, hardware HEVC (better
// pictures than H.264 at the same bitrate, on the GPUs of the last decade),
// then H.264 (hardware, then libx264), then software AV1 and HEVC. Without
// a GPU encoder H.264 wins on latency: measured glass-to-glass in the
// browser viewer on a 4-core CPU-only box, libx264 took a median 20 ms at
// 720p and 31 ms at 1080p, against 50-56 ms and 61-227 ms for SVT-AV1 1.7,
// and x264 encodes 2-2.5 times as many frames per second as libaom (1080p:
// 129-158 fps against 61; 4K: 31-35 against 20). libx265 is slower still
// at 1080p (see x265Args). Software AV1 and HEVC are used when the viewer
// decodes nothing else or the user forces them (Options.Codec), in the
// order fast SVT-AV1, libx265, libaom, SVT-AV1 at its slow safe preset;
// libopenh264 is the last resort.
func rank() []int {
	return []int{classAV1HW, classHEVCHW, classH264HW, classX264, classSVTFast, classX265, classAOM, classSVTSlow, classOpenH264}
}

// probed is the outcome of trying one encoder on this machine.
type probed struct {
	enc     *encoder // bound to the library version found
	slowSVT bool
	err     error
	at      time.Time
	bin     binStamp // the ffmpeg binary probed
}

type probeKey struct{ ffmpeg, name string }

// Encoder detection runs ffmpeg several times (a listing, then a test
// encode per candidate, most of them GPU encoders without a GPU behind
// them). What it finds is kept while the ffmpeg binary stays the same
// file (path, size and time). A session uses a failed probe however old it
// is; once the session has started, failures older than failedProbeLife
// are tried again in the background (refreshProbes), so that installing a
// driver needs no host restart and delays no session. The host also
// probes once when it starts (warmEncoders). Measured with x264 on a
// 4-core box without a GPU (TestTimingFirstFrame), the first frame of a
// 1080p session came 430-470 ms after the request when detection ran on
// the way, which it did on most sessions, and 140-165 ms when it did not.
const (
	failedProbeLife = 2 * time.Minute
	// listingLife bounds how long a listing is kept when the binary
	// cannot be identified (stat fails).
	listingLife = 2 * time.Minute
)

// binStamp identifies an ffmpeg binary: a rebuilt, upgraded or replaced
// one has a different size or time. ok is false when it could not be read.
type binStamp struct {
	size  int64
	mtime time.Time
	ok    bool
}

func stampOf(ffmpeg string) binStamp {
	fi, err := os.Stat(ffmpeg)
	if err != nil {
		return binStamp{}
	}
	return binStamp{size: fi.Size(), mtime: fi.ModTime(), ok: true}
}

// current reports whether what was learnt about binary b at time at still
// holds for binary now: while it is the same file, or for life where a
// binary cannot be identified.
func (b binStamp) current(now binStamp, at time.Time, life time.Duration) bool {
	if !b.ok || !now.ok {
		return time.Since(at) < life
	}
	return b.size == now.size && b.mtime.Equal(now.mtime)
}

type listing struct {
	names map[string]bool
	at    time.Time
	bin   binStamp
}

var (
	probeMu    sync.Mutex
	probeCache = map[probeKey]probed{}
	listCache  = map[string]listing{}
)

// listEncoders asks ffmpeg which encoders it was built with.
func listEncoders(ctx context.Context, ffmpeg string) (map[string]bool, error) {
	return listEncodersOf(ctx, ffmpeg, stampOf(ffmpeg))
}

func listEncodersOf(ctx context.Context, ffmpeg string, bin binStamp) (map[string]bool, error) {
	if ffmpeg == "" {
		return map[string]bool{}, nil // no ffmpeg: only the encoders in this process (isListed)
	}
	if l, ok := listCache[ffmpeg]; ok && l.bin.current(bin, l.at, listingLife) {
		return l.names, nil
	}
	start := time.Now()
	out, err := nowindow.Set(exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-encoders")).Output()
	if ctx.Err() == nil {
		testRan("ffmpeg's list of encoders", start, problemOf(err))
	}
	if err != nil {
		return nil, fmt.Errorf("running %s -encoders: %v. %s", ffmpeg, err, installHint())
	}
	names := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && strings.HasPrefix(f[0], "V") {
			names[f[1]] = true
		}
	}
	listCache[ffmpeg] = listing{names, time.Now(), bin}
	return names, nil
}

// probe test-encodes with e (a listed GPU encoder often has no GPU or
// driver behind it) and, for SVT-AV1, binds it to the plan for its version.
// What an earlier probe of the same binary found is used instead, failures
// included (see failedProbeLife). Call it with probeMu held.
func probe(ctx context.Context, ffmpeg string, bin binStamp, e *encoder) probed {
	key := probeKey{ffmpeg, e.name}
	if p, ok := probeCache[key]; ok && p.bin.current(bin, p.at, failedProbeLife) {
		return p
	}
	if p, ok := storedProbe(ffmpeg, bin, e, e.name); ok {
		probeCache[key] = p
		return p
	}
	p := runProbe(ctx, ffmpeg, bin, e)
	if ctx.Err() == nil {
		probeCache[key] = p
		keepProbe(ffmpeg, bin, e, e.name, p)
	}
	return p
}

// runProbe is probe without the cache.
func runProbe(ctx context.Context, ffmpeg string, bin binStamp, e *encoder) probed {
	start := time.Now()
	stderr, err := testEncode(ctx, ffmpeg, e, false)
	if ctx.Err() == nil {
		testRan("encoder "+e.name, start, problemOf(err))
	}
	p := probed{enc: e, err: err, at: time.Now(), bin: bin}
	if err == nil && e.name == "libsvtav1" {
		v, text, known := parseSVTVersion(stderr)
		plan := svtPlanFor(v, known)
		bound := *e
		bound.args, bound.version = plan.args, text
		if p.slowSVT = plan.slow(); p.slowSVT {
			bound.warning = fmt.Sprintf("the host's SVT-AV1 %s loses small screen updates in its real-time presets, "+
				"so it runs at slow preset %d: expect a low frame rate (SVT-AV1 3.1+, H.264 or a GPU AV1 encoder avoids this)",
				orUnknown(text), svtSafePreset)
		}
		p.enc = &bound
	}
	return p
}

// refreshing is set while refreshProbes runs.
var refreshing atomic.Bool

// refreshDelay is how long after a session has started refreshProbes
// waits, so that its test encodes do not compete with the session's own
// start. A variable for tests.
var refreshDelay atomic.Int64 // nanoseconds; 5 s unless a test sets it

func init() { refreshDelay.Store(int64(5 * time.Second)) }

// refreshProbes tries again, in the background, the probes of ffmpeg that
// failed more than failedProbeLife ago (and the key frame probe), so that
// an encoder that works now is found by the next session without delaying
// this one. One refresh runs at a time.
func refreshProbes(ffmpeg string) {
	if ffmpeg == "" {
		return
	}
	if !refreshing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer refreshing.Store(false)
		time.Sleep(time.Duration(refreshDelay.Load()))
		ctx := context.Background()
		bin := stampOf(ffmpeg)
		probeMu.Lock()
		var stale []string
		for k, p := range probeCache {
			if k.ffmpeg == ffmpeg && p.err != nil && time.Since(p.at) >= failedProbeLife {
				stale = append(stale, k.name)
			}
		}
		probeMu.Unlock()
		for _, name := range stale {
			base, tenBit := strings.CutSuffix(name, tenBitSuffix)
			e := lookupEncoder(base)
			if e == nil {
				continue
			}
			var p probed
			if tenBit {
				start := time.Now()
				_, err := testEncode(ctx, ffmpeg, e, true)
				testRan("encoder "+e.name+" at 10 bits", start, problemOf(err))
				p = probed{enc: e, err: err, at: time.Now(), bin: bin}
			} else {
				p = runProbe(ctx, ffmpeg, bin, e)
			}
			probeMu.Lock()
			probeCache[probeKey{ffmpeg, name}] = p
			probeMu.Unlock()
			keepProbe(ffmpeg, bin, e, name, p)
			if p.err == nil {
				slog.Debug("desktop: an encoder that failed before works now", "encoder", name)
			}
		}
		refreshKeyForce(ctx, ffmpeg, bin)
	}()
}

// retested are the GPU encoders tested again, or being tested again, after
// a session found that they produced nothing, by ffmpeg and name. Guarded
// by probeMu.
var retested = map[probeKey]bool{}

// retestEncoder tests the GPU encoder name again, in the background, after
// a session found that it produced nothing although its test run had
// passed. Where the test passes again the session's size or its capture
// was the reason, and nothing changes: the encoder is not tested again
// while the host runs. Where it fails, the earlier result was out of date
// (it may be one that an earlier start of the host kept, see
// probestore.go, or the GPU or its driver went away meanwhile): the
// failure replaces it, here and in the file, and sessions from then on
// leave the encoder out without trying it first.
func retestEncoder(ffmpeg, name string) {
	e := lookupEncoder(name)
	if ffmpeg == "" || e == nil || !e.hw || e.vt {
		return
	}
	k, deepKey := probeKey{ffmpeg, name}, probeKey{ffmpeg, name + tenBitSuffix}
	probeMu.Lock()
	p, ok := probeCache[k]
	if retested[k] || !ok || p.err != nil {
		probeMu.Unlock()
		return
	}
	retested[k] = true
	deep, hasDeep := probeCache[deepKey]
	probeMu.Unlock()
	go func() {
		time.Sleep(time.Duration(refreshDelay.Load())) // the session is starting its next encoder now
		ctx := context.Background()
		bin := stampOf(ffmpeg)
		store := func(k probeKey, p probed) {
			probeMu.Lock()
			probeCache[k] = p
			delete(retested, k) // found out of date: test again the next time it fails after working
			probeMu.Unlock()
			keepProbe(ffmpeg, bin, e, k.name, p)
			slog.Info("desktop: an encoder whose test run had passed does not work any more; sessions leave it out",
				"encoder", k.name, "err", p.err)
		}
		if p := runProbe(ctx, ffmpeg, bin, e); p.err != nil {
			store(k, p)
			if hasDeep && deep.err == nil {
				store(deepKey, probed{enc: e, err: p.err, at: p.at, bin: bin})
			}
			return
		}
		if hasDeep && deep.err == nil {
			start := time.Now()
			if _, err := testEncode(ctx, ffmpeg, e, true); err != nil {
				testRan("encoder "+e.name+" at 10 bits", start, problemOf(err))
				store(deepKey, probed{enc: e, err: err, at: time.Now(), bin: bin})
			}
		}
	}()
}

// warming is set once warmEncoders has started.
var warming atomic.Bool

// warmRequests are the codecs that viewers decode, as far as the choice of
// encoder goes: a current viewer decodes all three, a browser without a
// hardware HEVC decoder not that one, a phone or an older viewer no AV1,
// and some only H.264. The encoder for each is found at the host's start.
var warmRequests = [][]string{
	{codecAV1, codecHEVC, codecH264},
	{codecHEVC, codecH264},
	{codecAV1, codecH264},
	{codecH264},
}

// warmEncoders makes, in the background when the host starts, the test
// runs that a session's start would otherwise wait for (newHostSession):
// the encoder for what each kind of viewer decodes, its 10-bit mode, key
// frames on demand, the encoder's timing lines, and what the capture needs
// tested on this system (warmCapture: on Windows, Desktop Duplication and
// each encoder's GPU chain behind it). The first session then finds them
// done. Each test run is logged with the time it took (testRan).
func warmEncoders(ctx context.Context) {
	if !warming.CompareAndSwap(false, true) {
		return
	}
	ffmpeg, err := sessionFFmpeg()
	if err != nil {
		// Again at the next start: ffmpeg may be installed by then.
		warming.Store(false)
		return
	}
	start := time.Now()
	var reqs []encRequest
	var encs []*encoder
	for i, decode := range warmRequests {
		req := encRequest{decode: decode}
		e, err := selectEncoder(ctx, ffmpeg, req)
		if ctx.Err() != nil {
			warming.Store(false) // the host stopped first: the next one tries again
			return
		}
		if err == nil {
			reqs, encs = append(reqs, req), append(encs, e)
			if e.hw && e.pixFmt10 != "" {
				probeTenBit(ctx, ffmpeg, e)
			}
		}
		if i == 0 && (err != nil || !e.vt) {
			// An encoder in this process forces its own key frames;
			// ffmpeg's way only matters to a session that falls back
			// to ffmpeg, which probes it then.
			keyForceWorks(ctx, ffmpeg)
		}
	}
	encStatsWorks(ctx, ffmpeg)
	warmCapture(ctx, ffmpeg, reqs, encs)
	if ctx.Err() != nil {
		warming.Store(false)
		return
	}
	if len(encs) > 0 {
		slog.Info("desktop: the host's test runs are done; sessions start without them",
			"encoder", encs[0].name, "took", time.Since(start).Round(time.Millisecond).String())
	}
	if keptFailure.Load() {
		// Failures that an earlier start of the host kept: tried again
		// now, in the background, as the first session would have them
		// tried (probestore.go).
		refreshProbes(ffmpeg)
	}
}

// selectEncoder picks the encoder for a session: the best-ranked one that
// ffmpeg has, that initialises on this machine, and whose codec the request
// allows.
func selectEncoder(ctx context.Context, ffmpeg string, req encRequest) (*encoder, error) {
	probeMu.Lock()
	defer probeMu.Unlock()
	bin := stampOf(ffmpeg)
	listed, err := listEncodersOf(ctx, ffmpeg, bin)
	if err != nil {
		return nil, err
	}
	if req.forced != "" {
		e := lookupEncoder(req.forced)
		if e == nil || !isListed(listed, e) {
			return nil, fmt.Errorf("ffmpeg at %s has no %s encoder", ffmpeg, req.forced)
		}
		p := probe(ctx, ffmpeg, bin, e)
		if p.err != nil {
			return nil, fmt.Errorf("encoder %s does not work on this host: %v", e.name, p.err)
		}
		return p.enc, nil
	}
	var tried []string
	// slowSVT is the version of an SVT-AV1 passed over as too slow. It is
	// only ever probed once no H.264 encoder qualified (an AV1-only
	// viewer, or a forced AV1), so its warning reaches the hello only
	// when SVT-AV1 or the libaom fallback is what the session gets.
	var slowSVT string
	for _, class := range rank() {
		for _, e := range encoders {
			if !isListed(listed, e) || !req.allows(e.codec) || slices.Contains(req.exclude, e.name) {
				continue
			}
			// The class of libsvtav1 is only known once probed; for the
			// others, skip without probing.
			if e.name != "libsvtav1" && classOf(e, false) != class {
				continue
			}
			if e.name == "libsvtav1" && class != classSVTFast && class != classSVTSlow {
				continue
			}
			p := probe(ctx, ffmpeg, bin, e)
			if p.err != nil {
				if class != classSVTSlow {
					tried = append(tried, fmt.Sprintf("%s (%v)", e.name, p.err))
				}
				continue
			}
			if classOf(p.enc, p.slowSVT) != class {
				slowSVT = orUnknown(p.enc.version)
				continue
			}
			if slowSVT != "" && class != classSVTSlow {
				bound := *p.enc
				bound.warning = fmt.Sprintf("the host's SVT-AV1 %s loses small screen updates in its real-time presets; "+
					"using %s instead (SVT-AV1 3.1+ or a GPU AV1 encoder gives AV1 at full speed)",
					slowSVT, e.name)
				return &bound, nil
			}
			return p.enc, nil
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var names []string
	for _, c := range []string{codecAV1, codecHEVC, codecH264} {
		if req.allows(c) {
			names = append(names, codecName(c))
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("the viewer cannot decode the requested codec (it decodes %s)", strings.Join(req.decode, ", "))
	}
	what := names[len(names)-1]
	if len(names) > 1 {
		what = strings.Join(names[:len(names)-1], ", ") + " or " + what
	}
	msg := fmt.Sprintf("ffmpeg at %s has no working %s encoder", ffmpeg, what)
	if ffmpeg == "" {
		msg = fmt.Sprintf("%s, and no %s encoder works in the host itself", ffmpegMissing, what)
	}
	if len(tried) > 0 {
		msg += " (tried " + strings.Join(tried, "; ") + ")"
	}
	return nil, errors.New(msg + ". Install an ffmpeg build with libsvtav1, libaom or libx264 (" + installHint() +
		"), or use a GPU encoder and its driver.")
}

// isListed says whether e is there to use: in ffmpeg's list, or for the
// encoders in this process, where vtListed says so.
func isListed(listed map[string]bool, e *encoder) bool {
	if e.vt {
		return vtListed()
	}
	return listed[e.name]
}

// codecName is how people know a codec family.
func codecName(c string) string {
	switch c {
	case codecAV1:
		return "AV1"
	case codecHEVC:
		return "HEVC"
	case codecH264:
		return "H.264"
	}
	return c
}

// testEncode encodes a few frames of a synthetic source with exactly the
// options a session would use (10-bit ones with tenBit) and returns what
// the encoder printed. HEVC goes into FLV as in a session, which an ffmpeg
// older than 6.1 cannot do.
func testEncode(ctx context.Context, ffmpeg string, e *encoder, tenBit bool) (string, error) {
	if e.vt {
		return "", vtTestEncode(e.codec == codecHEVC, tenBit)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := nowindow.Set(exec.CommandContext(ctx, ffmpeg, testEncodeArgs(e, tenBit)...))
	// SVT-AV1 prints its version banner at its own "info" level; make sure
	// an inherited SVT_LOG does not silence it.
	cmd.Env = append(os.Environ(), "SVT_LOG=3")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New(lastLine(stderr.String(), err.Error()))
	}
	return stderr.String(), nil
}

// testEncodeArgs is the command line of testEncode's run of ffmpeg for e.
// A result is kept for these arguments (probestore.go): where a later
// version of this program tests the encoder in another way, it tests
// again.
func testEncodeArgs(e *encoder, tenBit bool) []string {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
	if e.preInput != nil {
		args = append(args, e.preInput()...)
	}
	p := encParams{fps: 30, bitrate: 1_000_000, gop: 60, pixels: 320 * 240, tenBit: tenBit}
	color := e.cpuColor(p.pixels, p.fps)
	pixFmt := e.pixFmt
	if tenBit {
		pixFmt = e.pixFmt10
	}
	args = append(args, "-f", "lavfi", "-i", "color=c=gray:s=320x240:r=30,format=bgr0", "-frames:v", "3",
		"-vf", "scale=flags=bilinear"+color.scaleOpts()+","+pixFmt)
	args = append(args, e.args(p)...)
	args = append(args, color.encArgs()...)
	if e.codec == codecHEVC {
		return append(args, "-flvflags", "no_duration_filesize", "-f", "flv", "pipe:1")
	}
	return append(args, "-f", "null", "-")
}

// probeTenBit reports whether e encodes 10-bit video on this machine,
// test-encoding once per ffmpeg binary like probe (cached under the
// encoder's name with "/10").
func probeTenBit(ctx context.Context, ffmpeg string, e *encoder) error {
	if e.pixFmt10 == "" {
		return errors.New("no 10-bit mode")
	}
	probeMu.Lock()
	defer probeMu.Unlock()
	bin := stampOf(ffmpeg)
	key := probeKey{ffmpeg, e.name + tenBitSuffix}
	if p, ok := probeCache[key]; ok && p.bin.current(bin, p.at, failedProbeLife) {
		return p.err
	}
	if p, ok := storedProbe(ffmpeg, bin, e, key.name); ok {
		probeCache[key] = p
		return p.err
	}
	start := time.Now()
	_, err := testEncode(ctx, ffmpeg, e, true)
	if ctx.Err() == nil {
		testRan("encoder "+e.name+" at 10 bits", start, problemOf(err))
		p := probed{enc: e, err: err, at: time.Now(), bin: bin}
		probeCache[key] = p
		keepProbe(ffmpeg, bin, e, key.name, p)
	}
	return err
}

// tenBitSuffix marks the probe cache entries of 10-bit test encodes.
const tenBitSuffix = "/10"

func orUnknown(s string) string {
	if s == "" {
		return "(unknown version)"
	}
	return s
}

func lastLine(s, fallback string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return fallback
}
