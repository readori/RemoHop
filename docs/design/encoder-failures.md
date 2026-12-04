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

A Windows 11 PC with Intel Quick Sync, the host running in the user's
session, right after a restart made with the remote restart feature: for
the first few minutes the encoder (`hevc_qsv`) exited about every 10 s with

```
Error encoding a frame: Invalid data found when processing input
```

first on the GPU chain, then on the default chain. That made 24 or more
restarts. The session stayed connected, but the picture paused at every
restart. A few minutes after boot, the same build ran 90 s without an exit.

The host never stepped in. Its only rule was "more than 3 failures within
30 s end the session", and failures 10 s apart never reach that.

## Why the encoder failed

The message does not come from the capture. In ffmpeg 7.1 the only
`AVERROR_INVALIDDATA` that Quick Sync's encoder (`libavcodec/qsvenc.c`,
`ff_qsv_encode`) returns is after `MFXVideoCORE_SyncOperation` (timeout
1000 ms), whose result ffmpeg does not check: when the GPU did not finish
the frame, the bitstream is empty, its frame type is 0, and ffmpeg logs
`Invalid FrameType:0.` and gives up with "Invalid data". So the GPU did not
finish an encode within a second, or reported an error (busy, hung, device
lost) that ffmpeg did not pass on.

A change of the captured screen gives other errors:

- ddagrab (`libavfilter/vsrc_ddagrab.c`) checks every frame's size and
  format against those it started with and ends with
  `Output parameters changed!` (`AVERROR_OUTPUT_CHANGED`);
- a frame of another size reaching an encoder that cannot change size
  fails in `libavcodec/encode.c` with "Frame size or pixel format does not
  match the encoder" (`EINVAL`, "Invalid argument").

Both chains feed the same Quick Sync encoder (the default chain only
converts on the CPU first), which is why giving up the GPU chain did not
help. Our best explanation is that Quick Sync is not reliable while
Windows and the graphics driver are still busy after boot (driver and
service start-up, updates, sign-in work). That fits failures in both chains,
a steady pace and the problem going away by itself. On the PC itself, the
check is whether `Invalid FrameType:0.` comes just before each exit (see
[below](#checking-on-real-hardware)).

The log from before this change could not show that line. The exit's
error text was:

```
[enc:hevc_qsv] Error encoding a frame: Invalid data found when processing input; Task finished with error code -1094995529; Terminating thread
```

-1094995529 is `AVERROR_INVALIDDATA`. qsvenc logs `Invalid FrameType` at
error level, so `-loglevel error` prints it. But the host kept only the
last 3 lines of ffmpeg's error output, and those are the ffmpeg program's
own report of the failure, which comes after the encoder's message. Exit
errors now also keep up to two earlier lines that one of ffmpeg's
components wrote (`[hevc_qsv @ ...] ...`, `[Parsed_ddagrab_0 @ ...]
...`: `exitText` in `host.go`). This also matters for ddagrab's `Output
parameters changed!`, which the same cut could hide from the rule in
[Changes of the captured screen](#changes-of-the-captured-screen).

In ffmpeg 7.1 the only other `AVERROR_INVALIDDATA` in the Quick Sync HEVC
encoder is in `qsvenc_hevc.c`, while it opens, when the parameter sets from
the driver are not what it expects. That would fail when the encoder opens,
not with "Error encoding a frame" after frames were delivered. If the new
log shows no `Invalid FrameType` before the report, the cause is still
open. Either way, the rules below handle the failures.

## Rules

`onEncoderExit` keeps the failures of the last `slowFailWindow` (3 min).

1. **Fast (unchanged).** More than 3 failures within 30 s end the session
   with "encoder keeps failing": the encoder cannot run here.
2. **GPU chain.** A second failure on the GPU chain within the 3 minutes
   (it was 30 s) moves the session to the default chain. This is logged at
   Info level: "the GPU chain keeps failing; using the default one".
3. **Slow.** The 4th failure within 3 minutes, whatever the pace, moves a
   session with a hardware encoder to the best software encoder: every
   hardware encoder is excluded, not just the one that failed, because
   another codec on the same GPU (`h264_qsv` after `hevc_qsv`) fails the
   same way. Logged at Info: "the hardware encoder keeps failing; using a
   software encoder for now", with the encoder, the count, the window, the
   wait before it is tried again, and the error. The viewer's warning says
   so too. The failure list starts again from empty.
4. **Back to hardware.** After `hwRetryFirst` (5 min), the session goes
   back to the hardware encoder, with the GPU chain allowed again
   ("trying the hardware encoder again"). If it is still failing, rule 3
   moves the session to software again, and the next wait is twice as long:
   10, 20, then 40 min at most.

Rule 3 does not apply when the viewer chose the encoder, or when there is
no software encoder. The session then goes on restarting as before, and the
host logs this once.

With failures 10 s apart, as seen, the GPU chain is given up at the 2nd
failure (10 s) and Quick Sync at the 4th (30 s), instead of 24 or more
pauses spread over minutes. Five minutes later Quick Sync is tried again,
which by then is usually past the start-up problem.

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
2. In the host log, look for the encoder's error text in "encoder exited,
   restarting" (with this change it keeps the encoder's own line as well
   as ffmpeg's report). If it includes `Invalid FrameType:0.`, the
   explanation above holds; if the line before the report is something
   else, that is the cause to look at. If it says `Output parameters changed!` or `Frame size or
   pixel format does not match`, the screen changed. Please send the lines
   either way.
3. Expect, within about 30 s of the first exit: "the GPU chain keeps
   failing", then "the hardware encoder keeps failing; using a software
   encoder for now" with `next=libx264` (or another software encoder), and
   no more pauses after that. The viewer's warning names the software
   encoder.
4. About 5 minutes later: "trying the hardware encoder again", then
   "encoder started" with `encoder=hevc_qsv` and `gpu_chain=true`, and no
   further exits.
5. Change the display resolution during a session (Settings > Display), on
   ddagrab and with `REMOHOP_WIN_CAPTURE=gdigrab`. The session should
   restart once at the new size ("the captured screen changed" or "the
   screen's size changed"), with no "encoder keeps failing".
