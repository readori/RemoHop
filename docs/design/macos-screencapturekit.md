# macOS host: ScreenCaptureKit for the picture and the system sound

Status: proposal; the spike passed risks 1 and 2 (see
[What the spike measured](#what-the-spike-measured-2026-12-01)). Item 2 of the list of gaps against other
remote desktop apps. Item 3 (VideoToolbox encoding without ffmpeg) builds on
it and gets its own design; see [Later: item 3](#later-item-3).

## The problem

A macOS host today captures with ffmpeg's AVFoundation input
(`capture_darwin.go`) and has no way to send what the Mac plays:

- **Sound.** `audio_darwin.go` records only a loopback device the user
  installed and routed by hand (BlackHole plus a Multi-Output Device). A Mac
  without one tells the viewer "this Mac has no loopback audio device". Almost
  no Mac has one, so in practice a Mac host has no sound. Windows hosts have
  sound since v1.0.10 (WASAPI loopback, no driver).
- **One capture at a time.** A second AVFoundation screen capture started
  while one runs never gets a frame. The capture hub (`capture_hub.go`) works
  around this inside one host. Two processes still cannot both capture: on
  2026-12-01 an ffmpeg left behind by a test host blocked the owner's own host
  until it was killed (#230, #233).
- **Pointer and display changes restart the capture.** The hub restarts its
  ffmpeg to draw the pointer in or leave it out, and after a display mode
  change (`screenChanged`).
- **ffmpeg is required.** Every Mac host downloads ffmpeg (martin-riedl 9.1)
  just to capture and encode, and avfoundation input options change between
  ffmpeg versions (`-thread_queue_size` is refused by 9.1, #228).

ScreenCaptureKit (macOS 12.3+, sound from macOS 13) captures a display and the
system's audio output in one stream. It needs only the Screen Recording
permission the host already asks for: no driver, no Multi-Output Device, no
Microphone permission. It can show or hide the pointer, and change size and
frame rate, on a running stream (`updateConfiguration`).

## Constraints from the build

- Every release binary is built with `CGO_ENABLED=0` (release.yml vets all
  three OSes that way), and the signed macOS build from the CI repository is
  rebuilt here and compared byte for byte (`scripts/verify-macos-release.sh`).
  A Swift or Objective-C helper binary would need its own build, signing and
  notarization, and would break that reproducible check.
- `github.com/ebitengine/purego` v0.11.3 is already a dependency
  (`cursor_darwin.go`, `capture_darwin.go`, `internal/inject`). Its `objc`
  package can send messages, register a class with methods and protocols
  (`objc.RegisterClass`), and make blocks (`objc.NewBlock`). That is all that
  ScreenCaptureKit's completion handlers, `SCStreamOutput` and
  `SCStreamDelegate` need.

So the capture runs **in the host process, through purego**. No new binary,
no cgo.

## Design

### The stream (`sck_darwin.go`)

1. `+[SCShareableContent getShareableContentWithCompletionHandler:]` (a block)
   lists the displays. Pick the one whose `displayID` matches the
   `CGDirectDisplayID` of the display the session asked for (`inject.MacDisplays`
   order, as now).
2. `SCContentFilter initWithDisplay:excludingWindows:@[]`: the whole display.
3. `SCStreamConfiguration`:
   - `width`/`height`: the display's pixel size, even. `minimumFrameInterval`:
     1/fps.
   - `pixelFormat`: `'420v'` (NV12, video range), which is what the hub
     delivers today (`hubColor`, limited range). `colorMatrix` set to the matrix
     `hubColor` uses, so sessions label the frames as now.
   - `showsCursor`: the hub's current choice. A small `queueDepth` (3),
     so no frame waits behind older ones.
   - Sound: `capturesAudio = YES`, `sampleRate = 48000`, `channelCount = 2`,
     `excludesCurrentProcessAudio = YES` (macOS 13+).
4. `SCStream initWithFilter:configuration:delegate:`. A registered class
   `RemoHopSCKOutput` is both the `SCStreamOutput` and the `SCStreamDelegate`.
   `addStreamOutput:type:sampleHandlerQueue:error:` is called for `.screen`,
   and for `.audio` when sound is wanted, each on its own serial dispatch
   queue.
5. `startCaptureWithCompletionHandler:`, and `stopCaptureWithCompletionHandler:`
   when the last session leaves.
6. `stream:didStopWithError:` (the display went away, permission withdrawn,
   another app took exclusive capture) ends the run with that error. The
   hub's existing restart logic then applies.

The output callbacks run on dispatch threads and call into Go through
purego. They must be short: copy and hand off, never block on a session.

Rules for the purego side:

- **Callback slots.** Every method of a class registered with
  `objc.RegisterClass` and every `objc.NewBlock` takes one of purego's
  callback slots, which are limited and never freed. So `RemoHopSCKOutput`
  is registered once per process, and the completion blocks
  (`getShareableContent`, `startCapture`, `stopCapture`,
  `updateConfiguration`) are made once and reused: they report to a Go
  channel chosen by a request number, not by capturing a new closure. No
  start, stop or update makes a new block. The spike starts and stops a
  stream about 50 times in a loop to prove the count stays flat.
- **Sample buffers.** A `CMSampleBuffer` is used only inside the callback:
  the planes or the audio are copied out, then the base address is unlocked
  and the retained block buffer from
  `CMSampleBufferGetAudioBufferListWithRetainedBlockBuffer` is released.
  Nothing that was not retained in the callback is released, and no sample
  buffer is kept after it returns.

### Picture: into the existing capture hub

The hub already turns one capture into a pipe per session, with each
session's own ffmpeg encoding from that pipe. Only the producer changes.
`captureHub.start` either runs the avfoundation ffmpeg (today) or starts an
SCK stream, and `read` gets frames from either:

- **Frames.** `CMSampleBufferGetImageBuffer`, then
  `CVPixelBufferLockBaseAddress(readOnly)`, then the two planes are copied
  row by row into a pooled `hubFrame` (SCK's `bytesPerRow` is padded), and
  the buffer is unlocked. The hub's sessions, rate division, slow readers and
  Matroska timestamps (`mkvpipe.go`) are unchanged.
- **Idle frames.** SCK sends a frame only when the screen changed. The
  `SCStreamFrameInfo` status attachment is `.idle` or the frame is missing
  while nothing moves. The session encoders expect a steady rate, so the hub
  repeats the last frame at the session's period. The data is already in
  `hubFrame`, so a repeat costs one pipe write, no capture.
- **Pointer.** Turning the pointer on or off is
  `updateConfiguration:completionHandler:` with `showsCursor`, not a restart.
  `hubShowsCursor` keeps its meaning.
- **Display mode changes.** SCK keeps delivering at the configured size, so
  `screenChanged` still restarts the session with the new size. It then
  becomes an `updateConfiguration` with the new width and height, not a new
  process.

Copying a 4K NV12 frame (12 MB) at 60 fps is what the hub already does via
ffmpeg's stdout. The copy now happens in the host instead of in ffmpeg, so
the total does not grow. Item 3 removes it.

### Sound: the WASAPI loopback path

Windows already records sound in the host and pipes it into ffmpeg
(`audio_loopback.go`). `loopbackTimeline` keeps the stream continuous with
silence while nothing plays, and ffmpeg encodes Opus as for every other
source. macOS reuses all of it:

- `platformAudioSources` on macOS 13+ returns an `audioSource` with
  `args: loopbackInputArgs()` and `feed: sckAudioFeed`, before any loopback
  device. BlackHole stays as the fallback, and `REMOHOP_DESKTOP_AUDIO_SOURCE`
  still picks a device.
- SCK's audio sample buffers are 48 kHz Float32, non-interleaved stereo.
  `CMSampleBufferGetAudioBufferListWithRetainedBlockBuffer` gives the planes.
  The feed interleaves them into `loopbackOut` (48 kHz stereo f32le). Other
  layouts go through the existing `pcmConverter`.
- Sound always has its own SCK stream: a 2×2 picture at 1 fps, whose frames
  are dropped, with `capturesAudio`. SCK allows several streams in one
  process, so the picture stream never carries sound. Moving the `.audio`
  output between streams when a picture starts or stops would be a seam
  where sound drops or repeats; one stream per job has none, and the extra
  stream costs almost nothing.
- `excludesCurrentProcessAudio` keeps the host's own sounds out. The viewer's
  voice, if live talk is ever built, would be played by the host process and
  so be excluded too.

### Choosing the capture

`REMOHOP_MAC_CAPTURE` = `sck` | `avfoundation`.

- **Phase 1, default `avfoundation`.** SCK is opt-in, for tests on the
  owner's Mac and the CI Mac.
- **Phase 2, default `sck`** on macOS 12.3+ (sound on 13+), once the tests
  below pass. `avfoundation` stays as the fallback flag, with the same role
  `REMOHOP_MAC_DIRECT_CAPTURE` has for the hub.
- `remohop doctor` and the session's Stats say which capture and
  which sound source run.
- When SCK fails to start (old macOS, an error from `getShareableContent`),
  the host logs why and uses AVFoundation for that session.

## Risks and what to measure first

1. **purego and SCK** (spike, before anything else): a 10-second run on the
   owner's Mac.
   - A display stream at 60 fps plus audio, `CGO_ENABLED=0`.
   - Start and stop the stream about 50 times in a loop: the purego
     callback count must not grow (see the rules above).
   - Frames per second while a video plays.
   - The time from `CMSampleBuffer` to the copied `hubFrame`.
   - Audio buffer sizes and format.
   - No Go stack growth issues on dispatch threads (purego callbacks).
   - Run it only while the owner's host has no session.
2. **SCK next to AVFoundation.** Does an SCK stream get frames while an
   avfoundation capture runs in another process, and the other way round? If
   SCK streams coexist, an orphaned capture can no longer block the owner's
   host. That is worth knowing even before phase 2.
3. **Periodic re-confirmation.** Recent macOS versions ask the user from time
   to time to confirm an app's screen recording permission. Measure whether
   that prompt appears for SCK and for the current AVFoundation path on this
   Mac (macOS 27). An unattended Mac must not lose its picture to a dialog
   nobody sees. If SCK prompts and AVFoundation does not, phase 2 needs a
   different default for unattended hosts.
   The known fix is the `com.apple.developer.persistent-content-capture`
   entitlement, which Apple grants on request to remote desktop (VNC-style)
   apps and which avoids the re-confirmation. Requesting it from Apple is the
   owner's decision; the spike only says whether it is needed.
4. **Login window and lock screen.** SCK delivers nothing at the login
   window, where no user session exists. The login window stays on the
   current path (the unattended service's capture) and is out of scope here.
   The lock screen inside a user session is measured: what SCK delivers
   there compared with AVFoundation.
5. **CPU and latency** versus avfoundation through `remohop desktop --bench`
   on the same Mac: capture time and end-to-end delay from the Stats.

### What the spike measured (2026-12-01)

A 300-line Go program, `CGO_ENABLED=0`, purego v0.11.3, on the owner's Mac
mini (macOS 27.2, one 1920×1080 display), while the owner's host had no
session:

- **It works through purego.** `SCShareableContent` answered and the stream
  started in about 100–200 ms. `RemoHopSCKOutput` received both outputs
  although the runtime had no `SCStreamOutput` or `SCStreamDelegate` protocol
  objects to declare (`objc.GetProtocol` returned nil). SCK does not require
  the declared conformance; the class needs only the two methods.
- **Picture:** 54 frames a second with pixels at 60 fps requested while the
  screen changed, plus frames without a pixel buffer while it did not (19 in
  10 s; 120 in 9 s on a mostly still screen). `420v`, two planes, `bytesPerRow`
  1920 for both at this width. Copying a 1080p NV12 frame out of the buffer:
  0.3–0.44 ms on average, 1.2 ms at most.
- **Sound:** 48 kHz, 2 channels, 32-bit float, non-interleaved (flags
  `0x29`), about 960 frames per buffer. 10 s of capture gave 480,960 frames:
  SCK keeps delivering (silent) buffers while nothing plays, so there were
  no gaps. `loopbackTimeline` stays for robustness.
- **Start and stop:** 50 cycles of a 2×2, 1 fps stream with sound, reusing
  the one class and the two completion blocks: 50/50 started and stopped, Go
  heap flat at 4 MB. In purego v0.11.3, `NewBlock` keeps one callback layout
  per Go function type (`theBlocksCache.getLayout`), so a new block of a known
  type does not take a new slot; but each block must be released, and
  `RegisterClass` and `NewIMP` take slots every time, so the rule above stands.
- **Next to AVFoundation (risk 2): they coexist.** With an ffmpeg avfoundation
  capture of the same display running in another process, started first or
  second, ffmpeg kept 30 fps and the SCK stream kept getting frames. So an
  orphaned AVFoundation capture cannot block an SCK host (the 2026-12-01
  incident).
- **Not measured yet:** the periodic re-confirmation (risk 3, needs days),
  the lock screen (risk 4), CPU and latency against avfoundation (risk 5).
  No permission prompt appeared during these runs.

## Tests

- Unit tests on every OS (no Mac needed): the plane copy with padded
  `bytesPerRow`, idle-frame repetition at the session's period, the audio
  interleave into `loopbackOut`, and the source choice and fallback.
- `desktop_darwin_test.go` gets opt-in real-desktop tests for the SCK capture,
  as for avfoundation now. They are skipped without the Screen Recording
  permission.
- Sound end to end on the Mac: play a tone with `afplay`, receive with
  `remohop desktop --bench` or a test client, and check the Opus packets'
  level. Then check a viewer that turns sound on during silence hears sound
  that starts later. This is the case #236 handles on iOS.
- `sodesk-e2e-macos.yml` already grants Screen Recording through TCC on the
  hosted Mac, so the e2e can run once with `REMOHOP_MAC_CAPTURE=sck`.

## Steps

1. The spike (risk 1 and 2): done, see above.
   Before step 3, one small refactor shared with item 4 (the Wayland host,
   #238), which changes the same place: the hub's producer becomes an
   interface (something that writes NV12 frames of a fixed size at a rate),
   with the avfoundation ffmpeg as its first implementation. Whichever
   session gets there first writes it, and the other reviews.
2. Sound first: `sckAudioFeed` with its own small stream. It is the biggest
   gain for users (a Mac host has no sound today) and touches no video code.
3. The picture through the hub, behind `REMOHOP_MAC_CAPTURE=sck`.
4. Measurements on the owner's Mac and the hosted Mac (risks 3 to 5), then
   phase 2.

No tag and no release until items 2 to 4 are merged and tested (the owner's
decision for v1.0.11).

## Later: item 3

With SCK the frames are IOSurface-backed `CVPixelBuffer`s. Item 3 hands them
straight to a `VTCompressionSession`, through purego like the rest. That
means no copy, no ffmpeg in the video path, and three gains:

- runtime bitrate (`kVTCompressionPropertyKey_AverageBitRate` and
  `DataRateLimits`) without restarting the encoder;
- key frames on demand (`kVTEncodeFrameOptionKey_ForceKeyFrame`), so no zmq
  and no Matroska timestamps;
- H.264 and HEVC through the same session.

The encoded Annex B would go into the session machinery that the phone hosts
use (`provided.go`: `ScreenSource`, `CodecSource`, `PushFrame`), extended
with what a desktop host has and a phone does not: the zoomed-in region
(`roi.go`), the pointer messages, several displays and input. That is the
subject of the item 3 design.

The compression session's output callback is a purego callback too, so the
same rule holds: it is made once per process and finds its session through
the `sourceFrameRefcon` or the session's refcon, never a new callback per
session.
