# Restart the remote computer and reconnect

A controller who may control a host can restart that computer from the web
console ("Restart this computer…" among the desktop tab's host controls)
and from the CLI
(`remohop restart TARGET [--wait]`). The session comes back by itself once
the host is up again, logged in with what was used before.

- [Rules](#rules)
- [Wire protocol](#wire-protocol)
- [Host](#host)
- [Platforms](#platforms)
- [Gateway](#gateway)
- [Console and CLI](#console-and-cli)
- [What is not covered](#what-is-not-covered)

## Rules

1. **Only a session that may control.** Restarting is a host control like
   typing: the request is a service in the `input` permission feature
   (`perm.Input`). A host whose owner switched input off, a session the
   owner admitted view-only, and a grant without input all refuse it; the
   client reports `no_control`.
2. **No second question.** The host's owner already allowed control, so
   the owner is not asked again. The host writes an audit entry
   (`restart`, with who asked) and, where the desktop app runs, shows a
   notice from its tray for the few seconds before the restart.
3. **Answer first.** The host answers, then restarts about 5 seconds
   later, so the controller learns the request was accepted before the
   connection drops. The pending restart belongs to the running host: it is
   dropped if the host stops in those seconds.
4. **The same credential, the same host.** The session comes back by
   logging in through the normal dial path with what was used before (the
   saved pairing or key, or the password typed for this session, held in
   the gateway's memory only). A host that comes back with a different host
   key is the usual `host_key_changed` failure, never accepted.
5. **Say whether it comes back.** A host that is only the desktop app (or
   `remohop host`) under a user account is reachable again only once
   someone logs in and the app starts (autostart). The console says so
   before the user confirms, from the host's own answer.

## Wire protocol

A new host service, `restart`, in feature `input`. The client sends
`{"op": "query"}` or `{"op": "restart"}` in the stream header; the host
answers with one JSON message:

```json
{"ok": true, "supported": true, "unattended": false, "delay_ms": 5000}
```

- `supported`: this host can restart its computer as it runs now. When it
  is false, `code` says why (below) and `error` gives the host's words.
- `unattended`: the host runs as a service that starts again with the
  computer (the Windows service, a macOS LaunchDaemon, a Linux system
  service, a Linux user service with lingering on). False: the desktop app
  or a host under a user's login, which comes back only after a login.
- `ok` (restart only): the restart is scheduled; `delay_ms` is when.

Error codes, which the console translates (it never shows the host's raw
English on a Chinese page):

| code | meaning |
| --- | --- |
| `no_control` | this session may not control the host (input off, view only, a grant without input) |
| `not_permitted` | the host's account may not restart the computer; `error` has the system's hint (on Linux the polkit rule) |
| `unsupported` | this system, or an older host that does not know the service |
| `busy` | a restart is already scheduled |
| `failed` | anything else; `error` says what |

A refusal by the permission check arrives as a refused stream
(`peer.RemoteError`), not as a reply; the client turns it into
`no_control`, and a refusal with "unknown service" (an older host) into
`unsupported`.

## Host

`internal/hostd/restart.go` serves the request. The work is behind an
interface so that no test can ever restart a machine:

```go
type Restarter interface {
	Check() error     // nil, or a *RestartError (not_permitted, unsupported)
	Unattended() bool // the host comes back with the computer
	Restart() error   // restart the computer now
}
```

The Restarter, the delay and a notice callback (`Config.Restarter`,
`Config.RestartDelay`, `Config.OnRestart`) are set on the `Host` when it is
built; nil and zero mean the system's restarter and 5 seconds. Nothing is a
package-level variable, so tests inject a fake per Host and run in
parallel without racing.

On a restart request the host checks the permission (above), asks
`Check`, writes the audit entry, answers, and only then schedules the
restart on a goroutine tied to the context `Run` was given: the host
stopping cancels it, and `Run` waits for it before returning, so it never
outlives the host (nor a test). A second request while one is pending is
`busy`. A failure of `Restart` itself happens after the answer; it is
logged and audited (`restart-failed`), and the controller sees the session
come back without a restart.

`OnRestart` is how the desktop app learns of it: the app passes it to its
host and shows the notice through the window shell's existing tray
notification (`Hooks.Restart`), worded in the app's language. Nothing in
`internal/desktop/assets` changes.

## Platforms

Which process restarts the computer, and how:

- **Windows**, the unattended-access service (`remohop service run
  --unattended`, LocalSystem): the service process itself enables
  `SE_SHUTDOWN_NAME` on its token and calls `InitiateSystemShutdownExW`
  (reboot, apps not forced closed, reason
  `SHTDN_REASON_FLAG_PLANNED | SHTDN_REASON_MAJOR_APPLICATION |
  SHTDN_REASON_MINOR_MAINTENANCE`, "planned, application maintenance"). The
  session helper in the console session is not involved.
- **Windows**, a host under a user (the desktop app, `remohop host`): the
  host process makes the same call. An interactive user holds
  `SeShutdownPrivilege` on a workstation; where the token does not
  (some servers, restricted accounts) `Check` answers `not_permitted`.
  No console program is started, so no window can flash.
- **macOS**, as a user (the app, or a LaunchAgent): the host process runs
  `osascript -e 'tell application "System Events" to restart'`. The first
  time, macOS may ask the user to allow RemoHop to control System Events;
  an app that refuses to quit (unsaved work) cancels the restart. Both
  happen after the answer, so they are logged and the session comes back
  without a restart.
- **macOS**, as root (the LaunchDaemon, `service install --system`): the
  host process runs `/sbin/shutdown -r now`.
- **Linux**, as a user: `Check` asks logind (`busctl call
  org.freedesktop.login1 ... CanReboot`); anything but `yes` is
  `not_permitted` with the hint that the polkit rule
  `org.freedesktop.login1.reboot` must allow this user (the default rules
  allow the active local user, not an SSH or background session). The
  restart is `systemctl reboot --no-ask-password`.
- **Linux**, as root (the system service): `systemctl reboot`.

"Unattended" is: on Windows, running as a Windows service; on macOS and
Linux, running as root, or (Linux) a systemd user service whose user has
lingering on (`/var/lib/systemd/linger/USER`).

## Gateway

`POST /api/v1/restart {c}` asks the host (`hostd.Restart`). On success the
session's state becomes `restarting` and the gateway closes the old
connection itself (the host is about to go; waiting for QUIC's idle timeout
would only delay the first attempt). `GET /api/v1/restart?c=` returns the
host's `query` answer for the dialog.

The reconnection reuses `keep.go`'s loop with a longer schedule while
restarting: the first attempt 20 seconds after the request, then every 10
to 15 seconds (at random in that range), until 10 minutes have passed;
then the state is `failed` with code `restart_timeout`. Permanent failures
(`host_key_changed`, a refused credential) end it at once, as for any
reconnection. While the host asks its owner to approve the new login the
state is `waiting_approval`, as before. "Back" is a successful login
through the normal dial path; the gateway also compares the new
connection's host key with the old one and treats a difference as
`host_key_changed`.

Outside persistent mode (the desktop app's and `remohop web`'s gateway)
sessions do not reconnect, and the typed password used to be dropped right
after the dial. For restart, every session keeps a way to log in again
(`pooled.relogin`, the same Redialer persistent mode builds), used only
after that session asked for a restart: the loop runs for it alone and the
session then goes back to ending with its connection. A restarting session
is not closed for being idle.

The password typed for the session, when one is needed (a pairing logs in
without it), is held in that Redialer's `keptLogin`:

- in the gateway's memory only: it is never written to disk, logged, put
  in a URL or sent to the page;
- for the session's life only: it is cleared when the session ends (the
  user's Disconnect, the gateway closing it, its connection ending outside
  persistent mode) and when the wait after a restart gives up
  (`restart_timeout`, `host_key_changed`, a refused login). A cleared
  login refuses to dial.

`TestKeptPasswordForgotten` (internal/web) checks both clearings, in
persistent mode and not, and that the connection list never carries the
password.

## Console and CLI

The console has no menu of its own; its host controls are the desktop
tab's toolbar (Ctrl+Alt+Del, Privacy), and "Restart this computer…" joins
them there. It is shown when the session may control (the host's Hello
grants input and the page is not view only). It first asks `GET restart`,
then opens a confirmation dialog. When the host is not unattended the dialog warns:
"This computer will be reachable again only after someone logs in and
RemoHop starts. Without unattended access it will not come back by
itself." Confirming sends the request; the desktop view and the banner
then show "Restarting… waiting for the computer to come back (m:ss)",
counting up from the session's `restart_elapsed`, until the session's
state is `connected` again (the desktop restarts as it does after any
reconnection) or `failed` (the reason, translated). Refusals are shown in
the page's words for their code (`err.restart_*`), so a Chinese page never
shows the host's English.

`remohop restart TARGET [--wait]` (also `remohop TARGET restart`) asks the
host and prints its answer, warning when the host will not come back by
itself. With `--wait` it then waits as the gateway does (20 s, then every
10 to 15 s, at most 10 minutes) and reports when the host answers again,
with the same host key.

## What is not covered

- Shut down (without restart), log off and Windows' "restart into safe
  mode" are not offered.
- A restart that the system cancels after the answer (an app on macOS that
  refuses to quit, a Linux inhibitor) is not reported to the controller as
  such: the session comes back after its first attempt, and the host's log
  and audit say why.
- Wake-on-LAN after a shutdown is a separate feature (`remohop wake`).
- Real hardware must confirm the per-OS calls: the Windows service and a
  Windows user host, macOS as user (the System Events prompt) and as
  LaunchDaemon, Linux as the active local user and as root.
