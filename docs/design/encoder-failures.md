# Encoder failures

How the desktop host counts encoders that exit after they delivered
frames, and what it does when they keep exiting. The code is in
`internal/svc/desktop/failures.go` and `onEncoderExit` in `host.go`.
Encoders that deliver nothing at all are handled separately, in `stall.go`.

- [What was seen](#what-was-seen)
- [Why the encoder failed](#why-the-encoder-failed)
- [Rules](#rules)
- [Changes of the captured screen](#changes-of-the-captured-screen)
- [Checking on real hardware](#checking-on-real-hardware)

## What was seen

A Windows 11 PC with Intel Quick Sync, with the host running in the user's
session. Right after a restart made with the remote restart feature, the
encoder (`hevc_qsv`) exited about every 10 s for the first few minutes,
with

```
[enc:hevc_qsv] Error encoding a frame: Invalid data found when processing input; Task finished with error code -1094995529; Terminating thread
```

It failed on the GPU chain first, then on the default chain: 24 or more
restarts. The session stayed connected, but the picture paused at every
restart. A few minutes after boot, the same build ran 90 s without an exit.

The same exits came 85 minutes after boot, in an iPhone session that
captured with gdigrab at 10 fps without the GPU chain. There were 3 exits
about 10 s apart, right after an in-place frame-rate change, and none after
a later restart. So boot is not required.

The host never stepped in. Its only rule was "more than 3 failures within
30 s end the session", and failures 10 s apart never reach that.

## Why the encoder failed

-1094995529 is `AVERROR_INVALIDDATA`. In ffmpeg's Quick Sync encoder
(`libavcodec/qsvenc.c`, `ff_qsv_encode`; the same in 7.1 and master), the
only place that returns it while frames are being encoded is after
`MFXVideoCORE_SyncOperation`. ffmpeg does not check that call's result.
When the frame failed, the bitstream comes back empty with frame type 0,
and ffmpeg logs `Invalid FrameType:0.` at error level, then gives up with
"Invalid data". (The only other `AVERROR_INVALIDDATA` in the HEVC encoder,
in `qsvenc_hevc.c`, happens while the encoder opens, not after frames
were delivered.)

The most likely failure is a coded frame too large for its buffer.
`qsvenc.c` gives each frame a bitstream buffer the size of the
rate-control buffer (`packet_size` from `BufferSizeInKB`). The host already
met this once, at the lowest automatic bitrate: every `hevc_qsv` encoder of
a session died at its first scheduled key frame, frame `-g`. Ten seconds of
small frames had lowered the quantiser, and the key frame no longer fitted
(the comment on `qsvVBV` in `encoder.go`). The floor added then (half a bit
per output pixel, at least 1 Mbit) is not always enough. Everything seen
fits this:

- Hardware encoders run with `-g` of 10 s of frames (`gopFrames`), and the
  exits are 10 s apart. Each new encoder dies at its first scheduled key
  frame, and the next one starts the count again.
- A still or nearly still screen is what lowers the quantiser: an idle
  desktop after boot, or an iPhone session watching at 10 fps.
- Both chains feed the same encoder with the same buffer, so giving up the
  GPU chain does not help.
- It stops when the screen gets busier or the bitrate higher (a larger
  buffer), so it seems to go away by itself.

The in-place rate change does not reconfigure Quick Sync. It replaces the
enable expression of a `shuffleframes` filter in front of the encoder
(`rate.go`), so the encoder gets fewer frames. The encoder's bitrate,
frame rate and buffer stay as they were started. ffmpeg's command-line
program never changes a running encoder's `bit_rate`, so the
`MFXVideoENCODE_Reset` path in `qsvenc.c` (`update_parameters`) does not run.
What follows a rate change is the restarts it causes and fewer, smaller
frames: the same conditions as above. There is no reason to turn in-place
changes off for Quick Sync. Doing so would cost a key frame and a pause at
every rate step, and the buffer fix below covers the failure.

The other explanations considered were a GPU too busy to finish a frame
within the sync's 1000 ms right after boot, and a change of the captured
screen. The first does not explain the second sighting. A screen change
gives other errors: ddagrab (`libavfilter/vsrc_ddagrab.c`) ends with
`Output parameters changed!`, and a frame of another size fails in
`libavcodec/encode.c` with "Frame size or pixel format does not match the
encoder" (`EINVAL`).

The logs so far could not show `Invalid FrameType`. The host kept only the
last 3 lines of ffmpeg's error output, which are the ffmpeg program's own
report and come after the encoder's line. Exit errors now also keep up to
two earlier lines that one of ffmpeg's components wrote (`[hevc_qsv @ ...]
...`, `[Parsed_ddagrab_0 @ ...] ...`: `exitText` in `host.go`). This also
matters for ddagrab's `Output parameters changed!`, which the same cut
could hide from the rule in [Changes of the captured
screen](#changes-of-the-captured-screen).

## Rules

`onEncoderExit` keeps the failures of the last `slowFailWindow` (3 min).

1. **Fast (unchanged).** More than 3 failures within 30 s end the session
   with "encoder keeps failing": the encoder cannot run here.
2. **Quick Sync buffer.** A Quick Sync exit with `Invalid FrameType`, or
   with "Error encoding a frame: Invalid data found when processing input"
   (all an older error text kept), doubles the floor of that encoder's
   buffer for the rest of the session (`qsvBoost`: 2, 4, then 8 times, up to
   4 bits per pixel, a third of an uncompressed NV12 frame). It is logged
   at Info: "a coded frame did not fit Quick Sync's buffer; restarting the
   encoder with a larger one". Such an exit does not give up the GPU
   chain. It still counts as a failure, so once the buffer is as large as
   it gets, the next one meets rule 4. A larger buffer lets the rate
   control make larger frames. Here that means the key frames, which
   would otherwise have killed the encoder.
3. **GPU chain.** A second failure on the GPU chain within the 3 minutes
   (it was 30 s) moves the session to the default chain. This is logged at
   Info level: "the GPU chain keeps failing; using the default one".
4. **Slow.** The 4th failure within 3 minutes, whatever the pace, moves a
   session with a hardware encoder to the best software encoder: every
   hardware encoder is excluded, not just the one that failed, because
   another codec on the same GPU (`h264_qsv` after `hevc_qsv`) fails the
   same way. Logged at Info: "the hardware encoder keeps failing; using a
   software encoder for now", with the encoder, the count, the window, the
   wait before it is tried again, and the error. The viewer's warning says
   so too. The failure list starts again from empty.
5. **Back to hardware.** After `hwRetryFirst` (5 min), the session goes
   back to the hardware encoder, with the GPU chain allowed again
   ("trying the hardware encoder again"). If it is still failing, rule 4
   moves the session to software again, and the next wait is twice as long:
   10, 20, then 40 min at most.

Rule 4 does not apply when the viewer chose the encoder, or when there is
no software encoder. The session then goes on restarting as before, and the
host logs this once.

With the overflow seen, 10 s apart, the buffer doubles at the 1st, 2nd
and 3rd failure. If the explanation above is right, one of those encoders
keeps running. If not, the 4th failure (30 s) moves the session to software,
instead of 24 or more pauses spread over minutes, and Quick Sync is tried
again five minutes later. With other failures 10 s apart, the GPU chain is
given up at the 2nd and Quick Sync at the 4th.

Tests: `failures_test.go`, with a fake clock (`exitClock`) and a fake
encoder choice (`selectEncoderFn`).

## Changes of the captured screen

Every restart discovers the capture again (`startEncoder` → `ffmpegArgs`),
so a new encoder always gets the screen's current size. Two changes make
that happen:

- An exit whose error says ddagrab's `Output parameters changed` is a
  restart, not a failure. It does not count towards the rules above and
  does not give up the GPU chain. More than 3 within 30 s count as
  failures again, so a screen that keeps changing cannot restart forever.
- On Windows, `screenChanged` (asked every 2 s) compares the captured area
  with the monitors as Windows lists them now (`displayChanged`): the
  monitor at the captured origin, or the bounding box for the all-monitors
  view. gdigrab would otherwise go on capturing the old area without an
  error. The service's console-session capture is left out, because this
  process may not see that session's monitors.

## Checking on real hardware

On the Windows PC with Quick Sync, with a build of this branch (every
line named below is logged at Info level, so the host's usual log is
enough):

1. Restart the PC from the console, reconnect at once, and keep the session
   open for 10 minutes.
2. In the host log, look at the error in "encoder exited, restarting" and
   in "a coded frame did not fit Quick Sync's buffer". With this change it
   keeps the encoder's own line as well as ffmpeg's report.
   `Invalid FrameType:0.` confirms the empty bitstream. If the line before
   the report is something else, that is the cause to look at.
   `Output parameters changed!` or `Frame size or pixel format does not
   match` means the screen changed. Please send the lines either way.
3. Expect "a coded frame did not fit Quick Sync's buffer" with
   `buffer_times=2`, then perhaps 4 and 8, 10 s apart, and then no more
   exits. In "encoder arguments" (debug level) `-bufsize` grows by the same
   factor. If `buffer_times=8` still fails, expect "the hardware encoder
   keeps failing; using a software encoder for now" with `next=libx264`
   (or another software encoder), and no more pauses after that.
4. If the session went to software: about 5 minutes later, "trying the
   hardware encoder again", then "encoder started" with
   `encoder=hevc_qsv` and `gpu_chain=true`.
5. A few minutes after boot, in a session from the iPhone, change the
   rate several times: switch the viewer's quality or bandwidth setting,
   or limit the network. Look for "frame rate changed in place", then
   leave the screen still for 30 s. Watch for exits as in steps 2 and 3,
   at 10 fps with gdigrab too (`REMOHOP_WIN_CAPTURE=gdigrab`).
6. Change the display resolution during a session (Settings > Display), on
   ddagrab and with `REMOHOP_WIN_CAPTURE=gdigrab`. The session should
   restart once at the new size ("the captured screen changed" or "the
   screen's size changed"), with no "encoder keeps failing".
