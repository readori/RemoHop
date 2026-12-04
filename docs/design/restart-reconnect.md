# Restart the remote computer and reconnect

A controller who may control a host can restart that computer from the web
console ("Restart this computer…" among the desktop tab's host controls)
and from the CLI (`remohop restart TARGET [--wait] [--yes]`). The session
comes back by itself once the computer has restarted, logged in with what
was used before.

- [Rules](#rules)
- [Wire protocol](#wire-protocol)
- [Host](#host)
- [Platforms](#platforms)
- [Logging in again](#logging-in-again)
- [Gateway](#gateway)
- [Console and CLI](#console-and-cli)
- [What is not covered](#what-is-not-covered)

## Rules

1. **Only a session that may control.** Restarting is a host control like
   typing: the request is a service in the `input` permission feature
   (`perm.Input`). A host whose owner switched input off, a session the
   owner admitted view-only, and a grant without input all refuse it; the
   client reports `no_control`. The help of `remohop config feature` and of
   the grant vocabulary (`input`, `desktop`) says that input includes this.
2. **No second question.** The host's owner already allowed control, so
   the owner is not asked again. The host writes audit entries (`restart`
   with who asked and whether it forces; `restart-refused`,
   `restart-failed`, `restart-canceled`) and, where the desktop app runs,
   shows a notice from its tray for the few seconds before the restart.
3. **Answer first.** The host answers, then restarts about 5 seconds
   later, so the controller learns the request was accepted before the
   connection drops. The pending restart belongs to the running host: it is
   dropped (and audited `restart-canceled`) if the host stops in those
   seconds, or if the answer could not be sent.
4. **Back means restarted.** The session is back when a login reaches the
   host on a new boot of its computer, with the same host key. A login
   that reaches the same boot is the host before its restart (still under
   way, held up, or failed), never "back".
5. **Say what will happen.** Before the user confirms, the console and the
   CLI say, from the host's own answer: whether the computer comes back by
   itself (a host that is only the desktop app or `remohop host` under a
   user account is reachable again only once someone logs in and the app
   starts), whether open applications will be closed without saving (a
   locked Windows session), and whether the computer's new password will
   be needed (see [Logging in again](#logging-in-again)).

## Wire protocol

A new host service, `restart`, in feature `input`. The client sends
`{"op": "query"}` or `{"op": "restart", "force": BOOL}` in the stream
header; the host answers with one JSON message (`hostd.RestartInfo`):

```json
{"ok": true, "supported": true, "unattended": false, "force": false,
 "relogin": false, "pairable": true, "boot": "…", "id": "…", "delay_ms": 5000}
```

- `supported`: this host can restart its computer as it runs now. When it
  is false, `code` says why (below), `error` gives the host's words and
  `hint` names what an owner can do (`polkit`, `automation`, `privilege`).
- `unattended`: the host runs as a service that starts again with the
  computer. False: it comes back only after a login.
- `force`: the restart would close open applications without saving. A
  restart request must carry `force: true` (the user saw this) or the host
  refuses with `changed`.
- `relogin`: this session's login still works after the restart (a
  pairing, a key, a fixed password); false for the temporary or one-time
  password (`auth.Result.PasswordGen != 0`), which the host replaces when
  it starts. `pairable`: the host would pair this session now.
- `boot` names the computer's current boot; `id` names this restart.
- `ok` (restart only): the restart is scheduled; `delay_ms` is when.

The ping answer (`hostd.PingInfo`, open to every session) carries `boot`
too, and `restart`: the host's last restart that did not happen
(`{id, code, error, hint}`), so that a controller that logs in again to the
same boot learns why at once instead of waiting.

`boot` is a hash of the system's boot time (Linux `btime` in /proc/stat,
macOS `kern.boottime`, Windows now less `GetTickCount64`, in 30-second
steps to absorb that jitter) with the host's key, so that clients can
compare it without learning when the computer booted. Elsewhere it names
the run of the host process.

Error codes, which the console translates (it never shows the host's raw
English on a Chinese page):

| code | meaning |
| --- | --- |
| `no_control` | this session may not control the host (input off, view only, a grant without input) |
| `not_permitted` | the host's account may not restart the computer; `hint` says what to change |
| `unsupported` | this system, or an older host that does not know the service |
| `busy` | a restart is already scheduled |
| `changed` | the computer locked or unlocked since the user confirmed; ask again |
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
	Check(ctx context.Context) (RestartPlan, error) // how it would go, or a *RestartError
	Unattended() bool                               // the host comes back with the computer
	Restart(ctx context.Context, plan RestartPlan) error
}
```

The Restarter, the delay and a notice callback (`Config.Restarter`,
`Config.RestartDelay`, `Config.OnRestart`) are set on the `Host` when it is
built; nil and zero mean the system's restarter and 5 seconds. A test
binary that sets no Restarter gets one that refuses. Nothing is a
package-level variable, so tests inject a fake per Host and run in
parallel without racing.

On a restart request the host checks the permission (above), asks
`Check`, writes the audit entry, answers, and only then schedules the
restart on a goroutine tied to a context derived from the one `Run` was
given: `Run` cancels it however it ends and waits for it, so it never
outlives the host (nor a test). A second request while one is pending is
`busy`. A failure of `Restart` itself happens after the answer; it is
logged, audited (`restart-failed`) and kept as the last restart outcome
(see the ping answer).

`Restart` gets the restart context too: a program that may wait for a
person (osascript behind a macOS permission prompt; busctl in `Check`) is
stopped when the host stops. The restart commands proper (`shutdown`,
`systemctl reboot`) run on their own.

`OnRestart` is how the desktop app learns of it: the app passes it to its
host and shows the notice through the window shell's existing tray
notification (`Hooks.Restart`), worded in the app's language. Nothing in
`internal/desktop/assets` changes.

## Platforms

Which process restarts the computer, and how:

- **Windows** (the unattended-access service as LocalSystem, or a host
  under a user: the desktop app, `remohop host`): the host process itself
  enables `SE_SHUTDOWN_NAME` on its token and calls
  `InitiateSystemShutdownExW` (reboot, no timeout, reason
  `SHTDN_REASON_FLAG_PLANNED | SHTDN_REASON_MAJOR_APPLICATION |
  SHTDN_REASON_MINOR_MAINTENANCE`, "planned, application maintenance"). The
  session helper in the console session is not involved, and no console
  program is started, so no window can flash. `Check` answers
  `not_permitted` (hint `privilege`) when the token does not hold
  `SeShutdownPrivilege`; after `AdjustTokenPrivileges`, a last error of
  `ERROR_NOT_ALL_ASSIGNED` gives the same answer.
  - **A locked session.** With `bForceAppsClosed` false, Windows refuses
    to restart a locked computer (`ERROR_MACHINE_LOCKED`, 1271), and a
    locked console is the usual case for unattended access. So `Check`
    reads the lock state (`WTSQuerySessionInformationW` with
    `WTSSessionInfoEx`; `SessionFlags` at byte 16 of `WTSINFOEXW`; the
    console session's for the service, which runs in session 0, the host's
    own otherwise) and plans a forced restart when it is locked, which
    closes open applications without saving. The controller is told and
    must agree (`force`). Unlocked, or unknown, the restart stays gentle
    (applications are asked to close; one with unsaved work can hold it
    up). At restart time the force is used only if it was agreed and the
    session is still locked; a session locked since a gentle confirmation
    gets 1271, which is reported as a failed restart with that reason. This
    logic (`lockAware`, `wtsLocked`) is free of system calls and tested on
    every system with a fake lock query.
- **macOS**, as a user (the app, or a LaunchAgent): the host process runs
  `osascript -e 'tell application "System Events" to restart'`. The first
  time, macOS may ask the user to allow RemoHop to control System Events
  (refused: `not_permitted`, hint `automation`); an app that refuses to
  quit (unsaved work) cancels the restart, which the controller sees as the
  same boot.
- **macOS**, as root (the LaunchDaemon, `service install --system`): the
  host process runs `/sbin/shutdown -r now`.
- **Linux**, as a user: `Check` asks logind (`/usr/bin/busctl call
  org.freedesktop.login1 ... CanReboot`); anything but `yes` is
  `not_permitted` with hint `polkit`: the polkit rule
  `org.freedesktop.login1.reboot` must allow this user (the default rules
  allow the active local user, not an SSH or background session). A
  missing busctl or systemctl is `unsupported`. The restart is
  `systemctl reboot --no-ask-password`.
- **Linux**, as root (the system service): `systemctl reboot`.

Programs are run by absolute path (`/usr/bin`, then `/bin`, `/usr/sbin`,
`/sbin`), never from the host's `PATH`.

"Unattended" is:

- Windows: running as a Windows service.
- macOS: root, started by launchd with a `com.remohop.*` label
  (`XPC_SERVICE_NAME`): the LaunchDaemon. `sudo remohop host` in a terminal
  is root too, but not that.
- Linux: the process's own unit, from `/proc/self/cgroup`, is a
  `.service` in `system.slice` (a system service, whatever its name), or
  one in a user manager whose user has lingering on
  (`/var/lib/systemd/linger/USER`). Desktop autostart units
  (`app-*.service`), login sessions (`session-N.scope`, where `sudo` in a
  terminal runs) and anything without cgroup v2 are not. `INVOCATION_ID`
  and being root are not used: both are true for things that do not start
  with the computer.

## Logging in again

The temporary password, and in one-time mode any generated password, does
not survive the restart: `hostd.New` makes a new one each start, and the
desktop app's host accepts only that (`TempPasswordOnly`). A session that
logged in with it would get `bad_password` after the restart. Of the two
ways out, the gateway and the CLI take the first where the host allows it:

1. **A restart pairing.** When the host answers `relogin: false,
   pairable: true`, the gateway (or `remohop restart --wait`) asks for a
   restart pairing before the restart (`{"op": "pair"}` on the restart
   service, `hostd.PairForRestart`) and logs in with it afterwards, keeping
   it in memory only, in place of the typed password (which goes).

   An ordinary pairing (`hostd.Pair`) would not do: `servePair` mints a
   lasting token (`TokenStore.MintFrom`, stored in paired.json) for any
   session without a grant, scope or `NoPairing`, with only a log line on
   the host. Using it here would quietly turn a temporary-password session
   into lasting access the owner never agreed to. A restart pairing is
   instead:
   - marked on the host (`Token.Restart`) and stored in the same file, so
     it survives the reboot;
   - bound to the client key that asked, and valid for
     `RestartPairingLife` (11 minutes: the 10-minute wait, the delay and a
     margin);
   - used once: the host deletes it when it admits the login with it
     (`TokenStore.Use`, under the store's lock, so of logins racing with
     it exactly one gets in), and expired ones are deleted when the host
     starts and on its 5-second revocation tick;
   - not a paired device: `TokenStore.List` (`remohop host paired`, the
     grant views) leaves it out;
   - given only to a session with input that logged in with the temporary
     or one-time password, on a host that pairs, without a grant or scope;
     a session that logged in with a restart pairing gets none (no chain)
     and may not pair (`servePair` refuses it);
   - audited: `restart-pairing-created` and `restart-pairing-used`;
   - safe with an older version: its parent is an ID no entry has, so an
     older host takes it for an orphan and drops it rather than accept it
     as a lasting pairing.
2. **Say so.** A host that does not pair (`NoPairing`, as the desktop app's
   host; a granted or scoped login) answers `pairable: false`. The dialog
   (and the CLI, which then asks for confirmation) says plainly that the
   computer's new password will be needed. After the restart the wait ends
   when the host answers with a refused password: state `failed` with code
   `restart_no_relogin`, "the computer is back, but it has a new password",
   not `bad_password`. A password this device saved for the host ("remember this
   computer" on a host that does not pair) was that old one: it is removed
   then, so that the host list says a password is needed.

A pairing, a key login and a fixed password log in again as they are. (The
phone apps' gateway has its own Redial, which makes an ordinary pairing at
connect time where the host allows it; that is existing behaviour and not
changed here.)

## Gateway

`GET /api/v1/restart?c=` returns the host's answer for the dialog, with
`relogin` already saying whether the gateway can pair. `POST
/api/v1/restart {c, force}` asks the host again (to know what it must do
first), gets a restart pairing if needed, then asks for the restart. The request's context
is not cancelled with the browser's (`context.WithoutCancel` with a 30 s
timeout): once the host has accepted, the session must wait for it even if
the browser went away. On success the session's state becomes `restarting`,
it remembers the boot and the restart's ID, and the gateway closes the old
connection itself (the host is about to go; waiting for QUIC's idle timeout
would only delay the first attempt).

The reconnection reuses `keep.go`'s loop with a longer schedule while
restarting: the first attempt 20 seconds after the request, then every 10
to 15 seconds (at random in that range), until 10 minutes have passed;
then the state is `failed` with code `restart_timeout`. The code is
`restart_timeout_attended` when the host said in its restart answer that it
is not unattended (it runs in a user's session, not as a service) and no
login reached it since. Such a host starts again only once someone signs in
on the computer, so the page says that, and that unattended access
(RemoHop installed as a service) brings it back by itself. A host that
answered on its old boot did not restart at all, so it keeps the generic
code. An app that comes
back to the foreground (`ReconnectNow`) does not hurry the first attempt.
Permanent failures (`host_key_changed`, a refused credential) end it at
once, as for any reconnection. While the host asks its owner to approve the
new login the state is `waiting_approval`, as before.

A successful login is then checked: the gateway compares the new
connection's host key with the old one (a difference is
`host_key_changed`), and pings the host for its boot. A new boot is back.
The same boot with a failed outcome for this restart's ID ends the wait at
once (`restart_<code>[_<hint>]`, with the host's reason); the same boot
without one closes that login and keeps waiting. Without this, a restart
that failed or was held up after the answer looked like a success, and the
real shutdown later ended the session for good.

The desktop app's gateway is persistent (`internal/desktop/app.go`), like
the phone apps'; only `remohop web` is not. Outside persistent mode
sessions do not reconnect, and the typed password used to be dropped right
after the dial. For restart, every session keeps a way to log in again
(`pooled.relogin`, the same Redialer persistent mode builds), used only
after that session asked for a restart: the loop runs for it alone and the
session then goes back to ending with its connection. A restarting session
is not closed for being idle.

The password typed for the session, or the pairing made for the restart,
is held in that Redialer's `keptLogin`:

- in the gateway's memory only: it is never written to disk, logged, put
  in a URL or sent to the page;
- for the session's life only: it is cleared when the session ends (the
  user's Disconnect, the gateway closing it, its connection ending outside
  persistent mode) and when the wait after a restart gives up
  (`restart_timeout`, `restart_timeout_attended`, `host_key_changed`, `restart_no_relogin`, a failed
  restart, a refused login). A cleared login refuses to dial.

`TestKeptPasswordForgotten` (internal/web) checks both clearings, in
persistent mode and not, and that the connection list never carries the
password.

## Console and CLI

The console has no menu of its own; its host controls are the desktop
tab's toolbar (Ctrl+Alt+Del, Privacy), and "Restart this computer…" joins
them there. It is shown when the session may control (the host's Hello
grants input and the page is not view only). It first asks `GET restart`,
then opens a confirmation dialog whose text is built from the answer: the
computer comes back by itself, or only after someone logs in and RemoHop
starts ("Without unattended access it will not come back by itself"); open
applications will close without saving (`force`); the new password will be
needed (`relogin` false). Confirming sends the request with the agreed
`force`; the desktop view and the banner then show "Restarting… waiting
for the computer to come back (m:ss)", counting up, until the session's
state is `connected` again (the desktop restarts as it does after any
reconnection) or `failed` (the reason, translated). The page remembers
when each session's restart began, so the count goes on where it was when
the user comes back to that session from another, and the banner's timer
stops when another session is on screen. Refusals are shown in the page's
words for their code (`err.restart_*`, with the hint's own text for
`not_permitted`: the polkit rule, the Automation permission, the shutdown
privilege), so a Chinese page never shows the host's English.

`remohop restart TARGET [--wait] [--yes]` (also `remohop TARGET restart`)
asks the host and says what will happen, as the dialog does. When the host
is not unattended, will force, or the new password will be needed, it asks
for confirmation on a terminal; without one it needs `--yes`. With `--wait`
it gets a restart pairing first where needed and the host allows it, then waits as the
gateway does (20 s, then every 10 to 15 s, at most 10 minutes), accepting
only a login to a new boot with the same host key, and stops at once on a
failed outcome for its restart.

## What is not covered

- Shut down (without restart), log off and Windows' "restart into safe
  mode" are not offered.
- A gentle restart that is held up (an application with unsaved work on
  Windows or macOS, a Linux inhibitor) leaves the host on the same boot:
  the controller keeps waiting and gives up after 10 minutes
  (`restart_timeout`); each login meanwhile may ask the desktop app's
  owner for approval again.
- Wake-on-LAN after a shutdown is a separate feature (`remohop wake`).
- Real hardware must confirm the per-OS calls: the Windows service
  (locked and unlocked console) and a Windows user host, macOS as user
  (the System Events prompt, an app refusing to quit) and as LaunchDaemon,
  Linux as the active local user, as an SSH user (not_permitted) and as
  root, and the boot ID changing across a real restart on each.
