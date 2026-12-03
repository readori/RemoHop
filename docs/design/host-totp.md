# Two-step check for password logins (TOTP)

A host's owner can ask for a second step on every password login: after the
password, the person logging in types the 6-digit code that an authenticator
app on their phone shows (Google Authenticator, Microsoft Authenticator,
1Password, Aegis and so on). A password that leaks, is read off a screen or
is guessed is then not enough to reach the host.

It is a setting of one host. There are no accounts on a server, nothing
leaves the host's config directory, and the owner switches it on and off
locally.

- [Rules](#rules)
- [Setting it up](#setting-it-up)
- [The codes](#the-codes)
- [Which logins it applies to](#which-logins-it-applies-to)
- [The secret](#the-secret)
- [Wrong codes](#wrong-codes)
- [Wire protocol](#wire-protocol)
- [Viewers](#viewers)
- [The unattended service](#the-unattended-service)
- [What is not covered](#what-is-not-covered)

## Rules

1. **Off by default.** A host without the setting behaves exactly as before.
2. **No lockout by setup.** Setting it up only switches it on after the owner
   has typed one correct code from their app. A scan that failed, or an app
   that recorded the wrong thing, leaves the host as it was.
3. **The owner is never locked out.** Switching it off needs no code: it is a
   local action of whoever can run `remohop config` (or use the desktop app)
   on the host, as the host's owner already can for its password.
4. **Never logged.** The secret, the setup URI and every code typed are never
   written to a log, the audit log, an error message or a status output. The
   only place the secret appears is the setup screen shown to the owner on
   their own terminal or settings page.
5. **Old clients get a clear refusal, never a hang.**

## Setting it up

```
remohop config totp on       # create a secret, show it, switch on after one code
                             # (--print-secret: even when stdout is not a terminal)
remohop config totp off      # switch off and delete the secret
remohop config totp status   # on or off (never the secret)
```

`on` makes a new 160-bit random secret and prints, on the terminal it runs
on:

- the `otpauth://totp/...` URI, with issuer `RemoHop` and the label
  `RemoHop:<name>`, where `<name>` is the host's device name (the `name`
  setting, else the computer's name) or, failing both, its 9-digit ID;
- the secret in base32, for apps where it has to be typed;
- last, right above the prompt for the code, the same URI as a QR code
  drawn with half-block characters, black on bright white whatever the
  terminal's theme, with the standard's 4-module margin (a 2-module one
  stopped decoding right under text in short windows). Error correction L
  keeps it at 25 lines for a usual setup URI, so the code and the prompt
  are on screen together from 26 lines up; a 24-line window needs a scroll
  back of two lines. Before it come one line of text, the key and the URI.

It then asks for the code the app shows. Only when that code is correct is
the secret saved and the setting on. Three wrong codes, Ctrl+C or end of
input leave the host as it was. Without a terminal (stdin is not one) `on`
refuses: a setup whose QR code nobody sees would only lock people out. When
stdout is not a terminal (redirected to a file or a pipe) it refuses too,
unless the owner passes `--print-secret`: the secret would otherwise outlive
the setup somewhere nobody chose to keep it.

In the URI's label, a colon is escaped (`%3A`) like everything else, so
that apps that split `issuer:label` at the first colon get both right.

`on` when it is already on says so and changes nothing; to get a new
secret (a new phone), the owner switches it off and on again.

The desktop app has the same in its settings (Connection): a switch that,
when turned on, opens a dialog with the QR code (drawn on a canvas, black on
white in both themes) and the secret, with a field for the first code, and
turns on only when that code is correct. The secret is only in the answer to
the request that starts the setup, never in the state the app broadcasts to
its page, and it leaves the page with the dialog. Turning it on while it is
on is refused, as on the command line. The switch shows whether the check
is on; turning it off asks first (the key in the phone's app stops
working). A secret file that cannot be read is said under the switch.

The QR code is encoded with `rsc.io/qr` (BSD 3-clause, pure Go, no cgo, a
few hundred lines). The terminal drawing and the page's canvas are drawn here
from its module matrix. Release archives list the module and its licence in
THIRD_PARTY_LICENSES.txt, which `packaging/third_party_licenses.sh` builds
from the linked modules, so it needs no hand edit.

## The codes

RFC 6238 with the parameters every authenticator app uses by default:
HMAC-SHA-1, 6 digits, 30-second steps from the Unix epoch. The URI says so
explicitly (`algorithm=SHA1&digits=6&period=30`).

The host accepts the code of the current step and of one step either side,
for clocks that are a little off and for the time it takes to type. Spaces
and dashes in what was typed are ignored ("123 456").

A code is accepted once. The host remembers the step of the last code it
accepted and refuses any code for that step or an earlier one, so a code
someone watched being typed cannot be used again in the same 90 seconds. The
step is kept in memory and in a small file next to the secret (`totp-used`),
so a restarted host does not forget it. Two logins in the same 30 seconds
therefore need two codes; the second person waits for the next one. The
code the owner types during setup is not recorded: it was typed on the host
itself.

## Which logins it applies to

Only password logins: the fixed password and the temporary (or one-time)
password. Paired clients (pairing tokens, grant tokens included) and
authorised keys log in as before: their credential is a secret no person
types, kept on a device the owner already chose to trust. A user who wants
the second step on every login simply does not pair.

The order on the host is:

1. the password is checked (the PAKE, unchanged);
2. the code is asked for and checked;
3. owner approval (`ask`), if it is on;
4. admission: the one-time password, if `otp` is on, is spent here.

So the owner is only asked about logins that passed both steps, and a wrong
code does not spend a one-time password: the person types a new code without
the owner having to read out a new password. A correct code is not spent by
an approval that is then refused, but it is still recorded as used.

## The secret

`totp.json` in the host's config directory, mode 0600, written atomically.
The directory is 0700, and private on Windows through `config.MakePrivate`
(where mode bits mean nothing): if it cannot be made private, the secret is
not written and the check stays off. Switching off deletes the file, retrying
for a moment on Windows when another process has it open. It holds the secret in base32 and the time it was created. It is
not in `config.json` because `remohop config` prints that file's settings,
and because the config file is read by every part of the program.

The host reads the file at every password login (and for its status), so
switching on and off applies to a running host at once,
including the desktop app's host and the service. Sessions already open
stay open.

Lost phone: the owner switches it off on the host (`remohop config totp off`
or the desktop app), and on again for the new phone. Someone without access
to the host itself cannot do that, which is the point.

## Wrong codes

A wrong code counts as a failed attempt in the host's existing password
limiter (`auth.Limiter`): two free failures per source, then lockouts from
10 seconds doubling to 10 minutes, and a global budget for sources that
never logged in. The attempt the hello opened stays counted as failed until
the code is right too; a correct password with a wrong code is a failure, a
correct password with a correct code is the success that resets the count.
A login refused for a wrong code is also recorded in the audit log like any
other refused login (`hostd`'s `addRefused`, with its rate limit), with the
reason `totp_failed` and never the code.

Someone who has the password can try codes only at the limiter's pace. With
three codes valid at any moment out of a million, one guess every ten
minutes from one address succeeds by chance about once in 600 years; a
distributed attack held to the global budget (one failure every 5 seconds)
about once in a year. It must have the password first.

A client that has no way to ask for a code (see below), or that hangs up
while it is asked (the person cancelled, or the wait ran out), gives up on
the login without trying a code: that is neither a success nor a failure
for the limiter, so it neither resets anything nor costs anything. Nothing
is learnt that way that being asked did not already say. A malformed answer
counts as a wrong code.

An accepted login with a code is recorded in the audit log with
`"totp": "yes"`, never the code.

## Wire protocol

The handshake (`internal/auth/handshake.go`) gains one optional round after
the client's finish, for password logins only:

```
C→H  hello   {v, cred: "password", ..., totp: true, msg_a}
H→C  reply   {v, ok: true, msg_b, confirm}
C→H  finish  {confirm}
H→C  totp    {v, ok: true, totp: true}         (only when the host needs a code)
C→H  code    {code: "123456"}                   (or {code: ""}: cannot ask)
H→C  wait    {v, ok: true, wait: true}          (only if the host asks its owner)
H→C  welcome {v, ok: true}                      (or ok: false, code: ...)
```

- `hello.totp` says that the client understands the code round. Every new
  client sends it on password logins. It is not part of the key
  confirmation's context: a host from before this change would leave it out
  and a new client could not log in there any more. Nobody on the path can
  change it anyway, since the PAKE is bound to the TLS connection (a man in
  the middle has a different exporter on each leg and the confirmation
  fails, whatever he relays).
- The host asks for the code only after the client's confirm has proven the
  password, and the client answers only after the host's confirm has proven
  the host: the code is never sent to an impostor, and it travels inside the
  TLS connection the PAKE is bound to.
- While it waits for the code the host extends its deadline on the stream
  to 3 minutes; the client extends its own while the person types.
- Refusals: `totp_failed` (wrong or reused code), `totp_required` (the client
  could not ask anyone for a code). A client that knows neither code shows
  its general refusal message.

An older client sends no `totp` in its hello. When the host needs a code it
refuses such a client right after the hello, before any password is tried,
with `bad_version` and the detail "this host asks for a 6-digit code from an
authenticator app at login; update RemoHop to log in with its password (a
paired device logs in without it)". Older clients show a `bad_version`
detail verbatim ("incompatible handshake version: ..."), so they say what is
wrong and stop. Answering them with the code round instead would leave them
waiting for a welcome that never comes.

The close frame of a refused connection carries only the code, not the
detail, and a client that sees it before the refusal on the stream would say
just "incompatible handshake version". So for this refusal the host waits up
to 2 seconds for the client to hang up before it closes the connection. The
refusal comes before any guess, so it costs its sender nothing: the waiting
connection gives back its login slot first (the gate's share of password
logins must not be held by it), and at most 8 connections wait at a time;
past that the host closes at once.

This tells an unauthenticated client that the host uses a second step. It
reveals nothing about the password or the secret, and it is what any login
page with a second step shows.

## Viewers

- **CLI.** `remohop <target> ...` asks `Code for <host>: ` on the terminal
  after the password, without echo. `--totp CODE` (or `REMOHOP_TOTP`) gives
  it up front, for scripts; it is only sent if the host asks. Without a
  terminal and without `--totp`, the client answers that it cannot ask and
  says "the host asks for a 6-digit code: pass --totp CODE". A wrong code
  from the prompt is asked again (up to three codes, the same password,
  each a new connection); an entry that is not 6 digits is asked again
  without being sent, and three of them end the dial with "a code is 6
  digits". A `--totp` value that is not 6 digits is refused before
  anything is dialled.
- **Web console** (the browser, the desktop app's console, and the phone
  apps, which load the same page). The connect attempt the page polls gets a
  new state, `totp_required`: the page shows a code field (numeric keyboard
  on phones, `autocomplete="one-time-code"`) and posts the code to
  `POST /api/v1/connect/{id}/totp`. The dial waits for each code for up to
  3 minutes; cancelling the attempt ends the wait, and is not counted as a
  wrong code. A wrong code is asked again, as on the command line (the
  attempt's `totp.retry` is then set, and the page says "Wrong or already
  used: enter the next code"); after the third the attempt ends with
  `totp_failed`. The connect's own time budget (`DialTimeout`, 4 minutes:
  the network and the owner's approval) stands still while the page waits
  for a code, so a connect can take that plus three code waits. The prompt
  is plumbed through the dial's context, so gateways that build their own
  dial options (the phone apps') get it without changes.
- **Reconnects** of a session that logged in with a password need a new
  code, which nobody is there to type: the web console's automatic reconnect
  of such a session fails with `totp_required` once and for good (it is not
  retried: every try would be a full login at the host), and the page says
  so. The same holds for a session restored at start with a saved password,
  and for the phone apps' reconnection with the password when they could
  not pair. The phone apps pair right after a password login and reconnect
  with the pairing, which needs no code; so does any viewer that paired.

## The unattended service

The service is a host like any other and reads `totp.json` from its own
config directory. The owner switches it on for the service the same way the
service's password is set: with that directory in `REMOHOP_CONFIG_DIR`, as
`remohop service install` prints it (for a system service on Linux,
`sudo env REMOHOP_CONFIG_DIR=DIR remohop config totp on`; on Windows, from
an elevated prompt with the variable set). The desktop app's switch applies
to the app's own host, which uses the user's config directory.

## What is not covered

- Other algorithms (SHA-256, 8 digits): few apps support them, and the
  defaults are what people's apps scan without questions.
- Several secrets (several phones): scan the one QR code with each phone at
  setup.
- Backup codes: the recovery is local access to the host.
- A code for paired clients and keys; see above.
