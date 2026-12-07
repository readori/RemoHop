# Linux host on Wayland

Status: in progress, opt-in. Item 4 of the list of gaps against other
remote desktop apps. A feasibility prototype ran in a container (results
below). The Mutter backend (`REMOHOP_WAYLAND=mutter`) and the portal
backend (`portal`, and `auto` to choose) are in the repository; the default
is still X11 until the checks on real desktops (risks 1 to 5) pass.

## The problem

A Linux host captures with ffmpeg's `x11grab` and injects input with XTEST
(`internal/inject/x11_linux.go`). On a Wayland session that reaches only
XWayland:

- `discoverCapture` (`x11_linux.go`) finds XWayland's display and captures a
  black or partial picture with the warning "only X11 (XWayland) windows are
  captured and input may be ignored". Without XWayland it fails and tells
  the user to log in to "GNOME on Xorg".
- `internal/svc/input` has the same limit ("input reaches only X11
  (XWayland) windows").

Ubuntu since 21.04 and Fedora since 25 start GNOME on Wayland by default,
and Ubuntu 25.10 and Fedora 43 removed the Xorg session from GNOME. A Linux
desktop host that needs X11 is a host most new Linux desktops cannot run.

## What Wayland offers

A Wayland client cannot read the screen or send input to other clients.
The compositor offers both over D-Bus, and hands the picture over as a
PipeWire stream:

1. **The desktop portal** (`org.freedesktop.portal.ScreenCast` and
   `.RemoteDesktop`). It works on every desktop with a portal backend:
   GNOME, KDE and wlroots (sway, Hyprland). The user confirms in a dialog
   the first time. With `persist_mode` 2 the portal returns a
   `restore_token`, and a later session that passes it starts without a
   dialog until the user revokes it.
2. **Mutter's own API** (`org.gnome.Mutter.ScreenCast` and
   `org.gnome.Mutter.RemoteDesktop` on the session bus). This is what the
   portal's GNOME backend and gnome-remote-desktop call. It has no dialog:
   any process of the logged-in user can call it, as any X11 client can
   capture today. GNOME shows its "screen is being shared" indicator, from
   which the user can stop it. GNOME only.

## Prototype results (2026-12-02, container, no GPU)

A Go program with `github.com/godbus/dbus/v5` against `mutter 46.2
--headless --wayland --no-x11 --virtual-monitor 1280x720`, with PipeWire
1.0.5 and WirePlumber:

- `RemoteDesktop.CreateSession`, then `ScreenCast.CreateSession` with
  `remote-desktop-session-id`, `Session.RecordMonitor("")` with
  `cursor-mode` 1 (drawn in), `RemoteDesktop.Session.Start`. The stream's
  `PipeWireStreamAdded` signal gives the node. Stream `Parameters` give the
  monitor's position and size.
- `gst-launch-1.0 pipewiresrc path=<node> ! videoconvert !
  video/x-raw,format=NV12 ! fdsink fd=1` delivered 1280×720 NV12 frames
  (BGRx from Mutter, converted by GStreamer).
- **Mutter sends a frame only when the screen changes.** With
  `keepalive-time=33` on `pipewiresrc` and `videorate !
  video/x-raw,framerate=30/1`, a still screen gave a steady 30 fps (166
  frames in 5.5 s).
- `NotifyPointerMotionAbsolute(stream, x, y)` moved the pointer: it is
  drawn at the new place in the captured frames. `NotifyPointerButton`,
  `NotifyPointerAxisDiscrete`, `NotifyKeyboardKeycode` (evdev codes) and
  `NotifyKeyboardKeysym` all returned without error.
- **`NotifyKeyboardKeysym` drops characters that are not on the keyboard
  layout.** It returns success, and Mutter logs "No keycode found for keyval
  e9" for é and 中. Mutter cannot remap a spare keycode the way the X11
  injector does (`setRow`).
- The portal on headless sway with `xdg-desktop-portal-wlr` failed:
  "unable to receive a valid format from wlr_screencopy". There is no
  `/dev/dri` in the container, and sway's pixman renderer offers no format
  the portal accepts. Mutter's surfaceless renderer worked without a GPU.
- ffmpeg 6.1 (Ubuntu 24.04) has no PipeWire input, so ffmpeg cannot read
  the stream itself. `pipewiresrc` is in `gstreamer1.0-pipewire` (Debian,
  Ubuntu), `pipewire-gstreamer` (Fedora) and `gst-plugin-pipewire` (Arch).
  GNOME's screen recorder uses it, so GNOME desktops normally have it
  installed.

## Design

### Two backends, one shape

`internal/wayland` (new, Linux only) wraps the D-Bus side:

```go
type Session interface {
	// Streams are the captured monitors: PipeWire node, position and size
	// in the desktop's coordinates.
	Streams() []Stream
	// PipeWire returns the connection to read the streams from: nil for
	// the user's default PipeWire (Mutter), or the portal's
	// OpenPipeWireRemote descriptor.
	PipeWire() (*os.File, error)
	Pointer(stream int, x, y float64) error
	Button(evdevButton int32, down bool) error
	Scroll(dx, dy int32) error
	Key(evdevCode uint32, down bool) error
	Keysym(sym uint32, down bool) error
	// Done is closed when the compositor ends the session (the user
	// stopped sharing, or logged out); Err says why.
	Done() <-chan struct{}
	Err() error
	Close() error
}
```

- **Mutter** (phase 1): it lists monitors with
  `org.gnome.Mutter.DisplayConfig.GetCurrentState`, then records one monitor
  with `RecordMonitor(connector)`. It records "all displays" (display 0) with
  `RecordArea` over their bounding box.
- **Portal** (`internal/wayland/portal_linux.go`): CreateSession,
  SelectDevices (keyboard and pointer, `persist_mode` 2, the stored
  `restore_token`), SelectSources (one monitor, `cursor_mode` 2 where
  offered), Start, then OpenPipeWireRemote. Each step that answers through
  a Request subscribes to its `Response` signal first, at the path the
  handle token gives. The portal refuses `persist_mode` in SelectSources of
  a remote desktop session, so the token goes with the devices there, and
  with the sources on a portal that has ScreenCast only. A response other
  than 0 (the dialog cancelled) fails the start with that reason.
  - The new `restore_token` (tokens are single use) replaces the old one
    in `wayland-portal-token` in the host's config directory (mode 0600)
    after each start. It is never logged. The first start needs someone at
    the desktop to answer the dialog; discovery waits up to two minutes
    and the session's error says so. `remohop doctor` says whether a token
    is stored, without starting a session.
  - The portal cannot list monitors before a session exists, and each new
    session may show the dialog. So the host keeps one portal session:
    discovery (a probe, a session start) starts it, the capture hub's runs
    read its stream, and it is closed a minute after the last run. A run
    the hub restarts takes the same session. Each run opens its own
    PipeWire connection (OpenPipeWireRemote again), since a connection
    serves one client; GStreamer gets it as descriptor 3
    (`pipewiresrc fd=3 path=<node>`).
  - Version 1 records the one monitor the user picks in the dialog. The
    all-monitors view is reported as unsupported.
  - The wlroots and Hyprland portals have ScreenCast only. There sessions
    are view only, with "this compositor's portal offers no remote input".
  - Typed text the layout lacks is pasted through the portal's Clipboard
    interface where the portal offers it; elsewhere that fails with the
    reason. The clipboard code is shared with Mutter's, which has the same
    calls.

The session bus is `$DBUS_SESSION_BUS_ADDRESS`, else
`unix:path=/run/user/<uid>/bus`. A host started from ssh or a system unit
often lacks the variable, as it lacks `$DISPLAY` (`x11disp.Find`).

### Picture: a second producer for the capture hub

The capture hub (`capture_hub.go`) runs one capture and gives each session a
pipe of NV12 frames. Its producer today is an ffmpeg with the platform's
input arguments. On Wayland the producer is the GStreamer pipeline above,
which writes the same raw NV12 to stdout:

```
gst-launch-1.0 -q pipewiresrc [fd=3] path=<node> keepalive-time=<ms>
  always-copy=true ! videoconvert !
  video/x-raw,format=NV12,colorimetry=<hubColor's> ! fdsink fd=1
```

- `captureHub.start` takes the producer's command line instead of building
  an ffmpeg one. The hub's sessions, rate division, slow readers and
  Matroska timestamps stay as they are. Item 2 (ScreenCaptureKit, #237)
  changes the same spot, so the two share one small refactor: a producer is
  "something that writes NV12 frames of a known size at a known rate".
- **Pacing.** Mutter, like ScreenCaptureKit, sends a frame only when the
  screen changes. The hub repeats the last frame at each session's period,
  which #237 needs too; the shared refactor PR adds it. So the pacing is in
  one place, and frames keep the hub's read-time stamps. The pipeline has no
  `videorate`. `keepalive-time` (a few periods) stays as a safety net, so a
  still screen never looks like a stalled capture. The prototype showed
  that `keepalive-time` with `videorate` alone also gives a steady 30 fps.
- The colorimetry is fixed to the hub's (`hubColor`, limited range), so the
  sessions label the frames as on macOS.
- The pointer is drawn in (`cursor-mode` 1). `captureSpec.noCursor` stays
  nil, which the viewer already handles: the client does not draw its own
  pointer. Pointer shape messages for a client-drawn pointer (cursor-mode
  2, metadata) need the PipeWire metadata, which `gst-launch` drops. That
  comes later, if at all.
- When `gst-launch-1.0` or `pipewiresrc` is missing, the session fails with
  the package to install for the distribution (`/etc/os-release`), as
  `audio_linux.go` names pipewire-pulse.
- `Done` ends the hub's run with "the screen sharing was stopped on the
  host", so the session shows why.
- **Monitor changes.** When the user changes the scale, the resolution or
  the layout during a session, `DisplayConfig` sends `MonitorsChanged`. The
  host then ends the Mutter session and starts a new one with the new size,
  as `screenChanged` restarts the capture on macOS.

### Input

A Wayland `hostInjector` behind the existing `injector` interface
(`capture.go`), and the same backend for `internal/svc/input`:

- **Pointer:** `Pointer(stream, x, y)` in the stream's coordinates. The
  stream is the captured monitor, so the normalized coordinates map onto
  its size, as for X11.
- **Buttons:** evdev codes `BTN_LEFT`, `BTN_RIGHT`, `BTN_MIDDLE`,
  `BTN_SIDE` and `BTN_EXTRA` (`domButtonToX`'s back and forward).
- **Wheel:** `NotifyPointerAxisDiscrete` per notch, and `NotifyPointerAxis`
  with the finish flag for smooth scrolling.
- **Keys:** the viewer's evdev code (`KeyEvdev`) goes to
  `NotifyKeyboardKeycode`, so the host's layout applies as on X11. A keysym
  without a code goes to `NotifyKeyboardKeysym` when the layout has it.
- **Typed text** (`typeText`, the text box and Unicode characters): Mutter
  drops keysyms the layout lacks. Text the layout can type is typed by
  keysym. Anything else is pasted: the session's clipboard
  (`RemoteDesktop.Session.EnableClipboard`, `SetSelection`,
  `SelectionWrite`; the portal has the same in
  `org.freedesktop.portal.Clipboard`) is set to the text, then Ctrl+V is
  sent.
  - The old clipboard is put back only after the target has read the pasted
    text (the `SelectionTransfer` for it was served), or after a timeout of
    a second. Putting it back right after Ctrl+V would race the paste.
  - Terminals paste with Ctrl+Shift+V, not Ctrl+V. The text box's hint on a
    Wayland host says that characters outside the keyboard layout are
    pasted, and may not arrive in a terminal.
  - A clipboard manager keeps what was pasted. Text the layout can type
    never goes through the clipboard, so a password made of the layout's
    characters is typed key by key, as on X11.
  This is the one behaviour that differs from X11.
- `ReleaseAll` and `close` release held keys and buttons, then end the
  session.

The same Mutter clipboard calls can later give the clip service a Wayland
backend without `wl-clipboard`. That is outside this design.

### Sound

Sound does not depend on the display server. `audio_linux.go` records the
PulseAudio or pipewire-pulse monitor of the default output, which works the
same on a Wayland session. It is unchanged.

### Out of scope

- The login screen (GDM): no user session runs there.
- Unattended hosts before anyone logs in, and hosts run as a system
  service: Mutter's API and the portal are on the logged-in user's session
  bus. A host started in the user's session (autostart, or a systemd user
  unit) works, including on the lock screen if risk 3 holds.

### Choosing the backend

`REMOHOP_WAYLAND` = `off` | `mutter` | `portal` | `auto`.

- **Phase 1, default `off`:** today's X11/XWayland behaviour. The warning
  names the flag. `mutter`, `portal` and `auto` are opt-in.
- `auto`: on a Wayland session (`XDG_SESSION_TYPE`, `WAYLAND_DISPLAY`, or
  a `wayland-*` socket in the runtime directory), use Mutter when its
  ScreenCast name is on the bus, else the portal when it can record a
  monitor. X11 is used when neither is available.
- **Phase 2, default `auto`:** once the checks below pass on real
  desktops.
- What works where: GNOME, capture and input through Mutter; KDE Plasma,
  capture and input through the portal; sway, Hyprland and other wlroots
  desktops, capture only (view only).
- `remohop doctor` says which backend runs and whether a portal token is
  stored. The session's Stats do not say it yet.

## Risks and what to check first

1. **Mutter's API on a real GNOME.** The prototype ran bare mutter 46. On
   GNOME Shell the same API lives in gnome-shell. Check on Ubuntu 24.04
   (GNOME 46) and Fedora 43 (GNOME 49) that a normal user process may call
   it, and that GNOME's indicator shows and can stop the session. If a
   GNOME version restricts it, that version uses the portal.
2. **Scaling.** With 200 % or fractional scaling, check what size the
   stream has and which coordinates `NotifyPointerMotionAbsolute` takes
   (stream pixels or logical pixels). Also change the scale and the layout
   while a session runs, and check that the restart on `MonitorsChanged`
   gives the new size.
3. **Lock screen.** Whether the stream shows the lock screen and input can
   unlock it (gnome-remote-desktop users do this).
4. **CPU.** BGRx to NV12 in `videoconvert` at 1080p60 and 4K30, against
   x11grab on the same machine (`remohop desktop --bench`). If it costs too
   much, ask the stream for NV12 or DMA-BUF later.
5. **Packages.** Which desktops lack `pipewiresrc` by default (KDE, minimal
   installs).

## Tests

- `internal/wayland`: tests that start `mutter --headless --wayland
  --no-x11 --virtual-monitor 1280x720` with PipeWire and WirePlumber under
  `dbus-run-session`. They are skipped when mutter is not installed. They
  check stream discovery, 30 frames at the asked rate on a still screen,
  pointer motion visible in the frames (the pointer is drawn in), and
  session end when Mutter stops.
- Input: a bare `mutter --headless` (without GNOME Shell) emits the
  input a remote desktop session sends but does not hand it on to the
  windows of programs (Mutter 46.2, checked with a GTK window and
  WAYLAND_DEBUG). So the tests check what Mutter emitted, from its
  `MUTTER_DEBUG=input,input-events` output, and the clipboard with a second
  session that reads what the first one offers, which is what a program's
  paste does. Input reaching programs is checked by hand on a real GNOME
  (risk 1).
- The portal backend against a fake portal exported with godbus on a
  private bus (`waylandtest.FakePortal`): the request/response handshake
  (with the Response sent before the call's reply), `restore_token`
  storage and its return, the dialog-cancelled error, a portal without
  RemoteDesktop (view only), the input calls and their arguments, and the
  clipboard. Where PipeWire, WirePlumber and GStreamer's PipeWire plugin
  are installed, a `videotestsrc ! pipewiresink` node is read through the
  fake's PipeWire connection as the host reads a real portal's.
- The desktop e2e tests (`desktop_linux_test.go`) get a Wayland variant on
  the same headless Mutter.
- CI: a Linux job installs `mutter pipewire wireplumber
  gstreamer1.0-pipewire` on ubuntu-24.04 and runs those tests. The
  prototype shows this works without a GPU.
- By hand, before phase 2: GNOME on Ubuntu 24.04 and Fedora 43, KDE Plasma
  6 (portal), sway (portal, wlr).

## Dependencies

`github.com/godbus/dbus/v5` (BSD-2-Clause, pure Go, the usual D-Bus library
in Go, v5.1.0 in the prototype). It is used only on Linux. No cgo:
GStreamer runs as a separate process, as ffmpeg does.

## Steps

1. `internal/wayland`: the Mutter backend and its headless tests, plus the
   godbus dependency.
2. The hub producer refactor, shared with item 2, and the Wayland capture
   behind `REMOHOP_WAYLAND=mutter`.
3. The Wayland injector for the desktop and input services, with typing
   through the clipboard.
4. The CI job.
5. Risks 1 to 5 on real desktops; numbers back into this document.
6. The portal backend, behind `REMOHOP_WAYLAND=portal` and `auto`
   (done). By hand: KDE Plasma 6 (capture and input), sway (capture),
   whether the restore token skips the dialog on each.
7. Phase 2 (`auto` as default).

No tag and no release until items 2 to 4 are merged and tested (the owner's
decision for v1.0.11).
