# Recording remote desktop sessions on the host

A grant can record its sessions (`remohop host grant NAME --record`). Until
now that covered terminals and commands only (asciicast files written by
`internal/grant/cast.go`). Remote support tools that are used where
compliance matters (TeamViewer, BeyondTrust) record desktop sessions too.
This records the remote desktop of a session on such a grant, on the host.

## What is recorded

The video the host sends that session's viewer, as it sends it: the
encoded frames go into a fragmented MP4 (`internal/svc/desktop/mp4.go`,
`Recorder`, the same code the viewer's `--record` uses), never decoded or
encoded again. Recording costs a copy of each frame and a write; no CPU
goes into a second encoder.

So the recording is what the viewer saw, not the whole screen:

- a viewer that zooms (desktop-roi.md) is sent the region, and the
  recording shows the region;
- a quality preset, another monitor or another codec changes what is sent,
  and the recording follows. A change of codec or picture size cannot go on
  in the same MP4 track, so `Recorder` finishes the file and continues in a
  new one next to it (`NAME-2.mp4`, ...); a restart of the encoder with the
  same parameters stays in the same file;
- frames the host drops for this viewer (congestion, a full window) are not
  in the recording either; frames sent as datagrams that the network then
  lost are.

The pointer is part of the screen people want to see in a recording. A
viewer that draws the pointer itself gets a video without it, so while the
host records a session it keeps the pointer in the video, as the viewer's
own recording does. The viewer is told so in the Hello and shows the
video's pointer.

Sound is not recorded, even for a viewer that gets the host's audio (it
goes over a stream of its own). Adding it means a second track in the MP4
and keeping the two in step; it can come later.

The phone apps' own screen sharing (the provided screen) records the same
way: one recording per viewer, of what that viewer is sent.

## Where it goes, and who is told

`hostd.Session.StartRecording` decides and names; the desktop service
writes. The host records only for a session on a grant whose `Record` is
set. The file goes to `recordings/GRANT/` in the config directory, where
the grant's casts go, with the same modes (files 0600, directories 0700),
named `TIME-desktop-N-sessionID.mp4`: the UTC time, a number counting the
host's recordings, and the session's ID.

- The audit log gets `grant-recording` when it starts (kind `desktop`, the
  file) and `grant-recording-end` when it ends (the number of files, their
  total size, how long it ran and why it ended).
- The host's front end gets `hostd.NoticeRecording` at both ends. The
  desktop app says from the tray, when it starts, that the session is
  being recorded.
- The recording sinks (`hostd.RegisterRecordingSink`) are told when it
  ends, with `Kind` `desktop`, `Format` `mp4` and every file in `Files`
  (`Path` is the first). A recording with no frames leaves no file and is
  not passed to the sinks.

## Bounds

- **Size.** At most 2 GiB a session, all its files together
  (`maxHostRecording`). Past it the recording stops with
  `recording stopped: size limit reached` (the words a cast uses at its own
  64 MiB limit), and the session goes on unrecorded.
- **The disk.** Frames are written on a goroutine of their own, through a
  queue of at most 256 frames and 64 MiB. When the disk falls further
  behind, frames are left out up to the next key frame, so the file stays
  decodable; the session never waits for the disk. A write that fails ends
  the recording, with the error as its reason, not the session.
- **Free space.** The host has no helper to read free disk space for any
  directory on every platform, so it does not check before it starts; a
  full disk ends the recording as any failed write does.

A recording that cannot start (its directory or file cannot be created)
leaves the session unrecorded, as a terminal's does, with the reason in the
audit log. Refusing the session instead would be the stricter choice for
compliance; it would be a setting of its own.
