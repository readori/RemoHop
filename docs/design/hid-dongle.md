# HID dongle: control an iPhone or iPad through Bluetooth

RemoHop already shares an iPhone's or iPad's screen through a ReplayKit
broadcast, but the person watching cannot touch anything: iOS lets no app
inject touches or keys into the system. A Bluetooth HID device paired with
the phone can. iOS accepts a Bluetooth keyboard everywhere, and a mouse
through AssistiveTouch (iPadOS has a native pointer). Competing
remote-control products sell a small keyboard/mouse dongle for exactly this.
This note designs a RemoHop dongle and the prototype that comes with it.

Status: design and prototype. Nothing here has run on a real iPhone yet;
every claim about iOS behaviour that needs a device is marked **verify**, and
[Verification plan](#verification-plan) lists them in the order to test.

- [Use cases](#use-cases)
- [Architecture](#architecture)
- [Choice of microcontroller](#choice-of-microcontroller)
- [GATT services](#gatt-services)
- [Control protocol](#control-protocol)
- [Security](#security)
- [Pointer strategy](#pointer-strategy)
- [Keyboard](#keyboard)
- [Latency budget](#latency-budget)
- [Power](#power)
- [Other hosts: Android and computers](#other-hosts-android-and-computers)
- [Bill of materials](#bill-of-materials)
- [Prototype in this repository](#prototype-in-this-repository)
- [Verification plan](#verification-plan)
- [After the prototype](#after-the-prototype)
- [What is not covered](#what-is-not-covered)

## Use cases

1. **Help someone with their iPhone or iPad.** A family member shares their
   screen from the RemoHop app; the helper clicks and types in the console,
   and the phone reacts as if a mouse and keyboard were attached. This is the
   main case and the one competitors sell.
2. **Run an unattended iPad.** A kiosk, a test device or a device in another
   room stays powered with the dongle plugged into a USB charger next to it.
3. **Type into a phone.** Long text, passwords from the helper's password
   manager, terminal sessions in an SSH app: the keyboard alone already beats
   dictating over the phone.
4. **Android and computers, optionally.** Android already takes input
   through RemoHop's accessibility service, so there the dongle is only a
   fallback (for example where the accessibility service is blocked by a
   device policy). A computer that accepts a Bluetooth keyboard and mouse can
   use it too, but RemoHop's own host already injects input there.

## Architecture

```
 viewer (browser / desktop app)
        │  RemoHop session (existing protocol, keys as DOM e.code,
        │  pointer as fractions of the frame)
        ▼
 iPhone: RemoHop broadcast extension ──── CoreBluetooth write ────┐
        (receives the session's input)                           │ one BLE link,
                                                                 │ phone is central
 iPhone: iOS HID host ◄──── HID reports (notifications) ─────────┤
                                                                 ▼
                                                     dongle (BLE peripheral)
                                                     - HID over GATT: keyboard,
                                                       mouse, consumer keys
                                                     - RemoHop control service
```

- The dongle is a small BLE microcontroller board, powered from any USB
  port or charger. Paired with the phone, it is a standard BLE HID keyboard
  and mouse (HID over GATT, HOGP).
- On the same BLE link it exposes a custom GATT service, the **control
  service**. The RemoHop code on the phone, which already receives the
  viewer's input over the network, writes compact input messages to it, and
  the dongle turns them into HID reports.
- The firmware knows nothing about Wi-Fi, the RemoHop protocol or the
  network. Everything network-facing stays in the app, which we can update
  through the App Store; the firmware stays small and rarely changes.

I considered and rejected two alternatives:

- **Dongle on Wi-Fi, talking to the RemoHop service directly.** It would not
  need the phone app in the loop, but it puts a network stack, TLS, the
  RemoHop protocol and its updates into firmware, needs Wi-Fi credentials on
  the dongle, and still has to be a Bluetooth HID device for the phone. The
  phone already has the session; reusing it is simpler and safer.
- **A second BLE link for control.** iOS has a single connection to a
  peripheral, shared between the system (HID) and apps (CoreBluetooth). An
  app that calls `retrieveConnectedPeripherals(withServices:)` with our
  service UUID gets the peripheral the system is already connected to and
  can use our service over that link (**verify**: this is how vendor apps
  configure their keyboards; iOS hides the HID service itself from apps,
  which does not matter to us).

## Choice of microcontroller

| | ESP32-S3 | ESP32-C3 | nRF52840 |
|---|---|---|---|
| BLE | 5.0, NimBLE in ESP-IDF | 5.0, NimBLE in ESP-IDF | 5.x, best-in-class radio, Zephyr / nRF Connect SDK |
| HID over GATT | build it on NimBLE (done here); ESP-IDF also ships `esp_hid` | same | Zephyr has HOGP samples |
| Native USB | yes (USB OTG): could later also be a **wired** USB HID device | USB serial/JTAG only, no HID | yes |
| Power, BLE connected | tens of mA (radio and CPU; no deep power save while connected without care) | lower than S3 | about 1 mA average possible: the only real battery option |
| Board price | about US$7 (Seeed XIAO ESP32S3) | about US$5 | about US$10 |
| Toolchain in CI | official `espressif/idf` container | same | Zephyr container, heavier |

**Recommendation: ESP32-S3 for the prototype**, built with ESP-IDF and
NimBLE as proposed. It is cheap and easy to buy, the toolchain runs in an
official container, and its native USB keeps open a later wired mode (plug
into a computer as a USB keyboard and mouse with no pairing at all). The
same firmware builds for the ESP32-C3 by changing the target (no USB HID
there), which is a cheaper option for a dongle that is only ever used over
Bluetooth.

**For a battery product, move to the nRF52840.** A dongle that stays
plugged into a charger does not care about power; one that hangs off a
keyring does, and the nRF52840 is the chip most commercial BLE keyboards
use. The control protocol and the pure C modules here (message decoding,
key mapping, pointer maths, authentication) have no ESP-IDF dependency and
port unchanged; only `ble.c`, `main.c` and the report sending are
platform-specific.

## GATT services

All characteristics below require an encrypted link with a bonded peer
(iOS requires this for HID anyway).

**Generic Access, Generic Attribute** (standard): device name
`RemoHop XXXX` (the last two bytes of the address; short enough to fit
the advertisement), appearance 0x03C0 (generic HID).

**Device Information (0x180A)**: manufacturer name, model number, firmware
revision and PnP ID (vendor ID source USB-IF, 1209:0001, a pid.codes test
ID, as a placeholder until we have our own; **verify** that iOS does not
treat it specially).

**Battery (0x180F)**: battery level, fixed at 100 for a USB-powered dongle.
HOGP requires the battery service.

**HID (0x1812)**: HID Information, Report Map, HID Control Point, Protocol
Mode, and one Report characteristic per report below (input reports notify;
the keyboard output report receives the LED state). Boot protocol
characteristics are present because HOGP requires them for keyboards.

| Report ID | Kind | Contents |
|---|---|---|
| 1 | keyboard input | modifiers, reserved, 6 key usages (page 0x07) |
| 1 | keyboard output | LEDs (Caps Lock and friends) |
| 2 | mouse input | 5 buttons, X, Y (signed 8-bit, relative), wheel, horizontal pan |
| 3 | consumer input | one 16-bit usage of page 0x0C (Home, Search, media, volume, brightness) |
| 4 | Apple vendor input | the Globe/fn key, Apple's usage 0x0003 on page 0x00FF (optional, `CONFIG_REMOHOP_GLOBE_KEY`, **verify**) |
| 5 | absolute pointer input | buttons and X, Y from 0 to 32767 (experimental, off by default, `CONFIG_REMOHOP_ABS_POINTER`, see [Pointer strategy](#pointer-strategy)) |

**RemoHop control service** (128-bit UUIDs, base
`52480000-5d3c-4b8e-9f21-6c0d4e5a8b10`, the first 32 bits change):

| UUID | Name | Properties |
|---|---|---|
| `52480001-…` | service | |
| `52480002-…` | input | write, write without response (encrypted) |
| `52480003-…` | event | notify (encrypted) |

The app writes frames to **input** and subscribes to **event** for replies.
Write without response is the normal path (it is faster: several writes fit
into one connection event); the flow control below replaces the
acknowledgement that a plain write would give.

## Control protocol

Little-endian, compact, binary, versioned. The authoritative examples are
the shared test vectors in
[`hardware/hid-dongle/spec/vectors.txt`](../../hardware/hid-dongle/spec/vectors.txt),
which the Go and C test suites both check.

### Frames

Every write to **input** and every notification on **event** is one frame:

| Offset | Size | Field |
|---|---|---|
| 0 | 1 | version, 1 |
| 1 | 2 | sequence number (uint16, wraps) |
| 3 | … | records |

Each record is `type (1) | length (1) | payload (length)`. A frame holds as
many records as fit into one write (the ATT MTU minus 3; iOS usually
negotiates 185 bytes or more, so a frame is up to 182 bytes; a frame never
needs more than 20 bytes to be useful, so a small MTU only costs speed).
The length lets a receiver skip a record type it does not know, which is how
the protocol grows without a new version: a dongle that does not know a
record answers with an `unsupported` error for it and goes on with the
next. The version byte changes only for an incompatible change of the frame
itself; a dongle rejects a frame whose version it does not know.

### Records from the app (input)

| Type | Name | Payload |
|---|---|---|
| 0x01 | hello | app nonce (16) |
| 0x02 | auth | proof (16) |
| 0x03 | claim | key (16) |
| 0x04 | ping | anything (0 to 32 bytes), echoed |
| 0x10 | key | usage (1, page 0x07), down (1: 0 or 1) |
| 0x11 | consumer | usage (2, page 0x0C), down (1) |
| 0x12 | release all | (none): every key and button up |
| 0x13 | text | ASCII text (1 to 200 bytes), typed with a US layout |
| 0x14 | chord | modifiers (1, HID modifier bits), usage (1): press all, release all |
| 0x15 | globe | down (1): the Globe/fn key |
| 0x20 | move | dx, dy (int16 each): relative pointer counts |
| 0x21 | buttons | mask (1): bit 0 left, 1 right, 2 middle, 3 back, 4 forward |
| 0x22 | wheel | vertical, horizontal (int8 each, notches; positive is down/right) |
| 0x23 | home | corner (1): 0 top left, 1 top right, 2 bottom left, 3 bottom right |
| 0x24 | move to | x, y (uint16 each, 0 to 65535 across the screen), flags (1): bit 0 home first, bit 1 precise |
| 0x25 | absolute | x, y (uint16 each), buttons (1): the experimental absolute report |
| 0x30 | pointer config | see [Pointer strategy](#pointer-strategy) |

### Records from the dongle (event)

| Type | Name | Payload |
|---|---|---|
| 0x81 | challenge | dongle nonce (16), firmware major, minor (1 each), features (2), state (1: bit 0 pairing mode, bit 1 claimed) |
| 0x82 | auth result | ok (1), dongle proof (16, when ok) |
| 0x83 | ack | sequence number of the last completed input frame (2), credits (1) |
| 0x84 | error | sequence number (2), record index (1), code (1) |
| 0x85 | pong | the ping's bytes |
| 0x86 | claim result | ok (1) |

Error codes: 1 bad frame, 2 bad version, 3 bad record (wrong length or
value), 4 unsupported record, 5 not authorised, 6 busy (no credit: the frame
was dropped), 7 not in pairing mode.

### Sequence numbers and flow control

The app numbers its frames 0, 1, 2… (wrapping at 65536). The dongle keeps a
queue of whole frames (8 in the prototype) and a worker that turns them into
HID reports, paced in time (see [Pointer strategy](#pointer-strategy): the
pace matters to the pointer). When it finishes a frame, it sends an **ack**
with that frame's number and its **credits**, the number of free queue
slots. Acks are coalesced: when several frames finish in a row, one ack
names the last.

The app keeps `credits − (frames sent since the frame the ack names)` and
does not write when that is zero. On connect, after **auth result**, it has
the full queue (the dongle sends an ack with sequence number 0xFFFF, "nothing
yet", and the queue size). A frame that arrives anyway when the queue is
full is dropped with a **busy** error: BLE does not lose writes on a live
link, so loss only ever means overflow, and the error says which frame.

Because a long frame of text or a long move takes time to play out, the app
should not queue pointer positions: it keeps only the latest wanted
position and sends it when it has credit (latest wins). Keys are never
dropped or reordered.

### Session start

```
app                                   dongle
 │── hello(app nonce) ───────────────► │
 │◄─────────── challenge(dongle nonce, version, features, state)
 │── auth(proof) ────────────────────► │  proof = HMAC-SHA256(key, "RHD1 app" | dongle nonce | app nonce)[:16]
 │◄─────────── auth result(ok, dongle proof)  dongle proof = HMAC-SHA256(key, "RHD1 dongle" | app nonce | dongle nonce)[:16]
 │◄─────────── ack(0xFFFF, credits)
 │── key, move, text… ───────────────► │
```

Authorisation belongs to the connection and ends with it. Until then the
dongle accepts only hello, auth, claim and ping; any other record gets
**not authorised** and the rest of that frame is dropped.

## Security

The threat: someone else within Bluetooth range (about 10 m, more with a
good antenna) types into or clicks on the phone. The dongle is a keyboard; a
keyboard that a stranger can drive is a remote takeover of the phone.

Three layers:

1. **Bonding with LE Secure Connections.** The dongle has no display or
   keypad, so pairing is "Just Works" (ECDH key agreement, no MITM
   protection during pairing). Every characteristic needs an encrypted link,
   and a peer that encrypts without bonding is dropped.
2. **Pairing only in pairing mode.** The dongle accepts a new bond only in
   pairing mode: while it has no bonds at all (first boot, after a reset),
   and for 2 minutes after a short press of its button. A bond made in
   pairing mode restarts the 2 minutes, so the claim and a second device can
   follow. Outside pairing mode, a new bond is deleted and the
   link dropped as soon as it completes, and an attempt to re-pair under the
   address of a known bond is refused (NimBLE's repeat-pairing event), so a
   stranger cannot overwrite a bond by spoofing an address.
3. **An app-level key.** Bonding alone would let any device that bonded in a
   pairing window, or a MITM during Just Works pairing, write input. So the
   control service also wants proof of a 128-bit key: during setup, in
   pairing mode, the app generates a random key and writes it with **claim**;
   the dongle stores it in NVS. Each connection then runs the challenge and
   response above (HMAC-SHA256, both sides prove knowledge, fresh nonces from
   both sides so neither can replay). A claim outside pairing mode is
   refused, so an attacker who somehow bonded cannot replace the key either.
   The RemoHop app keeps the key in the keychain shared by the app and the
   broadcast extension (app group). The test tool keeps it in a file.

The HID reports themselves go only to bonded peers that subscribed to them,
so a stranger cannot read typed text off the dongle either.

What this does not cover, and why it is acceptable for a prototype:

- **Just Works pairing can be intercepted** by an active attacker present
  during the 2-minute window. They would get the bond but not the app key
  unless they also intercept the claim, which travels on the same link. A
  product can close this with out-of-band pairing (the app shows nothing,
  but the dongle could print a code on its label for passkey entry, or use a
  QR code with an OOB key). See [Productisation](#productisation).
- **The key in NVS is readable** by anyone who has the dongle in hand and a
  USB cable, unless flash encryption and secure boot are on. Both are
  production settings for ESP32-S3; they are off in the prototype so that
  boards can be reflashed freely.
- **A development build can drop link encryption** for the control service
  (`CONFIG_REMOHOP_DEV_OPEN_CONTROL`, off by default), in case a test
  computer cannot bond. The app-level key is still required, but typed text
  then crosses the air in the clear. It exists for bring-up only.

**Reset and re-pairing.** The dongle has one button (BOOT, GPIO0 on the
recommended boards):

- short press (0.1 to 5 s): pairing mode for 2 minutes (the LED blinks).
  Existing bonds stay; this is how to add a second device (for example the
  test tool's computer next to the phone).
- hold for 10 s: factory reset. All bonds and the app key are erased and the
  dongle restarts in pairing mode (the LED flashes fast, then blinks). The
  phone must also forget the device (Settings, Bluetooth, the device, Forget
  This Device), otherwise iOS keeps trying the old keys.

There is no way to reset the dongle over the air. That is deliberate.

**HID reports and several peers.** iOS, macOS and Linux all attach a bonded
HID device as a keyboard and mouse. While testing, the phone and the
computer that runs the test tool are both bonded and both subscribe to the
reports. The dongle therefore sends reports to every subscribed peer except
the one that sent the frame, and to the sender only when it is the only
subscriber. With the app on the phone (one link) this sends to the phone;
with the test tool on a computer it sends to the phone and not back to the
computer.

## Pointer strategy

The viewer points at absolute positions (fractions of the shared screen).
iPhone AssistiveTouch and the iPadOS pointer take relative mouse movement
and apply acceleration: the distance the pointer travels depends on how
fast the counts arrive, not only on how many. There is a tracking speed
slider (Settings, Accessibility, Touch, AssistiveTouch on iPhone; Settings,
General, Trackpad & Mouse on iPad), but no documented switch to turn
acceleration off on iOS ([Apple: pointer devices with
AssistiveTouch](https://support.apple.com/en-us/111775); an [Apple
Community question](https://discussions.apple.com/thread/251236193) about
disabling it went unanswered). macOS has such a switch; iOS does not appear
to (**verify** on the current iOS).

### Home and step (open loop)

1. **Home**: send large negative (or positive) moves until the pointer is
   certainly pinned in a corner. Acceleration does not matter here; the
   screen edge clamps the pointer. The prototype sends `home counts` (default
   3000) in reports of ±127 on both axes, about 24 reports.
2. **Step**: from the corner, move to the target in reports of a **fixed
   small size** (at most `step` counts per axis, default 8) sent at a
   **fixed interval** (default 15 ms, one connection interval). Acceleration
   curves are a function of speed; at a constant low speed the gain (screen
   points per count) is constant, so we can calibrate it once per phone and
   tracking speed setting. A move of `n` points becomes
   `round(n / gain)` counts spread evenly over
   `ceil(max(|cx|, |cy|) / step)` reports, so every report is either the
   largest or one less, and both axes arrive together (a straight line).
3. **Nearest corner**: homing to the corner nearest the target halves the
   worst-case path.
4. **Dead reckoning**: the dongle remembers where it believes the pointer is
   and an uncertainty that grows with every report (by `error per report`,
   default 2 % of the move). A **move to** without "home first" steps from
   the believed position. With "precise" (set by the app for the move
   before a click), it homes first whenever the uncertainty is above the
   tolerance (default 3 points). Any raw **move** record or an unknown
   starting point marks the position unknown, so the next move to homes.

The pointer config record sets all of this: screen width and height in
points (2 bytes each), gain on each axis in thousandths of a point per count
(2 bytes each), step (1), interval in ms (1), home counts (2), tolerance in
tenths of a point (1), error per report in tenths of a percent (1). The
maths is plain C in `pointer.c`, tested on the host
(`hardware/hid-dongle/test`).

Rough cost, iPhone 15 (393 × 852 points), gain 1 point per count (**verify**),
step 8 counts at 15 ms: homing 24 reports (0.36 s), then at most about 50
reports (0.75 s) to the far side of a half-screen from the nearest corner.
So a click with a fresh home costs up to about 1 s, and a dead-reckoned
nearby move tens of ms. That is acceptable for tapping (the main use) and
poor for dragging; a larger step (if the acceleration curve stays linear
there, **verify**) speeds it up proportionally.

### Calibration

The test tool's `calibrate` command homes to the top-left corner, steps a
known number of counts at a given step size, and asks the operator where the
pointer ended (a few taps on the phone's screenshot, or reading it off a
screen-recording). In the app this becomes automatic: see closed loop below.

### Closed loop

The app has the shared screen. If the AssistiveTouch pointer appears in the
ReplayKit broadcast (**verify**: screen recordings do show the pointer on
iPad, unknown for AssistiveTouch on iPhone), the app can find it in the
frame, compare with where it should be, and send a corrective **move**, and
it can calibrate `gain` by itself. If the pointer is not in the broadcast,
we stay open loop and rely on homing before each precise click.

### Absolute pointer (experiment)

A HID device can also describe an absolute pointer (a digitizer or a mouse
with absolute X and Y). Android and Windows accept these as touch or
absolute pointer input. Whether iOS or iPadOS accepts an absolute pointer is
undocumented. The firmware can build with report 5 (absolute X, Y and
buttons) behind `CONFIG_REMOHOP_ABS_POINTER`, and the **absolute** record
drives it. If iOS accepts it, it replaces home and step entirely. This is
the first thing to try on a real device, because it decides how much of
the above we need.

### Landscape

There are reports that the AssistiveTouch pointer cannot pass the centre of
the screen in landscape on some iOS versions ([Apple developer
forums](https://developer.apple.com/forums/thread/786963)). The app sends
the screen size as it is now (it knows the broadcast's orientation) in a new
pointer config at every rotation. **Verify** the clamp behaviour in both
orientations.

## Keyboard

### Key events

The viewer sends DOM `KeyboardEvent.code` values ("KeyA", "ShiftLeft",
"ArrowUp"…), which name physical key positions, exactly like HID usages of
the keyboard page. The mapping is a fixed table (`tools/hiddongle/hidkey`,
Go, with tests; the iOS app will carry the same table, generated from the
JSON the Go test writes and checks,
[`hardware/hid-dongle/spec/keycodes.json`](../../hardware/hid-dongle/spec/keycodes.json)).
Modifiers become key records with usages 0xE0 to 0xE7; the dongle keeps the
modifier byte and the six-key array itself, so keys can be held, combined
and released in any order. Keys beyond six at once are ignored (the
seventh), as on a real keyboard without n-key rollover.

What the phone does with a key position depends on the phone's
**hardware keyboard layout** (Settings, General, Keyboard, Hardware
Keyboard), not on the viewer's layout. The same is true for a real keyboard,
and it is what the viewer expects when they press keys one by one. For
**text** (the console's "type text" and paste), the dongle types ASCII with
a US layout; a phone whose hardware layout is not US gets wrong characters
for some symbols. The setup screen in the app should tell the owner to set
the hardware keyboard to "U.S." or "Automatic" with English (**verify**).

### iOS shortcuts

| Action | iPhone and iPad | Notes |
|---|---|---|
| Home | Consumer **AC Home** (0x0223); Cmd+H on iPad; Globe+H (iPadOS 15+) | **verify** each on iPhone |
| App switcher | Globe+↑ (iPadOS 15+), Cmd+Tab on iPad | iPhone: AssistiveTouch menu or a mouse button, see below |
| Spotlight | Cmd+Space; Consumer **AC Search** (0x0221) | **verify** on iPhone |
| Lock screen | Consumer **Power** (0x0030) or **Sleep** | **verify** |
| Show or hide on-screen keyboard | Consumer **AL Keyboard Layout** (0x01AE) | eject-style key on iPad keyboards; **verify** |
| Control Centre, notifications | Globe+C, Globe+N (iPadOS 15+) | |
| Media and volume | Consumer play/pause 0x00CD, volume 0x00E9/0x00EA, mute 0x00E2 | |
| Brightness | Consumer 0x006F / 0x0070 | |

AssistiveTouch also lets each extra mouse button run an action (Settings,
Accessibility, Touch, AssistiveTouch, Devices, the dongle, Customise
Additional Buttons). The setup guide maps button 4 (back) to Home and
button 5 (forward) to App Switcher; the console sends those buttons for its
Home and App Switcher buttons. This works on iPhone whatever the keyboard
shortcuts do, so it is the dependable path.

The Globe key is Apple's own usage (page 0x00FF, usage 0x0003). Third-party
keyboards that report it are said to get Globe shortcuts on iPadOS
(**verify**; iOS may only honour it from Apple's vendor ID).

### Chinese and other input methods

A hardware keyboard sends key positions, never characters, so the phone's
input method does the composing. With the Pinyin keyboard enabled on the
phone, typed letters go into the candidate bar on the phone's screen;
Ctrl+Space, Caps Lock (if set so in the hardware keyboard settings) or the
Globe key switches between input sources. The viewer sees the candidate bar
in the shared screen and picks candidates with digits or the space bar, just
as with a physical keyboard on the phone.

What does **not** work is the viewer's own IME: the browser hands us the
composed text, and the dongle cannot type a Chinese character. For pasting
non-ASCII text the app can put the text on the phone's clipboard
(`UIPasteboard`) and send Cmd+V (**verify**: whether the broadcast extension
may write the pasteboard while another app is in front; if not, the main app
must be in the foreground to receive it). The console should send DOM key
codes while the viewer types with a Latin layout and offer "paste to phone"
for anything else.

## Latency budget

From the phone receiving the viewer's event to iOS acting on it:

| Step | Typical | Worst |
|---|---|---|
| broadcast extension: event to CoreBluetooth write | < 1 ms | 5 ms (busy encoder thread) |
| BLE: write reaches the dongle at the next connection event | 7.5 ms | 15 ms (interval 15 ms) |
| dongle: decode and queue, build report | < 1 ms | |
| BLE: notification reaches iOS at the next connection event | 7.5 ms | 15 ms |
| iOS HID handling | a few ms | |
| **Total added** | **about 15 to 20 ms** | **about 35 ms** |

Both directions share one connection, so the connection interval decides
everything. Apple's accessory guidelines allow a HID peripheral to ask for
11.25 to 15 ms (others 15 ms or more); the firmware asks for 11.25 to 15 ms
after encryption (**verify** what iOS grants). Positioning the pointer by
home and step adds its own time on top (see above); keys and buttons do
not.

## Power

The prototype stays connected and plugged into USB: it draws in the order of
30 to 50 mA on an ESP32-S3 with the BLE link up and no light sleep (the
current depends on the connection interval; **measure** with a USB power
meter). That is nothing for a phone charger and fine for a battery bank for
a day.

Options for later, in order of gain: automatic light sleep with the BLE
modem sleep (ESP-IDF power management; a few mA on the ESP32-C3), a longer
connection interval while idle (slave latency, so input only costs latency
after a pause), and the nRF52840 for a battery product.

## Other hosts: Android and computers

- **Android** already gets input from RemoHop's accessibility service, so it
  needs no dongle. Where it helps (a device policy that blocks
  accessibility services, or a device without the RemoHop app's accessibility
  permission granted), Android accepts BLE HID keyboards and mice natively
  with a real pointer and no acceleration surprises, and accepts absolute
  pointers and digitizers. The RemoHop Android app could drive the same
  control service; that is not planned.
- **A computer** (Windows, macOS, Linux) accepts the dongle as a Bluetooth
  keyboard and mouse once it is paired. RemoHop's own host already injects
  input there, so the dongle matters only for a computer that runs no
  RemoHop host. Then something else must send the control messages, for
  example the test tool from another computer. Windows accepts the
  experimental absolute pointer.
- **BIOS, boot menus and disk-unlock screens** need two things the dongle
  cannot give: Bluetooth input before the operating system's Bluetooth stack
  runs (a USB dongle in wired mode could help there), and **video capture**
  of the screen, since no RemoHop host runs before boot. That is an IP-KVM:
  HDMI capture plus USB HID. Out of scope here.

## Bill of materials

Prices as seen on 3 December 2026, before shipping and tax; they move.

| Qty | Part | About | Buy |
|---|---|---|---|
| 2 | **Seeed Studio XIAO ESP32S3** (the recommended test board: USB-C, BOOT and reset buttons, user LED on GPIO21, U.FL antenna included) | US$7.50 each | [Seeed Studio](https://www.seeedstudio.com/XIAO-ESP32S3-p-5627.html) |
| 2 | USB-C data cable (a charge-only cable cannot flash) | US$5 | any |
| optional 1 | **Espressif ESP32-S3-DevKitC-1-N8R8** (larger, PCB antenna, separate UART and native USB ports, BOOT button on GPIO0, RGB LED) | US$15 | [DigiKey 1965-ESP32-S3-DEVKITC-1-N8R8-ND](https://www.digikey.com/en/products/detail/espressif-systems/ESP32-S3-DEVKITC-1-N8R8/15295894) |
| optional | USB power meter, to measure current | US$10 | any |

Two XIAO boards and cables come to about US$25. Two boards because one
stays paired with a phone while the other is flashed and debugged, and
because the security tests need a second "attacker" device. Attach the
XIAO's antenna before powering it.

For comparison, nRF52840 boards for the later battery work: [Seeed XIAO
nRF52840](https://www.seeedstudio.com/Seeed-XIAO-BLE-nRF52840-p-5201.html)
(about US$10) or the Nordic nRF52840 Dongle PCA10059 (about US$10).

## Prototype in this repository

- `hardware/hid-dongle/`: ESP-IDF project (ESP-IDF v5.4, NimBLE), with
  [a README](../../hardware/hid-dongle/README.md) on building, flashing and
  the first test with an iPhone. The
  protocol, key and text mapping, pointer maths and authentication are plain
  C files with no ESP-IDF dependency, and `hardware/hid-dongle/test` builds
  and runs their tests on any computer with a C compiler. CI builds the
  firmware in the official `espressif/idf` container and runs the host tests
  whenever a file under `hardware/hid-dongle/` changes.
- `hardware/hid-dongle/spec/`: the shared test vectors (frames and
  authentication) and the key code table.
- `tools/hiddongle/`: a separate Go module (so its Bluetooth dependency stays
  out of the `remohop` binary): the frame encoder and decoder, the key code
  table, and `cmd/hiddongle`, a command-line test tool that connects to the
  dongle from macOS or Linux and sends moves, clicks, text and key combos,
  measures round trips and calibrates the pointer.
  With it, the owner can test the dongle with an iPhone before any iOS app
  work.

## Verification plan

On real hardware, in this order (each answer can change the design):

1. **Pairing and HID**: the dongle pairs with an iPhone and an iPad, types
   into Notes, and moves the AssistiveTouch pointer. Reconnects after the
   dongle restarts and after the phone restarts.
2. **Absolute pointer**: build with `CONFIG_REMOHOP_ABS_POINTER` and see
   whether iPadOS or iOS moves the pointer to absolute positions.
3. **Control service from a second central**: the test tool on a Mac or
   Linux computer connects while the phone is connected, bonds, claims and
   sends input that lands on the phone.
4. **Acceleration**: measure gain against step size (1, 2, 4, 8, 16, 32
   counts) and interval (15, 30 ms) at the default tracking speed and at the
   slowest; find the largest linear step.
5. **Shortcuts**: every row of the table above, on iPhone and on iPad.
6. **Pointer in the broadcast**: does a ReplayKit broadcast show the
   AssistiveTouch pointer?
7. **Security**: a second phone cannot pair outside pairing mode; a bonded
   but unclaimed device gets "not authorised"; factory reset works.
8. **Latency**: ping round trip from the tool, and key-to-screen time with a
   high-speed camera or screen recording.
9. **Power**: current while connected and idle, with a USB meter.

## After the prototype

### iOS app

- **Where the input is**: the broadcast extension runs the host core and
  receives the viewer's input, so it talks to the dongle itself through
  CoreBluetooth (`CBCentralManager` in the extension; **verify** that
  CoreBluetooth works in a broadcast upload extension and within its 50 MB
  memory limit; it is a small framework). The main app is not running while
  another app is in front, so routing through it would need it to stay
  awake, which iOS does not allow for this purpose.
- **Finding the dongle**: `retrieveConnectedPeripherals(withServices:
  [controlService])` returns the dongle the system already holds; connect to
  it, discover the control service, subscribe to **event**, run hello and
  auth.
- **Setup** happens in the main app: a "Add a RemoHop dongle" screen that
  puts the dongle in pairing mode (the owner presses the button), asks iOS to
  pair (Settings, Bluetooth, or the pairing prompt that CoreBluetooth
  triggers on the first encrypted access), claims with a fresh key, stores
  the key in the app group keychain, and walks through AssistiveTouch, the
  extra-button mapping and the hardware keyboard layout.
- **Background modes**: the main app needs `bluetooth-central` only if it
  should hold the dongle while in the background, which this design does not
  need. `NSBluetoothAlwaysUsageDescription` goes in both the app's and the
  extension's Info.plist.
- **Capability**: the host's Hello gains a field that says input is
  available through a dongle, so the console offers control and its Home and
  App Switcher buttons only then.
- **Pointer**: the extension converts the session's absolute positions to
  **move to** with the screen size in points, keeps only the latest one
  while it waits for credit, sets "precise" before a button goes down, and,
  if [closed loop](#closed-loop) is possible, corrects from the frame.

### Productisation

- **Hardware**: a custom board with an ESP32-C3 or nRF52840 module (already
  certified modules avoid most radio certification), a USB-C plug and a
  recessed button, in a small enclosure. Optional battery only with the
  nRF52840.
- **Certification**: FCC, CE and the Bluetooth SIG listing (required to use
  the Bluetooth name), and Apple's MFi is **not** needed for a BLE HID
  device.
- **USB vendor and product ID** of our own for the PnP ID.
- **Security**: flash encryption and secure boot on, per-device keys from
  the factory, passkey or OOB pairing with a code printed on the device.
- **Firmware updates**: over BLE from the app (signed images, two slots), so
  owners never need a cable.
- **Wired mode**: the ESP32-S3 or nRF52840 as a USB HID device for computers
  without Bluetooth, configured over the same control protocol from the app
  over BLE.

## What is not covered

- BIOS and pre-boot control (needs video capture: an IP-KVM).
- Touch gestures beyond what AssistiveTouch offers for a pointer (pinch,
  multi-finger swipes): AssistiveTouch has menu items for some; the
  absolute-pointer experiment may open more on iPadOS.
- Typing non-ASCII text through the dongle.
- Wi-Fi or any network code in the firmware.
