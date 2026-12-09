# Remote desktop: sending the zoomed-in region at full resolution

Status: implemented (`internal/svc/desktop/roi.go`, the page's "Regions" in
`internal/web/assets/desktop.js`); the user's side is "Zooming in" in
[en/remote-desktop.md](../en/remote-desktop.md). What differs from the design
below is in [What was built](#what-was-built) at the end. The rest of the
work it came with (a higher bitrate on the local network, the capture and
encode times in Stats) is in the same guide.

## The problem

A viewer zooms into a picture that the host scaled down: a "Max 1080p" preset
on a 1440p or 4K screen, or the smaller picture a phone asks for. The page
draws the decoded frame at device pixels (`internal/web/assets/desktop.js`,
`draw`), so it no longer adds blur of its own, but a stream pixel that covers
two device pixels still carries only one screen pixel's worth of detail
between them. Text read zoomed in stays soft however high the bitrate.

The host has the detail: it captures the whole screen at full size and
scales it down before encoding. When the viewer shows only part of the
screen, the host could crop to that part first and scale the crop to the
stream's size instead, so the visible part arrives with up to as many screen
pixels as the stream has pixels.

## What the page already says

`window.remohopDesktop.view()` and the `remohop-view` event on the canvas give
the zoom, the visible rectangle in stream pixels (`rect`) and in host screen
pixels (`screen`), and `devicePixelsPerStreamPixel`. The region is worth
sending when that figure is above about 1.2 and the stream is scaled down
(`Hello.Width` below `Hello.ScreenWidth`).

## Proposed protocol

Negotiated, so older viewers and hosts are unaffected:

- `Hello.ROI bool`: the host takes the `roi` control. An older host never
  sets it; a viewer only sends `roi` to a host that does.
- `roi` control: `{"type":"roi","x":..,"y":..,"w":..,"h":..}` in host screen
  pixels (the `screen` rectangle of `view()`, grown by a margin, see below);
  `w` = 0 means the whole picture again.
- Every video frame says which part of the screen it shows. The 29-byte
  frame header has no room left that an older viewer would ignore, so the
  region goes in the `'H'` Hello: a new Hello (with `Region {x,y,w,h}` in
  screen pixels) precedes the key frame of every region change. The viewer
  already handles a Hello before a key frame (encoder restarts), and an older
  viewer never sees one because it never asked.

## Host

- **Crop before scaling, without a restart.** A `crop@roi` filter goes in
  front of the scale filter, and the region changes with a filter command on
  the zmq socket that key frames on demand already use (`keyforce.go`).
  Checked with ffmpeg 6.1: `crop` takes `w`, `h`, `x`, `y` commands, changes
  its output size mid-stream, and `scale` with a fixed output size goes on
  producing the stream's size, with libx264 encoding through it. The scale
  filter's output size must then be fixed numbers (the stream's size) rather
  than the expressions it uses now, and the crop keeps the stream's aspect
  ratio, so the picture is never stretched.
- **Key frame with each change.** A change of region is a change of picture
  for the decoder's references; the host forces a key frame with the same
  command batch (the parity switch of `kfExpr`), and sends the Hello with
  the new region first.
- **Rate limit.** Panning changes the view many times a second. The viewer
  sends at most one `roi` per 250 ms and only when the view has settled
  (no change for 150 ms) or has left the region sent last; the host applies
  at most two a second. The region sent is the view grown by a quarter on
  each side (clamped to the screen), so small pans stay inside it and cost
  nothing.
- **Bitrate.** The stream's size does not change, so the automatic bitrate
  stays; a key frame per change costs what a forced key frame costs today.

## Viewer

- While a region is on screen, the page draws the region's frame into the
  part of its view that the region covers, at the region's scale, and keeps
  the last whole-picture frame (scaled) underneath for the margin it may pan
  into before the next region arrives.
- Zoomed back out (zoom 1, or `devicePixelsPerStreamPixel` at or below 1),
  it sends `roi` with `w` = 0 and the host goes back to the whole picture.
- Input: `InputEvent.X` and `Y` stay fractions of the whole screen, never of
  the region, so the host's input path and older viewers do not change; the
  page maps through the region it shows. The pointer drawn by the page is in
  screen pixels already (`cursorMsg`) and needs no change.
- Stats: the HUD shows the region ("region 1280x720 of 3840x2160") while one
  is active.

## Why it was not in the first change

- **The GPU chains.** On Windows the screen goes from Desktop Duplication to
  the encoder through a GPU chain (`ddagrabGPUChain`): Quick Sync's
  `vpp_qsv` and the other encoders' scalers each crop differently, and only
  some take commands. The case the owner reported (a Windows PC with Quick
  Sync) is exactly that path. Falling back to the CPU chain while zoomed
  costs a full-size download and conversion per frame, which is the cost the
  GPU chain exists to avoid.
- **The shared capture.** A capture shared between sessions (macOS, and the
  Windows hub) feeds every viewer the same frames; the crop has to stay in
  each session's encoder, which it would, but the hub's frames arrive as raw
  YUV over a pipe and their scaling there is already done for the largest
  viewer.
- **The page's drawing.** Composing the region over the previous whole
  picture, keeping both in step through restarts, recordings (which would
  record the region) and the desktop app's Desktop tab is more page work than
  the host side.
- It cannot be checked here: it needs an iPhone on the same Wi-Fi as a
  Windows PC with Quick Sync.

## Open questions

1. Does `vpp_qsv` take `cw`/`ch`/`cx`/`cy` changes as commands on the ffmpeg
   build RemoHop ships for Windows, or does a region change need an encoder
   restart there (about 100-300 ms, make before break, no gap)?
2. Is a restart-free change worth it at all if it needs a key frame anyway?
   A restart costs one more process start; the visible difference may be
   small at two changes a second.
3. Should a recording made while zoomed record the region or the whole
   picture? The whole picture means a second encoder. (Answered for the
   host's own recording of a session, host-desktop-recording.md: it
   records what the viewer was sent, the region included.)
4. With two viewers of one host, each has its own encoder, so regions do not
   conflict; with the phone apps' provided screen (one encoder for all
   viewers) the region would have to be off.
5. What margin and what settle time make panning on a phone feel right?
   Needs trying on a real phone.

## What was built

The protocol, the viewer and the rate limits are as designed. The host
differs in these points:

- **A null filter between crop and scale.** With ffmpeg 6.1, `crop` taking
  a command that changes its size and `scale` right behind it does not
  work: crop sets the size of the link it writes to, scale reads that link,
  sees no change, goes on with a converter for the old size, and ffmpeg
  delivers nothing more. With `null` between them scale sees frames of
  another size than its input link and sets itself up again. The chain is
  `crop@remohop_roi=...,null,scale=w=SW:h=SH`.
- **One batch of commands.** The crop's four options and the key frame's
  timestamp switch must reach the filter before the same frame. The key
  frame socket now speaks as a ZeroMQ DEALER (the zmq filter's REP socket
  takes DEALERs too) and sends the five commands in one write; the filter
  takes everything queued before it passes a frame on. The host finds the
  region's first frame, a key frame, by the parity of its timestamp. Over a
  dozen changes in a session, every frame showed the region its Hello named
  (`TestROIFramesXvfb`, run repeatedly, on the stream and as datagrams).
- **Generations.** A change by command keeps the encoder, so the Hello's
  `Generation` counts these changes as well; frames that come as datagrams
  wait for their region's Hello as they wait for a new encoder's.
- **The first region takes a restart.** An encoder starts with the crop in
  its chain only when the session already shows a region; until then the
  chain is the one it always was. Back to the whole screen is a command
  (`w iw`, `h ih`), so the crop stays until the next restart.
- **Restarts elsewhere.** Where the chain is not on the CPU, the encoder
  takes no key frames on demand, or it may not make a forced key frame an
  IDR frame (SVT-AV1, AMF, Media Foundation: the crop would change on a
  frame the viewer cannot start from), each change is a restart (make
  before break), spaced 500 ms instead of the second other restarts wait. Quick
  Sync's GPU chain crops in `vpp_qsv` (`cx`, `cy`, `cw`, `ch`) as it scales.
  NVENC's and AMF's GPU chains serve only an unscaled picture, so a scaled
  one, and a region, already goes through the CPU chain (`hwdownload`); no
  chain lost regions.
- **The region is at least the stream's size**, so it is never scaled up,
  and a fitted region fits to itself (so the same request twice is no
  change).
- **Failure.** An encoder with a region that fails or delivers nothing turns
  regions off for the session (`Hello.ROI` false) before anything else is
  tried.
- **Recording.** The standalone viewer (`viewer.html`, which records) does
  not zoom and never asks for a region, so its recordings hold the whole
  picture. The host's own recording of a session on a grant that records
  (host-desktop-recording.md) writes what that viewer is sent, so a zoom
  is recorded as the viewer saw it: the region, at the stream's size.

Measured (`TestROISharpnessReportXvfb`): on a 3840x2160 screen of text sent
as a 1920x1080 libx264 stream and viewed at 4x, the view scored 20.3 dB
PSNR (SSIM 0.833) against the screen before, 32.9 dB (0.988) on the
region's key frame 170 ms after asking, and 35.2 dB (0.995) once still.

The open questions above, answered as far as could be here: 1 is left to a
real Windows PC with Quick Sync (the restart works there whatever the
answer); 2: a change by command took 15-30 ms against 120-200 ms for a
restart with libx264 on Linux, so it is kept where it works; 3: the whole
picture (the recorder does not zoom); 4: as designed; 5 needs a real phone.
