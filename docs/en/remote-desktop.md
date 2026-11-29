# Screen and remote desktop

[中文](../zh/remote-desktop.md)

Every remote command has the form `remohop <ID> <command>`. `dev` is the example alias from `remohop <ID> pair --name dev` (see [Quick start](quick-start.md)). Run `remohop help <command>` for the full syntax.

Capture a screenshot, of a display or a region:

```bash
remohop dev screenshot -o /tmp/screen.png
remohop dev screenshot --max-width 1280 --format jpeg --json
remohop dev screenshot -R 0,0,800,600 -o /tmp/corner.png
```

Show the remote screen in a browser tab and control it:

```bash
remohop dev desktop
remohop dev desktop --max-height 1080 --fps 30
remohop dev desktop --codec h264 --record meeting.mp4
remohop dev desktop --codec hevc --10bit
remohop dev desktop --audio --display all
remohop dev desktop --bench --bench-duration 20s
remohop dev desktop --transport stream
```

- **Codec.** The page asks WebCodecs which codecs the browser decodes, and the host picks the best it can encode among them: AV1 when the host has a GPU AV1 encoder; then HEVC (H.265) when it has a GPU HEVC encoder (NVENC, Quick Sync, VAAPI, AMF, VideoToolbox), sharper than H.264 at the same bitrate; otherwise low-latency H.264, hardware-encoded where available, else libx264. On a CPU-only host, H.264 measured about half the latency of software AV1 or less, and libx265 more still at 1080p (see Numbers), so software AV1 and HEVC are used only for a browser that decodes nothing else. `--codec av1`, `--codec hevc` or `--codec h264` forces a codec, `--encoder` one ffmpeg encoder. HEVC needs ffmpeg 6.1 or newer on the host (it travels in enhanced FLV) and a browser that decodes it, which most browsers do only with a hardware HEVC decoder (Safari and the macOS app do; Chrome and Edge where the computer has one, as most recent Windows PCs and Macs do); headless Chromium does not. Clients and hosts that predate HEVC go on using AV1 and H.264 between themselves and with newer ones. The phone apps' own screen sharing stays H.264.
- **10-bit colour.** "10-bit colour" in the quality menu (`--10bit` on the command line) asks for 10 bits per sample instead of 8, which takes the banding out of gradients (dark wallpapers, photos, shadows). It is off by default, remembered on the device, and offered where the host's encoder has a 10-bit mode and the browser decodes it: HEVC Main 10 or 10-bit AV1 from the GPU encoders above, or from libx265 and SVT-AV1 when those encode anyway (never H.264). The colours stay SDR BT.709, exactly as at 8 bits: this is not HDR. The 10-bit picture is converted from the captured screen on the CPU, so on Windows a 10-bit session does not use the zero-copy GPU path and costs CPU at large sizes; macOS hosts capture 8-bit 4:2:0 (the shared capture), so there 10 bits only remove the banding the encoder adds. Stats shows "10-bit" next to the codec. Verified with libx265 and SVT-AV1 on Linux, and in headless Chromium with 10-bit AV1 (colours within 2 levels of the screen); the GPU encoders' 10-bit modes are not tested yet.
- **When the browser cannot decode the stream.** A browser can say it decodes a codec and then fail on it (a hardware decoder that refuses a size or profile). The page then asks the host for another codec instead of showing a black picture: a 10-bit stream goes back to 8 bits; otherwise the host leaves that codec out for the rest of the session and restarts with the next one the browser decodes. Only then does the page ask for smaller sizes, and with nothing left it says it cannot decode. An older host cannot switch codecs; the page goes straight to smaller sizes, as before.
- **Key frames.** When the viewer needs a key frame (it starts or recovers its decoder, or the host dropped frames on a slow link), the host asks the running encoder for one instead of starting a new encoder: ffmpeg's `zmq` filter takes the request over a Unix socket in a private temporary directory, and the next frame is coded as a key frame. Measured with libx264 on Linux, requests at random points of the frame period (`REMOHOP_KEYFRAME_REPORT=1 go test ./internal/svc/desktop -run TestKeyframeReportXvfb -v`), the wait from request to key frame fell from a median 120 ms (p95 143 ms) to 19 ms (p95 34 ms) at 30 fps, and from 89 ms (95 ms) to 11 ms (19 ms) at 60 fps, with no more encoder CPU; a second request soon after waits at most half a second, not the two seconds that spaced out restarts. This needs an ffmpeg with the `zmq` filter (`ffmpeg -hide_banner -filters | grep zmq`; it comes with libzmq, which Ubuntu's ffmpeg has). Without it, for an encoder that ignores forced key frames (SVT-AV1 1.7 with ffmpeg 6.1, as measured here; possibly Media Foundation and AMF), or with `REMOHOP_FORCE_KEYFRAMES=0` on the host, a key frame takes an encoder restart as before. Another size, frame rate, bitrate or monitor always restarts the encoder. Only libx264 and libaom are verified (on Linux); the GPU encoders, macOS and Windows are not tested.
- **Real-time video.** On a lossy link the video travels as QUIC datagrams with error correction, so that a lost packet does not hold up the frames behind it; see [Real-time mode](#real-time-mode).
- **Local network.** When the viewer is on the host's local network (a private address, or a round trip of 3 ms or less, with next to no packets lost), the host lets the bitrate go much higher: 0.3 bits per pixel per frame, about 37 Mbit/s at 1080p60 and at most 150 Mbit/s, two and a half times what other fast paths get. Text is sharp from the first frame and stays sharp on a still screen, which costs no more bits than before. A link that carries less makes the host lower the bitrate as it always did.

  <details><summary>How it was measured, and what else changes on the local network</summary>

  The screen showed text for 3 s, scrolled for 2 s and stood still for 4 s, at 1920x1080 and 60 fps with libx264; every frame was decoded and compared with the screen (`REMOHOP_SHARP_REPORT=/tmp/sharp go test ./internal/svc/desktop -run TestSharpnessReportXvfb -v`). Luma PSNR, higher is sharper; above about 50 dB text looks like the screen:

  | Path | Bitrate target | First frame | After 0.5 s | Lowest on a still screen | Video while still |
  |---|---|---|---|---|---|
  | Internet | 7.5 Mbit/s | 26 dB | 41 dB | 34 dB | 4.4 Mbit/s |
  | Fast path (before: the local network too) | 14.9 Mbit/s | 35 dB | 53 dB | 40 dB | 6.5 Mbit/s |
  | Local network | 37.3 Mbit/s | 47 dB | 60 dB | 60 dB | 1.1 Mbit/s |

  The lowest figure is the encoder's own key frames, every 2 s, each of which blurred a still screen for a moment. On the local network libx264 makes them every 10 s, as the GPU encoders always did (a viewer that needs one asks for it). After the link was congested the bitrate climbs back every 5 s instead of every 15 (later when it keeps being lowered; see the next item). The internet and other fast paths are unchanged.
  </details>
- **When the viewer or the host cannot keep up.** Every change of frame rate or bitrate restarts the host's encoder (ffmpeg cannot change the rate of a running encoder), and each restart costs a key frame. So the host keeps such changes rare when the limit is not the network:
  - Acknowledgements that come back ever later lower the bitrate only when the path accounts for the delay: QUIC's own round trip grows, or video waits on the host to go out. When neither does (a viewer slow to decode on a weak machine, or a computer's own screen viewed on itself, where viewer and host share the CPU and GPU), the host takes it as the viewer falling behind, which lowers the frame rate, not the bitrate.
  - A frame rate that did not work (the viewer fell behind, or the host's capture and encoder could not keep up) is remembered: the host comes back to just below it, and tries a quarter higher only after a minute (two minutes for the host's own limit). A try that fails goes straight back to the rate that worked and doubles the wait before the next, up to eight times. The wait before any step back up also doubles with every rate lowered in the last two minutes beyond the first, up to eight times (on the local network the first is 5 s).
  - **Stats** shows why the encoder last restarted and how long acknowledgements take, and the host's log has a line for every restart with its reason and what the host measured.

  <details><summary>How it was measured</summary>

  A 1280x720 animated screen at 60 fps over loopback (the local network's bitrate) with a viewer that decodes 45 frames a second (`REMOHOP_CHURN_REPORT=1 go test ./internal/svc/desktop -run TestChurnReportXvfb -v`):

  | Viewer | Before | Now |
  |---|---|---|
  | Reports that it falls behind, as the web viewer does | 37 restarts in 2 minutes: 60 and 40 fps by turns | 10 in 4 minutes: 6 in the first 46 s while it finds the rate, then one try past it at 1.5 and at 3.5 minutes; 43 fps |
  | Only its acknowledgements come late | 36 restarts in 2 minutes, and the bitrate down to its floor (1.7 of 16.6 Mbit/s) | 10 in 4 minutes; 43 fps at 11.9 Mbit/s, the local network's bitrate for 43 fps |

  With the host itself the limit (1920x1080 at 60 fps, ffmpeg pinned to one core, a viewer that keeps up): 12 restarts in 6 minutes before, as every two minutes the frame rate went back up to 60 and was fitted down again; 4 now. A restart starts the new encoder while the old one still runs, so that the picture does not stop: on that host this added 10 to 20 ms of latency for about 2 s after each restart, where stopping the old encoder first left the viewer without a frame for about 200 ms.
  </details>
- **Zooming in.** When you zoom into a picture the host scaled down (a "Max 1080p" preset on a 1440p or 4K screen, or the smaller picture a phone asks for), the host sends the part you see at up to the screen's full resolution, so zoomed-in text is as sharp as on the screen. It is automatic, in the web console, the desktop app's Desktop tab and the phone apps: once you stop zooming or panning, the page asks for the part it shows plus a margin, and the host switches to it with a key frame, at most twice a second. While you pan past the margin, the whole picture fills in until the sharp part arrives. Zooming back out brings the whole picture back. `REMOHOP_DESKTOP_ROI=0` on the host turns it off.

  <details><summary>How it works, which encoders do it, and how much sharper it is</summary>

  The host crops the screen to the part asked for before it scales the picture to the stream's size, so the stream's size and bitrate do not change. The part is grown to the stream's aspect ratio (the picture is never stretched) and to at least the stream's size (never scaled up), and kept inside the screen. Input still goes to the right screen pixel, and the pointer the page draws is unchanged.

  | Capture | Where the crop runs | How a change is made |
  |---|---|---|
  | Linux (x11grab), macOS (also the capture shared between viewers), Windows GDI, and Windows Desktop Duplication into NVENC or AMF (their GPU path takes only an unscaled picture, so a scaled one already goes through the CPU) | ffmpeg's `crop` filter on the CPU, before scaling | with libx264, libx265, NVENC, VAAPI, VideoToolbox and libaom: a command to the running encoder, which makes the next frame a key frame (15-30 ms with libx264); the first zoom of a session takes an encoder restart. With SVT-AV1, AMF and Media Foundation, which may not make a forced key frame a full one: an encoder restart |
  | Windows Desktop Duplication into Quick Sync | the video processor (`vpp_qsv`), on the GPU, as it scales | an encoder restart (about 100-300 ms, made before break: the old encoder keeps the picture coming) |

  An encoder that cannot crop to the part (it fails or delivers nothing) sends the session back to the whole picture for good. The phone apps' own screen sharing has one encoder for every viewer and does not do it. The standalone viewer (`remohop dev desktop`) does not zoom, so recordings always hold the whole picture.

  Measured on a 3840x2160 screen of text sent as a "Max 1080p" stream (libx264, the local network's bitrate), zoomed 4x about the middle; RGB PSNR and SSIM of what the view shows against the screen (`REMOHOP_ROI_REPORT=/tmp/roi go test ./internal/svc/desktop -run TestROISharpnessReportXvfb -v`):

  | What the view shows | PSNR | SSIM |
  |---|---|---|
  | Before: the whole picture, drawn sharp | 20.3 dB | 0.833 |
  | Before: the whole picture, smoothed | 20.2 dB | 0.816 |
  | The region's first frame (its key frame), 170 ms after asking | 32.9 dB | 0.988 |
  | The region 2.5 s later | 35.2 dB | 0.995 |

  The protocol is negotiated: viewers and hosts that predate it go on sending and showing the whole picture.
  </details>
- **An encoder that delivers nothing.** A capture or encoder can start and then produce nothing (on Windows, Desktop Duplication waiting for the screen to change, or a display that is off). A restart that hangs is given up after 8 seconds while the old encoder keeps the picture coming; the host then restarts with the old encoder stopped first, goes back to the last settings that worked, and tries the CPU path instead of the GPU chain, GDI capture instead of Desktop Duplication (Windows), no key frames on demand, the pointer in the video and the next encoder, one at a time, saying in Stats what it switched to. The session ends only when all of them failed, with a message that lists them ([Troubleshooting](../troubleshooting.md#ffmpeg-and-encoders)).
- **Viewer.** The page has buttons for key combinations a browser keeps to itself (Ctrl+Alt+Del, Alt+Tab, the Windows key), Unicode typing, quality presets (native size, or at most 2160p down to 480p), a frame-rate menu, monitor switching, locking the remote screen, clipboard transfer, file upload, audio and recording. The frame rate is Auto, 30, 60, 90, 120 or 144 fps; Auto asks for the display's refresh rate when it is 90 Hz or more (at most 120), else 60, and the choice applies at once and is remembered on the device. **Stats** overlays the resolution, codec (AV1, HEVC or H.264, and 10-bit) and encoder (GPU or CPU), bitrate, latency and round trip, how long the host waits for a frame's acknowledgement, the host's frame rate, how long the host takes to capture a frame and to encode it, the frames dropped at the host and skipped in the viewer, in total and over the last 10 seconds, and the encoder restarts with the reason for the last one.
- **Connecting.** While the desktop starts, the web console, the desktop app's Desktop tab and the phone apps say what they are waiting for: the session being opened, the host starting its screen, or, when the host says so, someone at the host allowing it (a phone in host mode whose owner has not yet accepted the system's screen recording prompt) or the host's own reason (Windows showing a secure screen, say). After 15 seconds without a picture they offer **Retry** and **Cancel**, with the reasons it can take that long behind the ⓘ button; after 75 seconds they give up and say so, and the gateway closes the attempt at 80 seconds in any case. A page that is closed while it waits stops the wait on the host too. The tab shown for another host starts on an empty stage, with none of the last host's picture, Stats, monitors or zoom; after a drop the same host's last picture stays, dimmed, under the message until the desktop is back. When the host ends the session, the tab says so with **Reconnect**, which connects to the host again.
- **Pointer.** The page draws the remote mouse pointer itself, as the picture's cursor, so it follows your hand at your mouse's own rate instead of arriving with the next frame. The host leaves the pointer out of the video and sends its shape when it changes (an image with its hotspot, sent once and then named by an ID) and its position and visibility when they change; the page scales the shape to the picture's size on screen, sharp on high-density displays. When an application on the host moves the pointer itself, or the mouse is outside the picture, or the session is view-only, the page also draws the pointer where the host says it is; it never moves your own pointer. A pointer that the remote app hides (a game, a video player) is hidden over the picture too. This works on Windows hosts (GetCursorInfo; monochrome pointers such as the text I-beam, which invert the screen, are drawn black with a white outline), on Linux X11 hosts (XFixes) and on macOS hosts (the position from Quartz events, the shape from NSCursor's current system pointer at the display's Retina scale, the capture with AVFoundation's `capture_cursor` off; it needs the Screen Recording permission, which capture needs anyway). macOS has no public way to tell that an application hid the pointer, so there a pointer hidden by a game may stay drawn; lock the mouse instead. Two viewers of one Mac share its capture: while one of them needs the pointer in the video (an older viewer, a recording), both get it there, and the other's page hides its own. The macOS side is built and unit-tested on Linux, not yet run on a real Mac. The desktop app's Desktop tab and the browser client (`remohop web`) draw the pointer the same way. The Windows service's console capture (sign-in and lock screens, UAC prompts) and older hosts keep the pointer in the video, as does a pointer the host cannot read (it falls back after two seconds), and so does the video while a recording runs. The Windows side is cross-compiled and unit-tested on Linux, not run on a real Windows machine yet; pointer images there are as large as Windows makes them for the pointer size setting and display scale.
- **Mouse lock.** For games and 3D apps, **Lock mouse** (or Ctrl+Alt+Shift+M, which the page keeps for itself) locks the mouse to the picture with the browser's Pointer Lock and sends its movement instead of positions; Esc or the shortcut releases it. The page asks for raw movement where the browser offers it (`unadjustedMovement`, Chromium), so this machine's pointer acceleration, macOS's in particular, does not add to the host's. When a remote app hides its pointer the page suggests the lock; with **Auto lock** on, the next click on the picture locks the mouse (that click is not passed on). The host injects relative moves as a mouse does: SendInput without absolute coordinates on Windows (Windows applies its pointer speed; games that read raw input get the movement as sent), XTEST relative motion on X11, and Quartz events with their delta fields on macOS (not verified on a Mac). Relative movement is input like any other: it needs the host's `input` feature and is refused in a view-only session. The desktop app's Desktop tab and `remohop web` have the same **Lock mouse** and **Auto lock** buttons and shortcut (hidden on touch screens); there the gateway passes relative movement on only while the session is not view-only.
- **Recording.** `--record FILE.mp4` (or the Record button) writes the received stream to a fragmented MP4 on this machine without re-encoding.
- **Audio.** `--audio` (or the page's Audio button; Mute silences it without stopping it) forwards what the host plays: the host captures its output with ffmpeg, encodes Opus (libopus, low-delay mode, 20 ms frames, 96 kbit/s) and sends it on its own stream next to the video, so a late video frame never delays sound. The page decodes it with WebCodecs and plays it through Web Audio with a jitter buffer, scheduling every packet against its capture time and the video's own latency so picture and sound stay together. Audio is off unless asked for, belongs to the host's `screen` feature (a host with `screen` off serves none), can be switched off alone with `REMOHOP_DESKTOP_AUDIO=off` on the host, and only ever captures the machine's output, never a microphone. When the host cannot capture, `--audio` stops with the reason and what to install, and the page's button shows the same message. The desktop app's Desktop tab and `remohop web` have the same **Audio** and **Mute** buttons; a web engine without a WebCodecs audio decoder says so instead (WebKitGTK, which the desktop app uses on Linux, may have none). What the host needs:

  | Host | How the output is captured |
  |---|---|
  | Linux | PulseAudio, or PipeWire with `pipewire-pulse`, reachable from the process running `remohop` (it records the monitor of the default output), and an ffmpeg with libpulse and libopus. Tested with a PulseAudio null sink. |
  | Windows | Nothing to install, no "Stereo Mix" needed: `remohop` records the default output itself with WASAPI loopback and pipes the sound to ffmpeg (which needs libopus). While nothing plays it sends silence, so the stream never stalls; when the default output changes (headphones plugged in, another device picked) or an app holds the device in exclusive mode, it opens the new default again by itself and sends silence meanwhile. Only if WASAPI fails does it try a DirectShow loopback device (`virtual-audio-capturer` or an enabled "Stereo Mix"). The sound handling is unit-tested on Linux; the WASAPI calls themselves have not run on a real Windows machine yet, nor has capture from the service with unattended access (session 0). |
  | macOS | macOS cannot record its own output: install a loopback driver such as BlackHole, create a Multi-Output Device (speakers plus BlackHole) in Audio MIDI Setup, select it as the output, and give `remohop` the Microphone permission. Without such a device `--audio` says so; a microphone is never picked on its own. Not verified on a real Mac. |

  `REMOHOP_DESKTOP_AUDIO_SOURCE` on the host names a different source (a PulseAudio source, a DirectShow device, an AVFoundation device name or index).
- **Monitors.** The page's monitor menu switches while the session runs, between one monitor and **All monitors**, a single picture of the whole virtual desktop (also with monitors of different sizes and positions; the gaps are black). Pointer input is mapped onto what is shown. `--display all` or `--display N` starts on one; the command lists the host's monitors. All monitors is one X11 root window on Linux and a GDI capture of the virtual-desktop bounding box on Windows (Desktop Duplication is per monitor, so this view uses more CPU; not verified on a multi-monitor Windows machine). macOS has no all-monitors view: AVFoundation captures one display at a time, and the host reports that instead of offering it.
- **Files.** Drop files from your file manager onto the page, or use its Upload button, to copy them to the host user's Downloads folder (`--upload-dir DIR` picks another host directory) with a progress row per file. It goes through the host's file service, so it needs the `file` feature, never overwrites (an existing name gets ` (1)`), and is refused in a view-only session. Limits: files only (no folders: zip one first); and no copy-and-paste of files. The page hands Ctrl+V to the remote machine, the remote clipboard carries text and images but no file lists, and a browser exposes pasted files only to a paste event, which the remote-keyboard capture would cancel. Drop or Upload, then paste the file's path from the remote file manager.
- **Numbers.** `remohop <ID> desktop --bench` (`--bench-duration 20s`, `--audio`, `--json`) opens a session without a browser and reports frame rate, video bitrate and capture-to-received latency (host clock to arrival, with the session's clock-offset estimate), plus the host's own pipeline delay (split into capture, up to the encoder, and encode, where the host's ffmpeg is 6.1 or newer) and drops. Measured in a Linux container (4 vCPU, ffmpeg 6.1.1, Xvfb 1280x720 with a changing picture, loopback QUIC between the two ends, `REMOHOP_BENCH_REPORT=1 go test ./internal/svc/desktop -run TestBenchReportXvfb -v`):

  | Stream | fps | video | capture to received (mean, p95) |
  |---|---|---|---|
  | H.264 libx264, 60 fps | 60.0 | 2.4 Mbit/s | 5.9 ms, 8.5 ms |
  | H.264 libx264, 30 fps | 30.0 | 1.5 Mbit/s | 6.7 ms, 9.0 ms |
  | AV1 SVT-AV1 (software), 30 fps | 30.0 | 1.7 Mbit/s | 70.0 ms, 72.1 ms |
  | AV1 SVT-AV1 (software), 10-bit, 30 fps | 30.0 | 3.4 Mbit/s | 75.2 ms, 84.1 ms |
  | HEVC libx265, 30 fps | 29.9 | 3.2 Mbit/s | 57.3 ms, 133.2 ms |
  | HEVC libx265, 10-bit, 30 fps | 29.4 | 3.1 Mbit/s | 134.9 ms, 193.0 ms |
  | HEVC libx265, 60 fps | 31.4 | 3.1 Mbit/s | 100.4 ms, 180.9 ms |

  The HEVC and 10-bit rows were measured later on the same container while other work shared its CPU (there libx264 at 30 fps took 14.9 ms, p95 25.0); libx265 is sensitive to that: on a quiet run it took 25 ms (p95 32 ms) at 720p30, and 141 ms at 1080p30, where libx264 took 25 ms and SVT-AV1 87 ms. It cannot keep up with 60 fps at 720p on 4 cores, so the host lowers the frame rate. That is why software HEVC ranks below libx264 and SVT-AV1; HEVC is meant for GPU encoders, which were not available here.

  These stop at the moment a frame reaches the viewer process, and x11grab stamps a frame when it grabs it, up to one frame period after the screen changed. The true change-to-picture figure, measured in headless Chromium 157 (H.264, 800x300, 30 fps; the test flashes a patch of the remote screen and a `requestAnimationFrame` loop notes when the canvas shows it, so it includes up to 33 ms of grab wait and up to 16 ms of detection): median 31 ms, p95 47 ms over 40 flashes (`go test ./internal/svc/desktop -run TestViewerPageXvfb -v`). Audio at 96 kbit/s adds 50 packets per second; its capture time is estimated from packet arrival (the host assumes a 37 ms capture-and-encode pipeline), so its capture-to-received mean of 47 ms is mostly that assumption, not an independent measurement. Real links add their own round trip, and a GPU encoder changes the encode figure.

The viewer listens on `127.0.0.1` behind a random URL; Ctrl-C ends it. The host needs ffmpeg with an H.264, HEVC or AV1 encoder (see [Screen sharing and ffmpeg](#screen-sharing-and-ffmpeg) and [troubleshooting.md](../troubleshooting.md#ffmpeg-and-encoders)).

A macOS host needs the Screen Recording permission to capture and Accessibility for input. macOS gives the screen to one capture at a time, so all sessions of a macOS host share a single capture; `REMOHOP_MAC_DIRECT_CAPTURE=1` on the host turns that off (one capture per session) if the shared one misbehaves.

## Real-time mode

On the session's reliable stream, one lost packet holds back every video frame behind it until QUIC has sent it again, a round trip or more later. On Wi-Fi, a phone's radio or a long path that is visible as stutter, although the link has bandwidth to spare. In real-time mode the video frames go as QUIC datagrams (RFC 9221) instead, inside the same session: as encrypted and authenticated as everything else, but never resent and never held up by one another. Everything else stays on the stream: the stream parameters, input, the pointer, statistics, key frame requests, and audio (its own stream).

- **When.** Real-time mode is on by default (`auto`) on every UDP path: LAN, direct, punched, router-mapped and relayed (a relay passes the session's UDP packets as they are, datagrams included). Over the websocket bridge, where datagrams ride on TCP and there is nothing to gain, `auto` keeps the stream. `--transport realtime` uses datagrams wherever the session has them, `--transport stream` never. The quality menu's **Real-time video** (auto, on, off) does the same in the page, in the desktop app's Desktop tab and in `remohop web`, switches the running session and is remembered on the device; `--transport` overrides it when the session starts. `REMOHOP_DESKTOP_TRANSPORT=stream` on the host keeps all its sessions on the stream. **Stats** shows the transport, the loss the viewer measures, the parity added, and the frames rebuilt and lost.
- **How.** The host cuts every frame into shards that fit one datagram (QUIC says how large they may be, which grows as it discovers the path's MTU) and adds Reed-Solomon parity: in groups of up to 32 shards, any 32 of a group's shards rebuild it. The viewer reports twice a second how many shards arrived, and the host sets the parity from that: enough that a group is lost about once in a thousand (once in ten thousand for key frames), from 10 % of the data on a clean link to 50 % on a lossy one (a frame of one shard always gets one parity shard). **Stats** shows the parity as a share of the bytes sent; on a screen with small changes, whose frames mostly fit one shard, that is close to 100 % of very little. Shards of different groups are sent interleaved, so a burst of losses is spread over the groups. A frame that cannot be rebuilt is dropped, the viewer shows the frames before it, drops the frames after it up to the next key frame and asks for one at once, which the running encoder serves (see Key frames); frames lost on the way are acknowledged with the next one, so the host's flow control does not wait for them, and when acknowledgements stop because nothing arrives at all (an outage), the host takes the frames as lost after a second and starts again from a key frame.
- **Pacing.** QUIC's congestion control decides how fast datagrams leave, as it does for the stream. The host paces the shards at no more than QUIC's congestion window per round trip, so that frames that do not fit wait where it can still drop them: when frames queue there for half a second it lowers the bitrate, as it does when acknowledgements come back late, and it drops frames when the queue reaches the flow-control window (300 ms or more). Within that, a frame of the usual size leaves at once and a key frame is spread over most of a frame period.
- **Falling back.** The viewer goes back to the stream by itself (with `auto`) when no datagram arrives for 3 s while the host is sending, or when more than a quarter of the frames are lost over 5 s; the host does when the path's datagrams cannot carry 256 bytes or sending fails. A frame larger than 4 MB goes on the stream.
- **Compatibility.** The viewer offers real-time mode when it opens the session and the host says whether it took it; a host or a viewer that predates it streams as before, with newer ones too. The phone apps' screen sharing (host mode) speaks it as well.
- **Limits.** Both sides bound what the other can make them hold: a frame is at most 4 MB and a shard 1500 bytes, a group has at most 32 data and 32 parity shards, and a viewer keeps at most 48 frames (24 MB) in reassembly and 64 complete frames (24 MB) waiting for an earlier one. The host does not read the viewer's datagrams.
- **Numbers.** Measured on one Linux machine (4 vCPU) over loopback QUIC with simulated round trip and random packet loss in both directions (`REMOHOP_REALTIME_REPORT=1 go test ./internal/svc/desktop -run TestRealtimeReport -v`), with a synthetic 60 fps H.264 source whose frame sizes follow the bitrate the host sets (as an encoder's do; 3 Mbit/s when nothing is lost) and a viewer that consumes every frame at once; 10 s per row. Frame interval and stall time (the total of gaps between frames longer than 50 ms, per 10 s) are measured where the frames reach the viewer; latency from capture to arrival.

  | Round trip, loss | Transport | fps | Video | Frame interval p50 / p95 | Stall per 10 s | Latency p50 / p95 |
  |---|---|---|---|---|---|---|
  | 20 ms, 0 % | stream | 60.0 | 3.0 Mbit/s | 16.6 / 17.7 ms | 0 ms | 11.6 / 12.5 ms |
  | | real-time | 59.9 | 3.0 Mbit/s | 16.6 / 17.7 ms | 0 ms | 11.5 / 12.7 ms |
  | 20 ms, 1 % | stream | 60.0 | 3.0 Mbit/s | 16.5 / 36.2 ms | 159 ms | 12.0 / 33.4 ms |
  | | real-time | 60.0 | 3.0 Mbit/s | 16.7 / 22.0 ms | 0 ms | 11.9 / 42.6 ms |
  | 20 ms, 3 % | stream | 60.8 | 3.0 Mbit/s | 16.6 / 42.2 ms | 811 ms | 20.8 / 120 ms |
  | | real-time | 58.1 | 2.1 Mbit/s | 16.8 / 22.2 ms | 390 ms | 12.5 / 192 ms |
  | 20 ms, 5 % | stream | 59.5 | 2.2 Mbit/s | 16.4 / 45.0 ms | 1617 ms | 23.4 / 154 ms |
  | | real-time | 51.0 | 1.0 Mbit/s | 17.0 / 39.6 ms | 1158 ms | 11.8 / 345 ms |
  | 40 ms, 0 % | stream | 60.0 | 3.0 Mbit/s | 16.6 / 19.1 ms | 0 ms | 21.7 / 24.1 ms |
  | | real-time | 59.8 | 3.0 Mbit/s | 16.6 / 20.1 ms | 62 ms | 21.8 / 26.3 ms |
  | 40 ms, 1 % | stream | 58.9 | 2.4 Mbit/s | 16.4 / 42.1 ms | 1766 ms | 28.5 / 241 ms |
  | | real-time | 56.8 | 2.1 Mbit/s | 16.6 / 41.5 ms | 180 ms | 53.1 / 240 ms |
  | 40 ms, 3 % | stream | 49.0 | 0.8 Mbit/s | 16.4 / 74.2 ms | 3828 ms | 22.3 / 463 ms |
  | | real-time | 42.5 | 0.7 Mbit/s | 16.7 / 42.4 ms | 2653 ms | 21.9 / 445 ms |
  | 40 ms, 5 % | stream | 48.0 | 1.1 Mbit/s | 16.1 / 75.8 ms | 4547 ms | 27.5 / 653 ms |
  | | real-time | 36.7 | 0.6 Mbit/s | 16.9 / 70.6 ms | 3397 ms | 22.1 / 546 ms |

  At 1 % loss real-time mode takes the stalls away (none at 20 ms, a tenth at 40 ms) at the same frame rate and nearly the same bitrate. With more loss it still stalls less and its frame intervals are steadier, but QUIC's congestion control (Cubic) reads every lost packet as congestion and holds the session's rate down whichever transport carries the video, and in real-time mode the parity (up to half of the data, all of it for frames of one shard) comes out of that rate: the bitrate falls further, the host lowers the frame rate sooner, and the slowest frames (large key frames, paced into a narrow window) arrive later than on the stream. On such links `--transport stream` may suit better. Not measured yet: real Wi-Fi and mobile links, whose losses come in bursts and whose radios retransmit themselves, a real encoder on a lossy link (each lost frame costs a key frame, served by the running encoder only where it can force one), and bandwidth-limited links. The encoders do not use intra refresh, which would heal a loss without a whole key frame.

## Screen sharing and ffmpeg

The host (the computer whose screen is shared) encodes its screen with ffmpeg, which it runs as a separate program. It uses, in this order:

1. the program that `REMOHOP_FFMPEG` names;
2. `ffmpeg` on `PATH`, the system's (`winget install Gyan.FFmpeg`, `brew install ffmpeg`, `apt install ffmpeg`);
3. RemoHop's own copy, on Windows and macOS.

RemoHop's copy is downloaded only when someone asks for it: `remohop ffmpeg install`, or **Install screen sharing component** in the desktop app (on Home, while incoming connections are on) and in the Quick Support window, which show its progress. It is a build pinned in RemoHop's source: a fixed, versioned file and its SHA-256. The download goes over HTTPS, through the proxy that `HTTPS_PROXY` names if there is one, is checked against that hash before it is unpacked, and only the `ffmpeg` program is taken out of it. A file that does not match is deleted and never run.

| Host | Build | Download |
|---|---|---|
| Windows x64 / arm64 | ffmpeg 9.0.2 from [BtbN/FFmpeg-Builds](https://github.com/BtbN/FFmpeg-Builds) (the build of 31 October 2026) | 195 MB / 137 MB |
| macOS, Apple silicon / Intel | ffmpeg 9.1 from [Martin Riedl's build server](https://ffmpeg.martin-riedl.de/) (signed; macOS 12 or newer) | 29 MB / 34 MB |

All of them are GPL builds. They include libx264, the fast software H.264 encoder the host falls back to where no hardware encoder works (a virtual machine, a computer without a GPU); builds under the LGPL lack it. The Windows builds also include libzmq, with which the host asks the running encoder for a key frame (see *Key frames* above) instead of restarting it; earlier versions of RemoHop downloaded Gyan's "essentials" build for Windows x64, which has no libzmq. RemoHop runs ffmpeg as a separate program and does not ship it: the computer downloads it from its publisher.

The program goes to `%LocalAppData%\remohop\ffmpeg\ffmpeg.exe` on Windows and to `~/Library/Application Support/remohop/ffmpeg/ffmpeg` on macOS (under `REMOHOP_CONFIG_DIR`, when that is set), next to `ffmpeg.json`, which says what it is. On macOS RemoHop clears the download quarantine of that one file. `remohop ffmpeg` (and `remohop doctor`) shows which ffmpeg is used and its version; `remohop ffmpeg remove` deletes RemoHop's copy. A newer RemoHop may pin another build: `remohop ffmpeg` then says so, and `remohop ffmpeg install` replaces the copy. The desktop app and the Quick Support window replace it themselves, in the background, when they start; the old program is used until the new one is checked and in place, and stays if the download fails. Only a copy that RemoHop downloaded (with its `ffmpeg.json`) is replaced: an ffmpeg that `REMOHOP_FFMPEG` names or that is on `PATH` is never touched, and nothing is downloaded while downloads are switched off.

On managed computers, `REMOHOP_FFMPEG_DOWNLOAD=off` in the environment (or `remohop config set ffmpeg-download off`) switches downloads off: the windows then say so and offer no button. A copy that is already there is still used.

The Windows service (unattended access) runs as LocalSystem with its own directory, `%ProgramData%\RemoHop`, and never uses a copy from a user's profile: that user could replace it with a program the service would then run as LocalSystem. It finds ffmpeg the same way, with its own environment: `REMOHOP_FFMPEG` in the service's environment, the machine's `PATH` (not a user's), then a copy of its own in `%ProgramData%\RemoHop\ffmpeg`. The desktop app gives it that copy: when **Unattended access** is turned on and the service has no ffmpeg, the same administrator step that installs the service downloads the pinned build again, checks it the same way, and installs it there (the switch shows *Working…* until it is done). With unattended access already on, **Install screen sharing component** asks Windows for an administrator once more and installs the service's copy too. From an elevated prompt, `remohop ffmpeg install --service` does the same, and `remohop ffmpeg` shows what the service uses. When a newer RemoHop pins another build, the service's copy is replaced at the next administrator step the user takes anyway: **Update the unattended-access service too** after the app upgrades itself (the service's own program, which holds the pin, changes only then), turning unattended access on, or `remohop ffmpeg install --service`. The app never asks for an administrator just for that.

The service's copy is not copied from the user's: it is downloaded and checked anew, as the administrator. Its directory belongs to the Administrators and only SYSTEM and the Administrators can open it, like the rest of `%ProgramData%\RemoHop`; a directory there that someone else made, or that contains links, is moved aside first. The service itself runs its copy only when that is still so. Downloads switched off by `REMOHOP_FFMPEG_DOWNLOAD=off` (in the user's or the machine's environment), by the user's setting or by the service's own (`set REMOHOP_CONFIG_DIR=%ProgramData%\RemoHop & remohop config set ffmpeg-download off`, elevated) install nothing for it. On macOS and Linux the unattended-access service runs as the user, with the user's directory, and uses the user's copy.

## GUI automation

These commands drive the remote pointer and keyboard. Coordinates are pixels of the selected display as a full-size screenshot shows it, with 0,0 at the top left:

```bash
remohop dev click 412 230
remohop dev move 800 12
remohop dev type "hello world"
remohop dev press ctrl+a Delete
remohop dev scroll 0 5
```

If you measured coordinates in a downscaled screenshot, pass its size:

```bash
remohop dev screenshot --max-width 1280 -o s.png
remohop dev click 640 360 --scale-from 1280x720
```

Use `-d` with a monitor index or name from `screenshot --list`. Do not type secrets with `type`: the text passes through your terminal or agent transcript.
