package desktop

import (
	"context"
	"fmt"
	"image"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"github.com/readori/RemoHop/internal/nowindow"

	"github.com/readori/RemoHop/internal/svc/screenshot"
	"github.com/readori/RemoHop/internal/unattended"

	"github.com/readori/RemoHop/internal/dpiaware"
	"github.com/readori/RemoHop/internal/dxgi"
)

var (
	user32               = windows.NewLazySystemDLL("user32.dll")
	procGetSystemMetrics = user32.NewProc("GetSystemMetrics")
)

// Windows capture prefers the Desktop Duplication API through ffmpeg's
// ddagrab source (ffmpeg 6.0+), downloading the GPU frames for the encoder.
// Desktop Duplication needs a D3D11 device and a real output: on a machine
// without one (a virtual machine with only the basic display adapter, some
// remote sessions) ddagrab fails to start, so the host test-runs it once and
// otherwise falls back to gdigrab (GDI BitBlt), which works everywhere a
// desktop exists but is slower and does not capture some protected content.
// REMOHOP_WIN_CAPTURE=ddagrab or gdigrab forces one of them. The host must run
// in the interactive user session (not as a session-0 service) to see the
// desktop.
func discoverCaptureMonitor(display, fps int) (captureSpec, error) {
	// Physical pixels on every monitor, as ddagrab and gdigrab capture them
	// (GetSystemMetrics below and the monitor list would otherwise be
	// scaled when nothing in the process had set the awareness yet).
	dpiaware.Enable()
	// idx numbers the monitor as the screenshot service does (gdigrab's
	// area comes from that list); out is its Desktop Duplication output.
	idx := 0
	if display > 0 {
		idx = display - 1
	}
	out, outErr := ddaOutput(windowsMonitors(), idx)
	backend := strings.ToLower(os.Getenv("REMOHOP_WIN_CAPTURE"))
	var ddaErr string
	switch backend {
	case "gdigrab":
	case "ddagrab":
		backend = "ddagrab"
		if out < 0 {
			out = idx // forced: as asked, and ffmpeg says if it fails
		}
	default:
		backend = "ddagrab"
		if out < 0 {
			ddaErr, backend = outErr, "gdigrab"
			break
		}
		// While the secure desktop is shown nothing can be duplicated;
		// a probe now would keep the host on GDI for failedProbeLife.
		// The session waits for the screen to come back instead.
		if secureDesktop() != "" {
			break
		}
		if ffmpeg, err := ffmpegPath(); err == nil {
			if ddaErr = ddagrabProblem(ffmpeg, out); ddaErr != "" {
				backend = "gdigrab"
			}
		}
	}
	if backend == "gdigrab" {
		return gdigrabSpec(idx, fps, ddaErr)
	}
	spec := captureSpec{
		input:     ddagrabInput(out, fps, 1),
		noCursor:  ddagrabInput(out, fps, 0),
		filter:    "hwdownload,format=bgra",
		gpu:       func(e *encoder, w, h int, crop Region) (string, bool) { return ddagrabGPUChain(out, e, w, h, crop) },
		gpuFailed: func(e *encoder) { forgetGPUChain(out, e) },
		backend:   "ddagrab",
	}
	if os.Getenv("REMOHOP_WIN_CAPTURE") == "" {
		// A Desktop Duplication that starts but never delivers a picture
		// (the session then has nothing to show; see stall.go) is
		// replaced by GDI for the session, and for the next sessions
		// while the probe's failure would be remembered.
		spec.fallback = func() (captureSpec, error) {
			return gdigrabSpec(idx, fps, "it delivered no picture in this session")
		}
		spec.primaryFailed = func() { forgetDDAGrab(out, "it delivered no picture in a session") }
	}
	if idx == 0 {
		// SM_CXSCREEN/SM_CYSCREEN: the primary monitor, which is what
		// absolute SendInput coordinates address.
		w, _, _ := procGetSystemMetrics.Call(0)
		h, _, _ := procGetSystemMetrics.Call(1)
		spec.width, spec.height = int(w), int(h)
	}
	return spec, nil
}

// ddaOutput is the Desktop Duplication output (ddagrab's output_idx) that
// shows monitor idx of ds (the screenshot service's list), or -1 and why
// there is none: the monitor is on another graphics adapter than the
// default one, which is the only one ddagrab duplicates from. Where the
// outputs or the monitors cannot be listed it is idx, as the two lists
// usually agree, and the test run says whether it works.
func ddaOutput(ds []DisplayInfo, idx int) (int, string) {
	outs, err := dxgi.Outputs()
	if err != nil || idx >= len(ds) {
		return idx, ""
	}
	return outputOf(outs, ds, idx)
}

// outputOf is ddaOutput with the outputs listed: outs from dxgi.Outputs,
// in the same session as ds.
func outputOf(outs []image.Rectangle, ds []DisplayInfo, idx int) (int, string) {
	d := ds[idx]
	if i := dxgi.Index(outs, image.Rect(d.X, d.Y, d.X+d.Width, d.Y+d.Height)); i >= 0 {
		return i, ""
	}
	if len(ds) == 1 {
		// One monitor, which the lists disagree about (scaling, a
		// screen changing): as before, the test run decides.
		return 0, ""
	}
	return -1, fmt.Sprintf("monitor %d is not an output of the default graphics adapter", idx+1)
}

func init() {
	// gdigrab goes on capturing the area it was started with after the
	// screen changed size (a resolution change, or the display driver
	// settling after boot), and ddagrab ends with "Output parameters
	// changed!": either way the session restarts, and captures what is
	// there now. Not for the service's console-session capture (launch),
	// whose monitors this process may not see.
	screenChanged = func(spec captureSpec) bool {
		if spec.launch != nil {
			return false
		}
		return displayChanged(spec, windowsMonitors())
	}
}

// gdigrabSpec captures monitor idx (in the screenshot service's order,
// primary first) with GDI. why is what went wrong with ddagrab ("" when
// GDI was asked for).
func gdigrabSpec(idx, fps int, why string) (captureSpec, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ds, err := screenshot.LocalDisplays(ctx)
	if err != nil {
		return captureSpec{}, err
	}
	if idx >= len(ds) {
		return captureSpec{}, fmt.Errorf("display %d does not exist (the host has %d)", idx+1, len(ds))
	}
	d := ds[idx]
	spec := captureSpec{
		input:    gdigrabInput(fps, d.X, d.Y, d.Width, d.Height, true),
		noCursor: gdigrabInput(fps, d.X, d.Y, d.Width, d.Height, false),
		x:        d.X, y: d.Y, width: d.Width, height: d.Height,
		backend: "gdigrab",
	}
	if why != "" {
		spec.warning = "Windows: Desktop Duplication (ddagrab) does not work here (" + why + "); capturing with GDI (gdigrab), which uses more CPU"
	}
	return spec, nil
}

// ddaPoll is how many times a second ddagrab asks Windows for the next
// frame where that is more often than the session's frame rate, or 0 where
// it asks once a frame.
//
// ddagrab waits for the next desktop frame for up to half a frame period
// (vsrc_ddagrab.c: time_timeout, 8 ms at 60 frames a second and 14 ms at
// 36), and Windows holds the lock of the D3D11 device for the whole of that
// wait. With the GPU chain the video processor and the encoder work on that
// same device, and wait with it. Asked more often, ddagrab waits less each
// time (2 ms at 250, 1 ms at 500, not at all at 1000), and an fps filter
// behind it, still inside the capture device's graph, brings the frames
// back to the session's rate: each one is then the newest frame there was,
// one poll period old at most. The price is a full-frame copy for every
// mouse movement Windows reports between two frames (ddagrab copies the
// desktop for a pointer-only update too), up to this many a second.
//
// For now only on request, with REMOHOP_WIN_DDA_POLL, to measure it on the
// PCs where the GPU chain runs behind: nothing changes without it.
func ddaPoll(fps int) int {
	hz, err := strconv.Atoi(os.Getenv("REMOHOP_WIN_DDA_POLL"))
	if err != nil || hz <= fps || hz > 1000 {
		return 0
	}
	return hz
}

// ddagrabInput captures monitor idx with Desktop Duplication, with the
// mouse pointer (mouse 1) or without (0).
func ddagrabInput(idx, fps, mouse int) []string {
	graph := fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=%d", idx, fps, mouse)
	if hz := ddaPoll(fps); hz > 0 {
		graph = fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=%d,fps=%d", idx, hz, mouse, fps)
	}
	return []string{
		// ddagrab stamps its frames with a monotonic clock counted
		// from its first frame, not with wall-clock time, so the host
		// could not tell when a frame was captured: the viewers then
		// show no latency at all, and the pipeline delay is unknown.
		// The demuxer's wall-clock stamp is taken as the frame leaves
		// the lavfi graph, which holds ddagrab and nothing that keeps
		// a frame longer than one poll period (ddaPoll's fps filter),
		// in microseconds (ddagrab's time base), which is what x11grab
		// and gdigrab give.
		"-use_wallclock_as_timestamps", "1",
		"-f", "lavfi",
		"-i", graph,
	}
}

// gdigrabInput captures an area of the virtual desktop with GDI, with or
// without the mouse pointer.
func gdigrabInput(fps, x, y, w, h int, mouse bool) []string {
	m := "0"
	if mouse {
		m = "1"
	}
	return []string{
		// No -thread_queue_size: gdigrab is not a threaded demuxer and
		// ffmpeg rejects the option for it.
		"-f", "gdigrab",
		"-framerate", fmt.Sprint(fps),
		"-draw_mouse", m,
		"-offset_x", fmt.Sprint(x), "-offset_y", fmt.Sprint(y),
		"-video_size", fmt.Sprintf("%dx%d", w, h),
		"-i", "desktop",
	}
}

type ddaProbe struct {
	problem string
	at      time.Time
}

type ddaKey struct {
	ffmpeg string
	idx    int
	where  int64 // probeWhere
}

// probeWhere is where test runs of ddagrab run: in this process's session
// (-1), or, for the Windows service, in the console session (its number),
// where the screen is. A probe's result holds for that place only.
func probeWhere() int64 {
	if !unattended.Active() {
		return -1
	}
	s, ok := unattended.ConsoleSession()
	if !ok {
		return -2 // no session on the console: probes fail
	}
	return int64(s)
}

// probeOutput runs ffmpeg for a test run where probeWhere says and returns
// its output and error output. A variable for tests.
var probeOutput = func(ctx context.Context, ffmpeg string, args []string) ([]byte, error) {
	if unattended.Active() {
		return unattended.RunInConsole(ctx, ffmpeg, args)
	}
	return nowindow.Set(exec.CommandContext(ctx, ffmpeg, args...)).CombinedOutput()
}

var (
	ddaMu    sync.Mutex
	ddaCache = map[ddaKey]ddaProbe{}
)

// ddagrabProblem test-runs ddagrab for one frame and returns why it does
// not work ("" if it does). A success is remembered for the life of the
// process, a failure for failedProbeLife.
func ddagrabProblem(ffmpeg string, idx int) string {
	ddaMu.Lock()
	defer ddaMu.Unlock()
	k := ddaKey{ffmpeg, idx, probeWhere()}
	if p, ok := ddaCache[k]; ok && (p.problem == "" || time.Since(p.at) < failedProbeLife) {
		return p.problem
	}
	p := ddaProbe{problem: runDDAProbe(ffmpeg, idx, true), at: time.Now()}
	if p.problem != "" {
		// Once per probe (the result is cached for the sessions
		// that follow): say why the host captures with GDI.
		slog.Info("desktop: Desktop Duplication (ddagrab) failed its start-up probe; capturing with GDI (gdigrab)",
			"output", idx, "reason", p.problem, "retry_after", failedProbeLife)
	}
	ddaCache[k] = p
	return p.problem
}

// warmDDAGrab is ddagrabProblem at the host's start (warmCapture), and
// reports whether Desktop Duplication is known to work. The test is run
// once, without waiting for a screen that is coming back on (nothing asked
// for it to), and only a success is kept: a host starts with the PC, when
// the screen may be off or locked, and a failure kept from then would put
// a session that comes within failedProbeLife on GDI, although it wakes
// the screen first and Desktop Duplication would work for it.
func warmDDAGrab(ffmpeg string, idx int) bool {
	ddaMu.Lock()
	defer ddaMu.Unlock()
	k := ddaKey{ffmpeg, idx, probeWhere()}
	if p, ok := ddaCache[k]; ok {
		return p.problem == ""
	}
	if runDDAProbe(ffmpeg, idx, false) != "" {
		return false
	}
	ddaCache[k] = ddaProbe{at: time.Now()}
	return true
}

// runDDAProbe is the test run of ddagrab itself: one frame, downloaded.
// wake: a display that the session has just asked Windows to turn back on
// (keepDisplayOn) may not be there yet, and the test is run again.
func runDDAProbe(ffmpeg string, idx int, wake bool) string {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := func() ([]byte, error) {
		return probeOutput(ctx, ffmpeg, []string{"-hide_banner", "-nostdin", "-loglevel", "error",
			"-f", "lavfi", "-i", fmt.Sprintf("ddagrab=output_idx=%d:framerate=10", idx),
			"-frames:v", "1", "-vf", "hwdownload,format=bgra", "-f", "null", "-"})
	}
	var out []byte
	var err error
	name := fmt.Sprintf("Desktop Duplication of output %d", idx)
	if wake {
		out, err = afterWake(run, func() bool { return displayAwake.justAsked(ddaWakeFor) }, ddaWakeTries, ddaWakeWait)
	} else {
		name += ", at the host's start"
		out, err = run()
	}
	problem := ""
	if err != nil {
		problem = ddaReason(string(out), err)
	}
	testRan(name, start, problem)
	return problem
}

// forgetDDAGrab records that ddagrab did not work on monitor idx in a
// session, as a failed probe would: sessions started in the next
// failedProbeLife capture with GDI.
func forgetDDAGrab(idx int, why string) {
	ffmpeg, err := ffmpegPath()
	if err != nil {
		return
	}
	ddaMu.Lock()
	ddaCache[ddaKey{ffmpeg, idx, probeWhere()}] = ddaProbe{problem: why, at: time.Now()}
	ddaMu.Unlock()
}

// ddaReason picks the informative line of ddagrab's error output (the last
// line is usually just "Error opening input files").
func ddaReason(out string, err error) string {
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.Contains(l, "Failed to") {
			if i := strings.Index(l, "] "); i >= 0 {
				l = l[i+2:]
			}
			return l
		}
	}
	return lastLine(out, err.Error())
}

// GPU encoders can take Desktop Duplication's frames where they are, in
// video memory, instead of the default chain: download every frame to
// system memory (hwdownload: 8 MB a frame at 1080p, 33 MB at 4K), convert
// it from BGRA to NV12 on one CPU core (swscale) and upload it again for the
// encoder. At 1440p and 4K that round trip is what keeps 60 fps out of
// reach and adds milliseconds to every frame. NVENC and AMF encode BGRA
// D3D11 textures themselves (ffmpeg's own ddagrab example feeds h264_nvenc
// directly); Quick Sync takes the frames mapped into its device, converted
// to NV12 by its video processor or, where that processor cannot make the
// NV12 texture (Skylake's HD 520: "Could not create the texture
// (80070057)"), as they are: the encoder converts BGRA itself
// (qsvDirectChain). NVENC and Quick Sync's encoder convert RGB with BT.601
// at limited range, Quick Sync's processor is told to produce limited-range
// BT.709 and AMF's encoder converts as its colour options say (gpuColor and
// colorMode). A chain is used only after a test run of ddagrab into the
// session's encoder works on this machine (cached like the ddagrab probe;
// the alternatives are tried in order), and only when the picture is not
// scaled or the chain can scale.
//
// The chains are 8-bit: a 10-bit session uses the default chain, which
// converts to the encoder's 10-bit format on the CPU.
var ddagrabGPU = map[string][]string{
	"h264_nvenc": {""},
	"hevc_nvenc": {""},
	"av1_nvenc":  {""},
	"h264_amf":   {""},
	"hevc_amf":   {""},
	"av1_amf":    {""},
	"h264_qsv":   {qsvVPPChain, qsvDirectChain},
	"hevc_qsv":   {qsvVPPChain, qsvDirectChain},
	"av1_qsv":    {qsvVPPChain, qsvDirectChain},
}

type gpuKey struct {
	ffmpeg, enc string
	idx         int
	where       int64 // probeWhere
}

// gpuProbe is what the test runs found for one encoder: the chain that
// works (problem ""), or why none did.
type gpuProbe struct {
	chain   string
	problem string
	at      time.Time
}

var (
	gpuMu    sync.Mutex
	gpuCache = map[gpuKey]gpuProbe{}
)

// ddagrabGPUChain returns the filter chain that feeds e from ddagrab's GPU
// frames, scaled to w x h if w is not 0 from the region crop of the screen
// (zero: all of it), and whether that works here. REMOHOP_WIN_GPU_CHAIN=0
// turns it off.
func ddagrabGPUChain(idx int, e *encoder, w, h int, crop Region) (string, bool) {
	chains, known := ddagrabGPU[e.name]
	if !known || os.Getenv("REMOHOP_WIN_GPU_CHAIN") == "0" {
		return "", false
	}
	ffmpeg, err := ffmpegPath()
	if err != nil {
		return "", false
	}
	gpuMu.Lock()
	defer gpuMu.Unlock()
	k := gpuKey{ffmpeg, e.name, idx, probeWhere()}
	p, ok := gpuCache[k]
	if !ok || (p.problem != "" && time.Since(p.at) >= failedProbeLife) {
		// What an earlier host found to work is taken without a test
		// run (probestore.go), the first time this one asks: in this
		// session of Windows only, and only a chain this version still
		// offers.
		bin := stampOf(ffmpeg)
		kept, isKept := "", false
		if !ok && k.where == -1 {
			var run string
			kept, run, isKept = storedGPUChain(ffmpeg, bin, e.name, idx)
			isKept = isKept && slices.Contains(chains, kept) && run == runOf(gpuChainArgs(idx, e, kept))
		}
		p = gpuProbe{at: time.Now()}
		if isKept {
			p.chain = kept
		}
		for _, chain := range chains {
			if isKept {
				break
			}
			start := time.Now()
			problem := probeGPUChain(ffmpeg, idx, e, chain)
			testRan(fmt.Sprintf("%s fed the GPU's frames of output %d (%s)", e.name, idx, gpuChainName(chain)), start, problem)
			if problem == "" {
				p.chain, p.problem = chain, ""
				if k.where == -1 {
					keepGPUChain(ffmpeg, bin, e.name, idx, chain, runOf(gpuChainArgs(idx, e, chain)))
				}
				break
			}
			slog.Debug("desktop: GPU chain does not work here", "encoder", e.name, "chain", chain, "problem", problem)
			if p.problem == "" {
				p.problem = problem // the first chain's reason is the informative one
			}
		}
		gpuCache[k] = p
	}
	if p.problem != "" {
		return "", false
	}
	return scaleGPUChain(p.chain, w, h, crop)
}

// gpuChainName says what a GPU chain does, for the log.
func gpuChainName(chain string) string {
	switch {
	case chain == "":
		return "as they are"
	case strings.Contains(chain, "vpp_qsv"):
		return "converted by Quick Sync's video processor"
	}
	return "mapped into the encoder's device"
}

// probeGPUChain test-runs ddagrab through chain into e and returns why it
// does not work ("" if it does). A variable for tests.
var probeGPUChain = func(ffmpeg string, idx int, e *encoder, chain string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := probeOutput(ctx, ffmpeg, gpuChainArgs(idx, e, chain))
	if err != nil {
		return lastLine(string(out), err.Error())
	}
	return ""
}

// gpuChainArgs is the command line of probeGPUChain's run of ffmpeg. A
// chain that worked is kept for these arguments (probestore.go).
func gpuChainArgs(idx int, e *encoder, chain string) []string {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("ddagrab=output_idx=%d:framerate=10", idx), "-frames:v", "3"}
	if chain != "" {
		args = append(args, "-vf", chain)
	}
	args = append(args, e.args(encParams{fps: 10, bitrate: 2_000_000, gop: 20})...)
	args = append(args, gpuColor(e, chain).encArgs()...)
	return append(args, "-f", "null", "-")
}

// forgetGPUChain records that a session's encoder failed on the GPU chain,
// so the next start uses the default one.
func forgetGPUChain(idx int, e *encoder) {
	ffmpeg, err := ffmpegPath()
	if err != nil {
		return
	}
	gpuMu.Lock()
	gpuCache[gpuKey{ffmpeg, e.name, idx, probeWhere()}] = gpuProbe{problem: "failed in a session", at: time.Now()}
	gpuMu.Unlock()
	forgetStoredGPUChain(ffmpeg, e.name, idx)
}
