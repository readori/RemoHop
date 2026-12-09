# Talking to the host

During a remote desktop session the viewer can press **Talk** in the
Desktop tab of the web console (and of the desktop app, which shows the
same console) and speak: the host plays the viewer's microphone on its
default output. It is the reverse of audio forwarding, for remote support
where the person at the computer has no headset or phone at hand.

- [Rules](#rules)
- [Wire protocol](#wire-protocol)
- [Host](#host)
- [Browser](#browser)
- [Latency and memory](#latency-and-memory)
- [What is not covered](#what-is-not-covered)

## Rules

1. **Talk is control.** Sound from the speakers reaches the person at the
   computer as typing does, so the service (`desktop.talk`) belongs to the
   host's `input` feature, like the restart service. A host whose owner
   switched input off, a session its owner admitted view-only and a grant
   without input (`screen`, say; `desktop` includes input) are refused by
   the host's permission check before the service runs. When input is
   taken away mid-talk, the talk ends with "may not control". The gateway
   also refuses a session the page itself made view-only.
2. **The people at the host know.** The host writes `talk-start` (with the
   output it plays on) and `talk-end` (seconds, packets played, dropped
   and lost) to its audit log with who talks, logs both, and tells its
   front end. The desktop app shows a tray notice, "NAME is talking to you
   through this computer's speakers", the same mechanism as the restart
   notice. There is no new window on the host.
3. **The microphone is open only while the button is on.** The page stops
   the microphone's tracks (the browser's recording indicator goes off)
   when the button is clicked again, the session ends, drops or goes view
   only, input is switched off, another host is shown, the host ends the
   talk, or the page goes away. It is a toggle, not push-to-talk: a remote
   support call is a conversation, and holding a button while also using
   the mouse on the picture is awkward.
4. **The host's owner can switch it off alone**: `REMOHOP_DESKTOP_TALK=off`.
   A host that cannot play (view-only host, no ffmpeg, no output device)
   says so in its hello, and the page does not offer the button.

## Wire protocol

Each talk is a stream of its own on the session, opened when the viewer
presses Talk and closed when it stops. The request is JSON options
(codec `opus`, sample rate, channels). The host answers with a wire frame
`'H'` (JSON: the output it plays on) or `'E'` (JSON error with a code:
`no_control`, `off`, `unsupported`, `busy`, `failed`) and then closes.
The viewer sends `'T'` frames: a 4-byte sequence number and one Opus
packet, in the framing of the desktop stream's `'A'` audio frames, the
other way. The host's desktop hello says `talk: true` when it can play.
An older host has no such service; the client reports it as unsupported.

On the desktop WebSocket the page asks with `{type: "talk", on, sample_rate,
channels}`, the gateway answers `{type: "talk", on: true}` or with an error
and code, and the page then sends each packet as a binary message: `'T'`
and the packet. `{type: "talk_end"}` says the host ended it.

## Host

The host writes the packets into an Ogg Opus stream (RFC 7845, one page per
packet) on ffmpeg's standard input, with ffmpeg's low-delay input flags:

| Host | Output |
|---|---|
| Linux | `-f pulse` (PulseAudio, or PipeWire with `pipewire-pulse`) when the ffmpeg has it and a server answers; else `-f alsa default`. |
| macOS | `-f audiotoolbox` (the default output). |
| Windows | ffmpeg decodes to 16-bit PCM on its standard output; `remohop` plays it with `waveOut` (winmm.dll through syscalls, no cgo) on the default device, five 20 ms buffers. |

A Windows ffmpeg has no output device for audio, which is why the host
plays the PCM itself. waveOut rather than WASAPI keeps the code small: the
latency it adds (about 100 ms of buffers) is in the range the rest of the
path has anyway.

At most four viewers talk to one host process at a time; a fifth is
refused with `busy`. Several talking viewers each get their own ffmpeg and
the system mixes them.

## Browser

`getUserMedia` with echo cancellation, noise suppression and automatic gain
on, mono. WebCodecs' `AudioEncoder` encodes Opus, 20 ms frames, 32 kbit/s,
voice. The samples reach the encoder through `MediaStreamTrackProcessor`
where the browser has it (Chromium, Edge, WebView2), else through an
AudioWorklet. A browser without an Opus `AudioEncoder` cannot talk and the
page says so; there is no MediaRecorder fallback, since its WebM chunks
would need a demuxer on the host and carry more delay.

The console page's `Permissions-Policy` allows `microphone=(self)`; every
other page the web server serves keeps `microphone=()`, and camera,
geolocation and the rest stay denied everywhere. The desktop app's own
page frames the console, so it allows the microphone for the console's
origin only and delegates it to the frame (`allow="... microphone"`).

The phone apps do not offer Talk: their web views do not give the page the
microphone.

In the desktop app on macOS (RemoHop.app), WKWebView asks its UI delegate
(`webView:requestMediaCapturePermissionForOrigin:initiatedByFrame:type:decisionHandler:`,
macOS 12 and later). The app grants the microphone alone, never the camera,
and only when both the window's page and the frame asking are the app's own
loopback HTTP pages; anything else is denied. It also denies when the running
bundle's `Info.plist` has no `NSMicrophoneUsageDescription` (the `remohop`
command run outside the bundle), because macOS ends a process that opens the
microphone without one. The bundle declares it, in English and in Chinese
(`zh_CN.lproj/InfoPlist.strings`), and is signed with the hardened runtime
and the one entitlement `com.apple.security.device.audio-input`
(`packaging/quick/RemoHop.entitlements`), without which the hardened runtime
gives no microphone at all. macOS asks the user once, the first time Talk
starts. The release check (`scripts/machocmp -entitlements`) requires exactly
that entitlement, in its XML and DER forms and covered by the code
directory, on both app bundles, and none on the `remohop` binary.

## Latency and memory

Both ends bound what they hold. The page sends a packet only while the
WebSocket's buffer is below 32 KB, else drops it. The gateway and the host
each keep at most 8 packets waiting (about 160 ms), dropping the oldest,
and drop a packet that waited longer than 300 ms. The host writes to ffmpeg
at most 200 ms ahead of real time, so a burst after a network stall is
dropped instead of played late. Measured in a Linux container with
PipeWire and `pipewire-pulse`, a tone played about 100 ms after its first
packet was sent.

## What is not covered

- Not run on a real Windows machine (waveOut, and the service with
  unattended access in session 0, which has no user's audio device) or a
  real Mac (audiotoolbox); both are cross-compiled and their portable parts
  unit-tested on Linux.
- The desktop app on Linux: WebKitGTK is not set up to grant the
  microphone, so embedded (`embed=1`) with a user agent that is neither
  Windows nor macOS, the button stays hidden. WebView2 asks as Edge does.
- The macOS app needs a WKWebView with an Opus `AudioEncoder` (WebCodecs
  audio); where the system's WebKit has none, the page says so. Not yet
  tried on a real Mac.
- The host plays on its clock, the page records on its own: over a long
  talk the two drift apart by a fraction of a percent, which the 200 ms lead
  absorbs by dropping a packet now and then.
- No echo cancellation on the host's side: if the host forwards its audio
  back to the same viewer, the viewer hears themselves, delayed, unless
  their browser's echo cancellation removes it.
