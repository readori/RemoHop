# Session chat

During a session, the viewer and the person at the host can exchange short
text messages: "I'm opening your mail settings now", "ok, go ahead". It is
the feature remote-support users ask for next after privacy mode, because
the alternative (a phone call next to the session) is clumsy, and typing
into a Notepad window on the host's screen only works while the viewer may
control it.

- [Rules](#rules)
- [Feature switch](#feature-switch)
- [Wire protocol](#wire-protocol)
- [Text rules](#text-rules)
- [Host](#host)
- [Several viewers](#several-viewers)
- [Viewer](#viewer)
- [What is not covered](#what-is-not-covered)

## Rules

1. **Chat is not control.** A view-only session can chat. The person at the
   host who limits a viewer to watching still wants to be able to say
   "stop" or "what are you looking for?".
2. **Nothing on disk.** Message text lives in memory only, on both ends,
   and is gone when the process exits. It is never written to a log, to
   the audit log, to a status file or to a notification that the system
   keeps. The audit log records that a session used chat (the host's
   first-use record of each feature), not what was said.
3. **Neither end trusts the other's text.** Each end checks what it
   receives: valid UTF-8, a length cap, no control characters other than
   line breaks. The host also limits how fast a viewer may send.
4. **Private per viewer.** Two viewers of one host never see each other's
   messages (see [Several viewers](#several-viewers)).

## Feature switch

Chat is a new permission feature, `chat`, in `internal/perm`, with one
service, `chat`. It does not reuse `input` (rule 1) or `screen` (a host
owner who wants the screen shared but no chat must be able to say so, and
the reverse).

- It defaults to on, like every feature: `remohop config feature chat`
  reads `on` until set.
- `remohop config feature chat off` takes effect at once, as for every
  feature: new chat streams are refused with the host's usual refusal
  ("feature "chat" is switched off"), which clients turn into the code
  `chat_off`; a chat stream that is open when the switch goes off ends at
  once, the host first sending `{"error": "chat_off"}` on it.
- The desktop app gives `chat` to every session it lets in, view only or
  not, together with `screen` and `info`; its per-session switches
  (control, files) leave it alone.
- `remohop quick` allows a fixed list of features, which does not include
  `chat`: it has no place to show messages, so its viewers get `chat_off`.
- A phone host does not serve `chat` at all (its registry lists the
  services it serves), so its viewers get `no_chat`, as from a host older
  than this feature.
- A session on a grant gets no chat: grants list what they allow, and
  `chat` is not in their vocabulary yet.

## Wire protocol

Service `chat`. The opener (the viewer) sends the request `{"v": 1}`. One
stream carries the whole conversation for as long as it stays open; JSON
messages (`internal/wire`) in both directions, each at most 16 KiB.

The host answers first with either

- `{"hello": {"max": 2000}}`: chat is open; `max` is the length cap in
  characters, or
- `{"error": CODE}` and the end of the stream.

Then, in any order:

- viewer to host: `{"id": N, "text": "..."}`, N counting up from 1 on the
  stream. The host answers `{"ack": N}` once the message was delivered, or
  `{"ack": N, "error": CODE}` when it refused it; the stream stays usable
  after a refusal.
- host to viewer: `{"msg": {"text": "...", "at": MS}}`, `at` being the
  host's clock in Unix milliseconds (for display only). The viewer does not
  answer.
- host to viewer: `{"error": "chat_off"}` just before the host ends the
  stream because chat was switched off.

Codes: `empty`, `too_long`, `bad_utf8`, `too_fast`, `chat_off`,
`bad_request`. A client that sees an unknown code shows it as a general
refusal.

## Text rules

The same function cleans text on both ends (`chat.Clean`):

- The raw JSON message must be valid UTF-8, and the decoded text must not
  contain U+FFFD (Go's JSON decoder puts it in place of invalid bytes and
  of lone surrogate escapes, so its presence means the sender's text was
  not valid UTF-8). Such a message is refused with `bad_utf8`, not
  repaired.
- `\r\n` and `\r` become `\n`; other control characters, and format
  characters (bidirectional overrides and the like) except the zero-width
  joiner and non-joiner that emoji and some scripts need, are removed.
  Leading and trailing white space is trimmed.
- What is left must not be empty (`empty`) and must be at most 2000
  characters (Unicode code points, `too_long`). Longer text is refused, not
  cut, so nobody reads half a sentence.

Rate limit: per viewer session, across all its chat streams, a bucket of 5
messages that refills at one message per second. A message over the limit
is refused with `too_fast` and dropped. Typing is far slower than that; a
script is not.

The host's own replies go through the same checks (length and UTF-8), but
not the rate limit: the person at the host is not the one to protect
against. A reply that no open stream of the viewer takes (each stream
queues at most 64 messages; one that does not read is dropped) is
reported as not sent and is not kept.

## Host

`internal/svc/chat` holds the service and a hub (`chat.Default`), one per
process, as a host process runs one host. The hub keeps a thread per
viewer session: the session's ID and name, whether it has ended, and its
last 100 messages, each with who sent it, the text and the time. All
threads together keep at most 1 MiB of text; past it, the oldest messages
go first, whatever thread they are in. Ended sessions' threads stay, so
the person can still read what was said, until there are more than 16
threads (the oldest ended one goes first) or the process exits. The hub notifies subscribers (the desktop app, the control
socket's readers) on every change.

The host logs `chat: message from a viewer` with the session ID and nothing
else, at debug level, so a support log shows chat was used without its
content.

### Desktop app

The app subscribes to the hub. Its page state gains `chat`: a summary of
each thread (session, name, open, ended, unread count, the newest
message's number and time), never the messages themselves, because the
app sends its whole state to the page on every change, every second
while someone is connected. The page shows a Chat card while a thread
exists: messages, a text box and Send, and a picker when there are several
threads (built again only when a thread's summary changes, so an open
picker stays open). New API calls: `/api/chat/messages` (`{id, after}`:
the thread's messages after a number, fetched when its summary shows a
newer one), `/api/chat/send` (`{id, text}`) and `/api/chat/read` (`{id}`:
mark the thread read; refused while the window is hidden, whatever the
page believes, and on Windows the WebView is told when its window is
hidden, so that the page knows). They are POST calls with the page's CSRF token,
like the app's other calls. Nothing is stored in the app's settings.

When a message arrives and the window is hidden in the tray, the app shows
the same kind of tray notice it shows for a connection request: "NAME sent
a message." with no text. One notice per thread: further messages of that
thread bring none until the thread is read or the window is shown. The system's notification centre may keep
notices (Windows keeps them in a database), so the text stays out of it
(rule 2). The window is not brought up on its own: a message is not as
urgent as a connection request, and stealing focus while someone types
elsewhere is worse.

### CLI host

`remohop host` has no window, and its terminal already reads answers to
approval requests from stdin. So it does not print messages; it keeps them
in the hub like the app does, and `remohop host chat` in another terminal
is the conversation:

- it talks to the running host over its control socket (two new requests,
  `chat-read` with the last message number it has seen, and `chat-send`
  with a session ID and text), polling twice a second;
- it prints each message as `[N name] text`, N being the session ID,
  through the terminal sanitiser;
- a typed line goes to the session that wrote last, or to the one picked
  with `/to N`; `/list` lists the threads, `/quit` leaves. Commands match
  whole words, and a line that starts with `//` is sent with one `/`;
- a line is checked (`chat.Clean`) before it is sent, and a line longer
  than a message may be ends the command with an error, not silently.

The control socket is already limited to the user the host runs as. Its
request size limit grows from 4 KiB to 16 KiB to fit a full message.

Writing incoming messages to the host's log, or to its terminal while it
may be redirected to a file, would break rule 2, which is why the host
process itself never prints them.

## Several viewers

Each viewer session has its own thread. A viewer sees only its own messages
and the host's replies to it. The person at the host picks whom to answer
(the picker in the app, `/to N` in the CLI). There is no broadcast in this
version: two viewers are usually unrelated (a colleague and a support
technician), and a reply meant for one must not reach the other.

A viewer that opens several chat streams on one session (two console tabs
on one gateway connection) shares one thread: the host's replies go to all
of that session's streams, and the rate limit counts them together.

## Viewer

### Gateway and console

The gateway keeps one chat stream per connection to a host, opened the
first time the console asks for it, with the last 100 messages in memory.
Two new calls:

- `GET /api/v1/chat?c=ID&after=N`: the messages after number N, waiting up
  to 25 seconds for one to arrive (long poll). The answer carries `max`,
  the messages, and `state`: `open`, or a code (`chat_off`, `no_chat`) when
  chat is not available.
- `POST /api/v1/chat` with `{c, text}`: send. Errors carry the codes above
  (`chat_too_long`, `chat_too_fast`, `chat_bad_utf8`, `chat_empty`,
  `chat_off`, `no_chat`, `chat_closed`, `chat_refused`, `chat_failed`,
  `not_connected`), each with English and Chinese words in the console.

The console starts the long poll when a desktop view opens, so messages
are counted while the panel is closed. It runs at most one poll per host
session and aborts it (the request in flight included) when the view
closes or another host is shown: a poll left hanging would hold one of
the few connections a browser opens to the gateway's origin. A file
dropped on the chat panel is not sent to the host. A Chat button in the toolbar opens
the panel and shows an unread badge. The panel renders text as text
(`textContent`), never as markup.

### CLI

`remohop chat TARGET` (or `remohop TARGET chat`) is interactive: each line
typed on stdin is sent; incoming messages print as they arrive, through the
terminal sanitiser; refusals print on stderr. It ends at end of input, at
Ctrl-C, or when the host ends the stream.

## What is not covered

- The background service (unattended access) runs its own host, as
  another user; the desktop app does not read that host's chat yet. Its
  viewers can chat, and `remohop host chat` run as the service's user
  reads it. A follow-up can have the app read it the way it reads the
  service's sessions.
- The iPhone app's console uses the same web console, so it gets the
  panel; the phone as a host does not chat.
- No files or images in chat; the console's file transfer is for that.
- No typing indicator, read receipts, or history across sessions.
