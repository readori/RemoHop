# Privacy mode

While someone controls a host, the controller can switch on privacy mode:
the host's physical screen shows a black cover that says the computer is
being controlled remotely, while the controller keeps seeing the real
desktop in the stream. Where the system allows it, the host's local mouse
and keyboard are ignored while the cover is up. It is the feature users ask
for most often when they compare RemoHop with other remote-desktop tools
(for example when an administrator works on a machine in a shared office).

- [Rules](#rules)
- [Wire protocol](#wire-protocol)
- [Host](#host)
- [Platforms](#platforms)
- [Console](#console)
- [What is not covered](#what-is-not-covered)

## Rules

1. **Fail safe.** A host is never left black or locked. The cover comes down
   when the controller switches it off, when the session ends for any
   reason (disconnect, host error), within 6 seconds of the host last
   hearing from the controller (a controller killed or cut off without a
   word, see [the watchdog](#watchdog)), when the host's screen locks or
   shows a secure screen (see [Lock and secure screens](#lock-and-secure-screens)),
   when the host's owner switches input off for the session, and when the
   process that put it up exits
   or crashes (the cover window and the input hooks belong to
   that process, so the system removes them with it).
2. **Only a session that may control.** Privacy mode is a host control like
   typing and locking: a view-only session, or one whose input the host's
   owner switched off, cannot switch it on. Switching it off is always
   accepted.
3. **Never pretend.** A host that cannot hide the cover from its own capture
   does not offer privacy mode: a cover that also blackens the stream would
   be worse than none. A host that cannot do it says why, like every other
   control (`Hello.Unsupported`).
4. **The person at the computer is told.** The cover is not a plain black
   screen: it says, in the system's language (English or Chinese), that the
   computer is being controlled remotely and that local input is paused.

## Wire protocol

A new host control, `privacy`, with `on` true or false, answered with a
Reply like the other host controls. The Hello gains three fields:

- `privacy` (bool): this host takes the `privacy` control for this session.
  It is the capability: older hosts never set it, so an older host never
  gets the control, and an older console never sees the switch. It is false
  whenever `unsupported.privacy` is set.
- `privacy_on` (bool): the cover is up for this session. A Hello is sent at
  each encoder restart, so a console that reconnects or restarts its decoder
  shows the right state; when the host drops privacy mode on its own (the
  owner switched input off), the Hello that announces the loss of input
  also says `privacy_on: false`.
- `privacy_ended` (string): in the first Hello after the host ended this
  session's privacy mode on its own, why: `locked` (the session locked,
  logged off or lost the console), `secure` (a secure screen: the lock or
  sign-in screen, Ctrl+Alt+Del, a UAC prompt), `quiet` (the watchdog) or,
  on macOS, `cover` (the cover's process ended without being asked, or
  took itself down because the host stopped looking after it).
  The console says so; an unknown value gets a general message.
  The host sends it at once in a stats frame (`HostStats.privacy_ended`,
  not dropped under congestion), not with the next Hello: a Hello waits for
  the next key frame, and on Windows the capture restarts when the desktop
  switches to the lock or secure screen, which held the message up by
  seconds in one hardware run (logged at +1.2 s, shown at +7 s). The
  encoder is not restarted for it. Whichever of the two goes first carries
  the reason; later Hellos just say `privacy_on: false`.

The existing `block_input` and `blackout` controls stay unimplemented:
privacy mode is the one switch for both, because a cover without blocked
input invites the person at the computer to click blindly, and blocked
input without a cover leaves them watching someone else work.

## Host

Privacy mode is host-wide, the sessions are not: two controllers can be
connected at once. A small hub (`privacy.go`) holds the set of sessions
that asked for the cover; the cover goes up with the first and comes down
with the last. Each host session releases its hold when it ends (in the
deferred teardown of `run`, which every way out of a session passes) and
when the owner takes its input away (`setHostInput`). The hub logs when the
cover goes up and comes down, with no session details beyond that.

### Watchdog

A controller that dies without a word (killed, a pulled cable) leaves its
session open until the transport gives up, which can take more than a
minute; a hardware test of the first version left a Windows host covered
and locked for over 70 seconds that way. So each session that holds the
cover runs a watchdog: when nothing at all has arrived from its client for
6 seconds (`privacyQuiet`), it lets go of the cover at once, logs why, and
has run send a new Hello (with `privacy_on` false). The session itself may
live on; privacy mode must then be switched on again.

No new keepalive is needed: every client built on `desktop.Session` pings
the host every 2 seconds for the whole session (clock-offset estimation),
besides its frame acknowledgements and input, whether the user does
anything or not; and only such clients know the `privacy` control. A host
control that `readControl` runs inline (typing a long text, locking) keeps
it from reading for a while; that is not counted as silence.

### Lock and secure screens

A hardware test found that with privacy mode on, locking the screen from
the session (Win+L, `LockWorkStation`) showed the lock screen above the
cover, while the keyboard hook went on dropping local keys: the owner could
not type their password until the viewer switched privacy off. So when the
host's session locks, privacy mode ends, for every session that holds it:

- the platform reports it (`ended`, below) from the cover's own thread,
  after it has already removed the input hooks and hidden the cover, so
  local input is back at once, before anything else is taken down;
- the hub lets every holder go, takes the cover down, logs
  `desktop: privacy mode ended: the host's session was locked`, and each
  session tells its client at once (`privacy_ended`, above);
- nothing switches it back on after unlocking; the viewer can.

The same goes for any secure screen: Ctrl+Alt+Del and UAC prompts switch
the input desktop away from the user's (Default) to Winlogon, where local
input must never be blocked. Switching privacy mode on while the host is
locked or on a secure screen is refused with that reason (`privacyBlocked`,
asked for every "on", also by a session joining a cover that is up). The
second hardware test found that this needs the lock state itself, not just
the desktop: on Windows 10 and 11 the lock screen (LockApp) can stay on the
Default desktop, and the lock event had fired before privacy mode was
switched on, so neither saw the lock. An `ended` from a cover that
is already gone (the hub counts covers) is ignored.

The platform part is one function that puts the cover up and returns the
function that takes it down, given the `ended` function to call when the
platform ends privacy mode on its own; it is a variable, so tests replace
it with a fake and check the hub and the host session without a real
display.

## Platforms

**Windows 10 2004 (build 19041) and later**, in the user's session:

- One borderless window covers the virtual screen (every monitor). It is
  topmost, layered and `WS_EX_TRANSPARENT` (clicks go through it to the
  windows below, so the controller's injected clicks land where they
  should), `WS_EX_NOACTIVATE` and a tool window (it never takes the focus or
  shows in the taskbar). It re-asserts topmost every second and refits on
  `WM_DISPLAYCHANGE`.
- `SetWindowDisplayAffinity(WDA_EXCLUDEFROMCAPTURE)` keeps the window out of
  every capture: Desktop Duplication (ddagrab) and GDI (gdigrab) alike.
  If the call fails the cover is taken down again and the control fails:
  older builds only have `WDA_MONITOR`, which shows the window as black in
  captures, so they report privacy mode unsupported.
- Low-level keyboard and mouse hooks drop local key presses, mouse moves,
  button presses and wheel turns, and pass injected input
  (`LLKHF_INJECTED`, `LLMHF_INJECTED`): RemoHop injects with `SendInput`.
  Key and button releases always pass, so a key held at the moment the
  cover goes up is not left stuck. Ctrl+Alt+Del cannot be blocked by any
  hook and stays available to the person at the computer.
- The session's lock, log-off and console disconnects arrive as
  `WM_WTSSESSION_CHANGE` (`WTSRegisterSessionNotification` on the cover
  window) and end privacy mode (`locked`). A timer every 250 ms is the
  second line, and the same check refuses switching on: the session's lock
  state (`WTSQuerySessionInformation` with `WTSSessionInfoEx`,
  `WTS_SESSIONSTATE_LOCK`; the meaning of the flag is swapped on Windows 7,
  which privacy mode does not support; `SessionFlags` is at offset 16,
  because the level-1 union holds LARGE_INTEGERs and so is 8-byte aligned
  after the 4-byte Level, as measured on Windows 11) ends it as `locked`, and an input
  desktop other than Default (the sign-in screen, Ctrl+Alt+Del, UAC) as
  `secure`. Whichever comes first ends it.

The cover is not built on the desktop app's "connected" banner
(`internal/desktop/assets/overlay.html`, a web view window the app opens
through `internal/nativeui`): that window exists only when the desktop app
hosts the session, not for `remohop` started from a terminal or by an agent,
and the cover needs window styles and calls (click-through, never
activated, excluded from capture) that are simplest to get right on a
window the code creates itself. The cover is a plain Win32 window owned
by the host's desktop service code, so every way of running a Windows host
gets it. While the cover is up it sits above the banner (it re-asserts
topmost); its own text says what the banner would.

The Windows service with unattended access runs in session 0 and injects
through a helper in the console session; the cover would have to live in
that helper. That is not built yet, so the service reports privacy mode
unsupported with that reason. Doing it means a helper connection that holds
the cover while it is open (the helper ends with the service, which keeps
the fail-safe rule).

**macOS 12.3 and later**, with the ScreenCaptureKit picture:

- The cover is a process of its own: the host's executable started again
  with `REMOHOP_PRIVACY_COVER=1`, which package initialisation catches on
  the main thread (`privacycover_darwin.go`). A window needs AppKit on the
  main thread with its run loop running, which `remohop host` started from
  a terminal does not have; a process of its own has it whatever runs the
  host, and gives the fail-safe rule for free: its windows and its event
  tap go with it, and it exits as soon as its standard input closes (the
  host stopped it or is gone) or its parent changes. It is a background-only
  application (`NSApplicationActivationPolicyProhibited`): no Dock icon, no
  menu bar, and it never becomes the active application, so the keyboard
  stays with the application the viewer works in.
- A host that hangs without exiting must not leave the cover up: with
  nothing local getting past the tap, only the power button would be
  left. While a privacy watchdog keeps running its loop the host writes
  `alive` to the cover every second; a cover that hears nothing for 6 s
  takes itself down (`ended cover`).
- One borderless black window per display (`NSScreen`), at the shielding
  level (`CGShieldingWindowLevel`, above the menu bar, the Dock and
  full-screen windows), on every Space, ignoring the mouse (injected clicks
  land on the windows below). Every second it is ordered to the front
  again, and made again when the displays change.
- The host's ScreenCaptureKit streams leave the cover's process out
  (`SCContentFilter initWithDisplay:excludingApplications:exceptingWindows:`),
  the running ones through `updateContentFilter:completionHandler:` and
  every stream started while the cover is up from the start
  (`sckSetExcluded`). The cover starts transparent and says `ready`; the
  host changes every capture, and only then tells it to `show`. If any
  capture cannot be changed, the cover is taken down and the control fails.
  When the cover comes down the process exits first, then the captures
  stop leaving it out.
- An event tap at `kCGHIDEventTap` drops local key presses, mouse moves,
  button presses and wheel turns, and passes what the host injects (the
  event's source process, `kCGEventSourceUnixProcessID`, is the host);
  key and button releases and modifier changes always pass. macOS moves
  the pointer before any tap sees a move, so dropping a local move does
  not stop it: the cover puts the pointer back
  (`CGWarpMouseCursorPosition`) where the host last had it. A tap that
  macOS switches off for being slow is switched on again. Making the tap
  needs the Accessibility permission, which injecting input needs anyway;
  without it the control fails.
- The session's lock state (`CGSessionCopyCurrentDictionary`:
  `CGSSessionScreenIsLocked`, and `kCGSSessionOnConsoleKey` false after
  fast user switching) refuses switching on, and the cover checks it every
  250 ms: it stops the tap, hides its windows, says `ended locked` and
  exits (`locked`). A cover process that ends without being asked (it
  crashed, someone killed it, or the host stopped looking after it) ends
  privacy mode with the code `cover`. A stream started after a cover
  crashed, before the host let go of it, leaves nothing out: the process
  has no windows any more.
- The AVFoundation capture (the default where ffmpeg is installed) cannot
  leave anything out, so a host that captures with it does not offer
  privacy mode, and says to set `REMOHOP_MAC_CAPTURE=sck`.

**Linux**: unsupported. On X11 whatever covers the screen is also what is
captured, and grabbing the keyboard and pointer also swallows the injected
input (the reasons `blackout` and `block_input` already give).

## Console

The console's toolbar has a Privacy button, shown only when the Hello sets
`privacy`. It is a toggle (`aria-pressed`), follows `privacy_on` from each
Hello, and shows the host's error when the control fails. Leaving the
desktop tab or closing the page needs no message: the session ends and the
host takes the cover down.

## What is not covered

- Ctrl+Alt+Del and Win+L reach Windows below any low-level hook, so the
  person at the computer can always lock it or reach the security screen.
  That is intended: privacy mode must never take the computer away from
  the person in front of it.
- The Windows secure desktop (UAC prompts, the lock screen, Ctrl+Alt+Del)
  ends privacy mode (above), so a UAC prompt the controller causes turns it
  off too; it has to be switched on again afterwards. A window that is
  itself topmost (Task Manager with
  "Always on top", say) can also come above the cover for a moment, until
  the cover re-asserts its place within a second; one that keeps pushing
  itself to the top can stay visible.
- Other software that injects input (an on-screen keyboard, accessibility
  tools) passes the hooks like RemoHop's own input does.
- On macOS the power button is not held back, and a system prompt such as
  an administrator password dialog may open under the cover, where only the
  viewer sees it.
- Privacy mode hides the screen from someone looking at it; it is not a
  security boundary against the person at the computer, who can still
  unplug the network or switch the computer off.
