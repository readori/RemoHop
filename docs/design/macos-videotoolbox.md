# macOS host: VideoToolbox encoding without ffmpeg in the video path

Status: proposal, nothing built yet. Item 3 of the list of gaps against other
remote desktop apps. It builds on item 2
([macos-screencapturekit.md](macos-screencapturekit.md), #246 and #247) but
does not need it: it works with either hub producer. This document replaces
the sketch in that design's "Later: item 3", and reverses one of its choices
(the encoder goes behind `hostSession`, not `provided.go`; see
[Where VideoToolbox plugs in](#where-videotoolbox-plugs-in)).

## The problem

A Mac host encodes every session with its own ffmpeg (`h264_videotoolbox` or
`hevc_videotoolbox`, `encoder.go`) reading the capture hub's NV12 frames
from a pipe (`capture_darwin.go` sets `spec.attach`; `capture_hub.go`). The
ffmpeg RemoHop installs on macOS (Martin Riedl's builds) has no libzmq, so
the hub writes Matroska and key frames go in band through the timestamps'
parity (`mkvpipe.go`, `newInbandKeyForcer` in `keyforce.go`). That works for
key frames, and only for them:

- **Every rate change is a restart.** The frame rate in place (`rate.go`)
  needs zmq: `startEncoder` gives it only when `!kf.inband`. So each step of
  `onCongestion`, `adapt` and `fitRate` starts a new ffmpeg with a key
  frame, on a path that just showed congestion (what `rate.go` was written
  to stop on Linux).
- **Every change of region is a restart.** `roiCommand` (`roi.go`) needs
  `p.roiCmd`, which needs `!kf.inband`. A viewer who zooms waits for a new
  encoder each time (spaced by `roiGap`). `docs/en/remote-desktop.md` lists
  VideoToolbox among the encoders that take a region by command; with the
  ffmpeg installed on Macs that is not what happens.
- **A process and a pipe per session.** Each viewer costs an ffmpeg that
  reads 3 MB (1080p) to 12 MB (4K) a frame from a pipe and scales with
  swscale on the CPU, to reach the hardware encoder the host could call.

VideoToolbox does all of it on a running session: the bitrate changes
between two frames, `ForceKeyFrame` makes one given frame a key frame, and
the host picks which frames go in and how they are cropped. The iOS
broadcast extension already encodes this way in Swift
(`mobile/ios/RemoHopBroadcast/H264Encoder.swift`); its settings are reused.

Baseline today, end to end on the owner's Mac: about 31 fps for 30 fps asked,
AVFoundation into the hub into ffmpeg `h264_videotoolbox`.

The constraints are item 2's (`CGO_ENABLED=0`, the byte-identical macOS
rebuild, purego v0.11.3): VideoToolbox is called in the host process through
purego, as ScreenCaptureKit is.

## Where VideoToolbox plugs in

Two ways were weighed.

**(a) A VT encoder behind the session machinery, fed from the hub.** The
hub keeps one capture per display; a session's encoder is either an ffmpeg
(today) or an in-process VT session reading the hub's frames directly, with
no pipe. Crop and scale run in `VTPixelTransferSession`.

**(b) SCK pixel buffers straight into VT, output through `provided.go`'s
`PushFrame`.** This is what the phone apps do. It saves the hub's copy of
each frame.

**Decision: (a).** `provided.go` is built for a device with one screen and
one encoder for every viewer. Taking it for a Mac would lose, or have to
re-create inside `provided.go`:

- per-viewer rates: `Screen.wantLocked` gives every viewer the bitrate of the
  most constrained one and the largest size any asks for, where each
  `hostSession` adapts on its own (`adapt.go`, `pathctl.go`, `fpsCeil`);
- regions (`roi.go`): `provided.go` offers none;
- the pointer messages: `providedSession` never sets `Hello.Cursor`, and the
  pointer in or out of the picture is the hub's (`hubShowsCursor`);
- several displays: `providedSession` refuses `Display > 1`
  ("this device has one screen");
- the stall handling and encoder fallback (`stall.go`, `fallbackEncoder`).

Re-creating those would duplicate `host.go`. (b) also forces
a needless format round trip: VT outputs length-prefixed NAL units and its
format description holds the `avcC`/`hvcC` record, which is exactly what
`hostSession.classify` already takes from FLV (`h264.go`: "the avcC
configuration record ... and frames as length-prefixed NAL units").
`PushFrame` takes Annex B, which `parseAnnexB` turns back into length-prefixed
units. With (a) there is **no Annex B at all**.

What (b) saves, the CPU copy out of the `CVPixelBuffer` (0.3–0.44 ms at
1080p in the item 2 spike), (a) can save later in the same shape (step 5).
And (a) works with today's AVFoundation producer too, so VT does not wait
for SCK to become the default.

## Design

### What a session's encoder becomes

Today `startEncoder` (`host.go`) builds ffmpeg arguments (`argsFor`), starts
the process, and `readEncoder` turns its FLV or IVF into `encFrame`s on
`h.frames` and its end into an `encExit` on `h.exits`. The rest of the
session sees an `encProc` and its `keyForcer`. The split:

1. **Plan** (shared): what `startEncoder` and `argsFor` decide now apart
   from the command line: encoder, fps, bitrate and encoder bitrate, the
   rate the encoder passes (`startRates`), GOP (`gopFrames`), region
   (`roiArgs`), pointer in or out (`cursorArgs`), 10 bits (`tenBitArgs`),
   stream size (`streamSize`), colour. It becomes a value, `encPlan`, which
   `encConfig` (stall.go) is mostly made of already.
2. **Launch** (per backend): `ffmpegBackend` is today's code unchanged
   (`argsFor`, `exec`, `readEncoder`, `spec.launch` for the Windows
   service). `vtBackend` (darwin only) opens a hub reader and a VT session.
   Both return an `encProc` and report through the same two channels with
   the same generation, so make before break (`h.next`, `onNextFrame`),
   `onEncoderExit` and the stall watchdog do not change.
3. **Control** of a running encoder: the calls the session makes on
   `p.kf` today (`request`, `requestRegion`, `roiDone`, `setRate`,
   `rateDone`/`rateBroken`, `connected`/`broken`, `close`) move behind an
   interface `encCtl` on `encProc`. `keyForcer` implements it as it is. Two
   things are added: `setBitrate(int64) bool` (false for ffmpeg: a restart,
   as now) and capabilities (`bitrateInPlace`, `fpsInPlace`,
   `regionInPlace`), which `inPlace`, `served`, `roiCommand` and
   `canForce` read instead of `kf.inband`, `rateOK` and `roiCmd`.
4. `encFrame` gets `roiSeq`: the VT backend knows which frame carried a new
   crop (it chose it), so `roiKeyFrame` matches on that instead of the
   timestamp parity when it is set.

`encoder` (the table in `encoder.go`) gets a `backend` field. Two entries,
`vt_hevc` (class `classHEVCHW`) and `vt_h264` (class `classH264HW`), are
added on darwin ahead of `hevc_videotoolbox` and `h264_videotoolbox`, so
`selectEncoder`'s order within a class prefers them. They are "listed" when
`VTCopyVideoEncoderList` has a hardware encoder for the codec, probed by a
short in-process test encode (cached like `probe`), and allowed only when the
capture has an in-process hub reader (below). `--encoder vt_h264` forces one.

What stays ffmpeg only: AV1 (no VT AV1 encoder on Macs today; an `av01`
entry in `VTCopyVideoEncoderList` would be one more row), the software
encoders, `REMOHOP_MAC_DIRECT_CAPTURE=1` (no hub, so no VT), the unattended
service's capture, the AVFoundation producer until SCK is the default, sound
(Opus, `audio.go`), and everything on Linux and Windows. ffmpeg stays
installed on a Mac; an ffmpeg-free host is not a goal here (risk 7).

### The hub's in-process readers

`captureSpec` gets `frames func(fps int, cursor bool) (hubReader, release
func(), error)`, set by `capture_darwin.go` wherever `attach` uses the hub
(the AVFoundation producer and, with #247, `sckProducer`). A `hubReader` is a
`hubSub` without a pipe: `deliverLocked` already hands each subscriber a
`hubItem` with its own reference on `latest`; for an in-process reader
there is no `write` goroutine, the VT feeder takes from `latest` and calls
`release` when done. Rate division (`take`), idle-frame repeats of a sparse
producer, the pointer choice (`cursorWanted`) and `hubLinger` are unchanged.
`fed` counts what the feeder took, for `stall.go`.

On darwin the hub's frame pool allocates with `syscall.Mmap` instead of
`make`, so the memory handed to CoreVideo is never Go heap.

### The VT session through purego (`vt_darwin.go`)

Loading follows `sckLoadOnce`: the frameworks, functions and `CFStringRef`
keys (`kVTCompressionPropertyKey_*`, ...) once per process; the CF helpers
SCK already loads move to a shared `cf_darwin.go`.

**Creating.** `VTCompressionSessionCreate(nil, w, h, 'avc1' | 'hvc1',
spec, srcAttrs, nil, vtOutputCB, refcon, &s)`, with:

- `spec`: `RequireHardwareAcceleratedVideoEncoder` (what `-allow_sw 0`
  means today) and `EnableLowLatencyRateControl`. As in the iOS encoder, a
  session that cannot be made in low-latency mode is made again without it.
- `srcAttrs`: `'420v'`, the stream size, `IOSurfaceProperties: {}`, so the
  session's pixel buffer pool gives IOSurface buffers.
- Properties (`VTSessionSetProperty`, each failure logged as the iOS
  encoder does): `RealTime` true; `ProfileLevel` H.264 High (Constrained
  High in low-latency mode, as iOS) or HEVC Main / Main10 AutoLevel;
  `AllowFrameReordering` false (`-bf 0`); `MaxFrameDelayCount` 0;
  `ExpectedFrameRate` the session's fps; `MaxKeyFrameInterval`
  `gopFrames(true)`; `AverageBitRate` the plan's bitrate;
  `DataRateLimits` `[vbvBits(p)/8, vbvBits(p)/bitrate]` (bytes, seconds:
  the same burst bound as `-bufsize`, fast path included);
  `ColorPrimaries`, `TransferFunction`, `YCbCrMatrix` BT.709. The range is
  limited because the buffers are `'420v'`, as `hubColor` is; the VUI says
  so, as ffmpeg's `color.encArgs()` makes it say today.
- `VTCompressionSessionPrepareToEncodeFrames`.

**The output callback.** `purego.NewCallback` slots are few and never
freed, so `vtOutputCB` is made once per process. `outputCallbackRefCon` is
a small integer (never a Go pointer) indexing `vtSessions`, a map under a
mutex, as `sckStreams` routes SCK output. `sourceFrameRefCon` is the frame's
sequence number, indexing a ring with its capture time, the time it went
into VT and its `roiSeq`. Arguments are declared `uintptr` and narrowed.

In the callback, on VT's thread, and short:

- `status != 0`: the session's error (`kVTInvalidSessionErr` after sleep or
  a GPU change is the expected one) goes to the feeder, which ends the
  encoder with an `encExit` (the session restarts it, `onEncoderExit`).
- `kVTEncodeInfo_FrameDropped` with no buffer: counted for Stats; VT never
  coded it, so the stream stays decodable.
- Otherwise: `CMSampleBufferGetFormatDescription`; when it differs from the
  last one, its `SampleDescriptionExtensionAtoms` `avcC` or `hvcC` bytes are
  copied into a config `encFrame` (fallback:
  `CMVideoFormatDescriptionGet{H264,HEVC}ParameterSetAtIndex` into
  `buildAVCC` (`annexb.go`) or `hvccFromNALs` (`hevc.go`); the NAL length it
  reports must be 4). Then `CMSampleBufferGetDataBuffer` and
  `CMBlockBufferCopyDataBytes` copy the access unit into a Go slice: that
  is the `encFrame` data, length-prefixed as from FLV. `ptsUS` is the
  capture time from the ring, `encAt` the time it went into VT.
- The frame goes onto a per-encoder buffered channel without blocking; a
  goroutine moves it to `h.frames` as `readEncoder`'s `push` does. If that
  channel is full the frame is dropped and the feeder forces the next key
  frame, so VT's thread never waits on a session. Nothing the callback did
  not retain is released; the sample buffer is not kept.

**Encoding a frame** (one feeder goroutine per encoder, which also applies
every property change, so "new bitrate, then frame N" needs no lock):

1. Take a `hubItem`; skip it unless due at the encoder's rate (`rateExpr`
   in Go).
2. Wrap its planes with `CVPixelBufferCreateWithPlanarBytes`, no release
   callback, valid only for this call.
3. If a crop is set, attach `kCVImageBufferCleanApertureKey` to it. Then
   `VTPixelTransferSessionTransferImage` into a buffer from
   `VTCompressionSessionGetPixelBufferPool`, with `ScalingMode`
   `CropSourceToCleanAperture`, `RealTime`, and BT.709 destination keys
   (same matrix and range in and out: no conversion). For 10-bit, the pool
   is `'x420'` and the transfer converts, as swscale converts to `p010le`
   today. Release the wrapper and the hub reference.
4. `VTCompressionSessionEncodeFrame(s, pb, pts, dur, props, seq, &flags)`:
   `pts` is the capture time in µs (timescale 1,000,000) and `dur` one
   frame period, both `CMTime` by value (24 bytes; purego already passes
   `sckCMTime` by value to `setMinimumFrameInterval:`). `props` is nil, or
   one immutable dictionary `{ForceKeyFrame: true}` made once per process.
   The pool buffer is released after the call; VT holds its own retain.

**Stopping.** `VTCompressionSessionCompleteFrames(s, kCMTimeInvalid)`,
`VTCompressionSessionInvalidate`, `CFRelease`, then the map entry is removed,
so a callback still in flight finds nothing. Same for the transfer session.

### What changes for the session

| | ffmpeg on a Mac today | VT |
|---|---|---|
| key frame on demand | in band, parity of the Matroska timestamps | `ForceKeyFrame` on the next frame |
| bitrate change | restart | `AverageBitRate` and `DataRateLimits` in place |
| frame rate change | restart | the feeder passes fewer frames, `ExpectedFrameRate` updated |
| region change | restart | new clean aperture on the next frame, forced key frame, `roiSeq` |
| first region | restart | in place |
| stream size, codec, 10 bits | restart | restart (a new VT session, make before break) |
| display or display mode | restart | restart (new hub reader) |
| pointer in or out of the picture | restart | restart (rare; the hub's choice, unchanged) |
| encode time | from ffmpeg's stderr line | exact: enqueue to callback |

`checkForced` stays: a forced frame that comes back with the `NotSync`
sample attachment is the same failure as today's ignored key frame, and
leads to restarts and `kfRefused`. `roiGap` and `keyForceGap` stay: each
costs a key frame however cheap it is to ask for.

**Regions:** `fitRegion`, `onROI`, `applyROI`, `Hello.Region` unchanged;
the crop moves from `crop@remohop_roi` to the clean aperture, scaled in the
same transfer. **Pointer messages:** unchanged (`cursor_darwin.go`; the hub
draws it in or not). **Displays:** one per session; `DisplayAll` stays
refused (`allMonitorsMac`); a switch is a restart onto another hub.
**Input:** unchanged (`newInjector`, `macGeometry`).

**Stats:** `Hello.Encoder` `vt_h264`/`vt_hevc`; capture and encode times
from the ring instead of `encstats.go`'s ffmpeg line; VT's dropped frames.
`remohop doctor` lists VT's hardware encoders.

### Choosing VT, and falling back

`REMOHOP_MAC_ENCODER` = `vt` | `ffmpeg`.

- A VT session that cannot be made fails the probe; `selectEncoder` takes
  the next entry of the class, `h264_videotoolbox` through ffmpeg.
- One that delivers nothing or keeps failing goes through `stall.go` and
  `fallbackEncoder` like any hardware encoder: `vt_h264` is excluded for the
  session and `h264_videotoolbox` runs; the log names the `OSStatus`.
- `kVTInvalidSessionErr` (after sleep) is a restart, not a failure, as in
  the iOS encoder. `REMOHOP_MAC_ENCODER=ffmpeg` keeps today's path.

## Steps

1. **Spike** (standalone, `CGO_ENABLED=0`, as for item 2): H.264 and HEVC
   at 1080p60 from mmap'd NV12, transfer at 1:1 and 4K to 1080p with a
   crop, `ForceKeyFrame`, `AverageBitRate` halved and doubled, 50 sessions
   made and destroyed (callback count flat), the 15-argument call, avcC and
   hvcC through `parseAVCC`/`parseHVCC`, low-latency mode or not. Measured:
   time in VT and in the transfer per frame, CPU, how fast the output
   follows a new bitrate, whether `MaxFrameDelayCount` 0 holds.
2. **Refactor, no change in behaviour:** `encPlan`, the two backends,
   `encCtl`, `encFrame.roiSeq`, the hub's in-process readers. Every existing
   test passes on Linux, Windows and the Mac.
3. **VT behind `REMOHOP_MAC_ENCODER=vt`**, default `ffmpeg`.
4. **Measure, then switch the default** to `vt` on a Mac whose capture is a
   hub. `ffmpeg` stays as the flag back.
5. **Optional, only if the measurements ask for it:** the hub hands
   in-process readers the retained SCK `CVPixelBuffer` instead of a copy
   (no CPU copy at all). It holds SCK's surfaces longer (`queueDepth` 3), so
   it needs care with idle repeats and slow readers.

Step 2 can start now. Steps 3 and later are easier after #246 and #247 merge
(the shared purego and CF helpers). The VT backend does not need SCK.

### Measurements

On the owner's Mac, `remohop desktop --bench` (capture-to-receive latency,
fps, bitrate) and `ps` (CPU of the host plus its ffmpeg children):

- {AVFoundation, SCK} × {ffmpeg `h264_videotoolbox`, `vt_h264`, `vt_hevc`}
  at 1080p30, 1080p60 and scaled to 720p, with one to three viewers.
  Baseline: about 31 fps for 30 asked.
- Request to key frame; request to the first frame of a new region (a
  restart today); restarts per minute under `adapt`, and the bitrate one
  second after a step.

The default switches when `vt_h264` gives at least today's fps at lower or
equal latency and CPU in every cell, with no failure in a week of the
owner's use.

## Risks and open questions

1. **purego details.** `CMTime` by value in `EncodeFrame` (two 24-byte
   structs: indirect on arm64, on the stack on amd64), the 10-argument
   `VTCompressionSessionCreate` and 15-argument
   `CVPixelBufferCreateWithPlanarBytes`, and a callback with five arguments
   on a VT thread. If purego refuses the 15-argument call, the hub's frames
   on darwin become IOSurface `CVPixelBuffer`s from a pool that the
   producer writes into, which is also step 5's shape. The spike settles it
   on arm64; amd64 (the release is universal) needs an Intel Mac or an
   Intel hosted runner if one is still offered.
2. **Rate control.** Whether VT follows a new `AverageBitRate` within a
   fraction of a second, and whether `DataRateLimits` drops frames under a
   key frame burst (`kVTEncodeInfo_FrameDropped`). If it lags, the frame
   rate in place covers the gap as it does for ffmpeg today.
3. **Concurrent sessions.** Three viewers plus a make-before-break
   replacement is four hardware sessions; ffmpeg's fallback hits the same
   limit. Measured in step 4.
4. **Crashes move into the host.** A wrapped buffer must not outlive its
   `hubItem` (the transfer is synchronous), and C keeps no Go pointer
   (mmap'd frames, integer refcons). A mistake kills the host, where today
   a bad ffmpeg dies alone. A long soak on the owner's Mac before step 4.
5. **Idle repeats.** The hub repeats a still screen's last frame for
   ffmpeg's sake. Skipping them for VT saves power but changes what the
   acks and `adapt` see; kept for now.
6. **HEVC key frames.** `hevcIsKey` must accept what VT emits for a forced
   key frame (IDR expected); checked in the spike.
7. **Not ffmpeg-free.** Sound still needs ffmpeg for Opus, so every Mac
   still downloads it. Whether AudioToolbox can encode Opus, and so whether
   a Mac host can drop ffmpeg, is a separate question.
8. **Two paths to keep alive.** The fake backend in the unit tests keeps
   the `encCtl` split tested on every OS.

## Tests

- Every OS: a fake backend behind `encCtl` drives a `hostSession` through
  a key frame, bitrate and frame rate changes (no restart), a region matched
  by `roiSeq`, a backend that fails to start (next encoder) and one that
  stalls (`stall.go`); VT output saved as testdata through `classify`; the
  Go rate filter against `rateExpr`'s cases.
- `desktop_darwin_test.go`, opt-in as now: a VT session's decoded picture,
  forced key frames, a live bitrate change, the 50-cycle callback check,
  and both producers; skipped without the Screen Recording permission.
- `sodesk-e2e-macos.yml`: one run with `REMOHOP_MAC_ENCODER=vt`.

No tag and no release until the owner decides, as for items 2 and 4.
