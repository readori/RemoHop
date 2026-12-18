# RemoHop HID dongle (prototype firmware)

A Bluetooth LE keyboard and mouse that the RemoHop app drives, so that a
RemoHop viewer can control an iPhone or iPad whose screen is shared. The
design, its reasons and what still has to be verified on real devices are in
[docs/design/hid-dongle.md](../../docs/design/hid-dongle.md).

Status: a prototype. It builds in CI and its portable parts are tested on a
computer, but it has not yet run on a real board with a real phone.

## What you need

- A **Seeed Studio XIAO ESP32S3** (recommended) or an Espressif
  ESP32-S3-DevKitC-1. See "Bill of materials" in the design note. The
  ESP32-C3 also works (`idf.py set-target esp32c3`).
- A USB-C **data** cable.
- Attach the XIAO's antenna before powering it.

## Build

With ESP-IDF v5.4 installed ([Espressif's
guide](https://docs.espressif.com/projects/esp-idf/en/v5.4.2/esp32s3/get-started/)):

```sh
cd hardware/hid-dongle
. $IDF_PATH/export.sh
idf.py set-target esp32s3
idf.py build
```

Or without installing anything but Docker, in the same container CI uses:

```sh
cd hardware/hid-dongle
docker run --rm -v "$PWD:/project" -w /project espressif/idf:v5.4.2 \
  sh -c 'idf.py set-target esp32s3 && idf.py build'
```

Options are under "RemoHop dongle" in `idf.py menuconfig`:

| Option | Default | What it does |
|---|---|---|
| `REMOHOP_BUTTON_GPIO` | 0 (BOOT) | the pairing and reset button |
| `REMOHOP_LED_GPIO` | 21 on the ESP32-S3 (the XIAO's LED), otherwise none | blinks in pairing mode; -1 for none |
| `REMOHOP_LED_ACTIVE_LOW` | yes | the XIAO's LED lights on low |
| `REMOHOP_GLOBE_KEY` | yes | the Globe (fn) key report |
| `REMOHOP_ABS_POINTER` | no | experimental absolute pointer report |
| `REMOHOP_DEV_OPEN_CONTROL` | no | development only: control service without link encryption |

After changing the report options, forget the dongle on the phone and pair
it again: hosts cache the HID report map.

## Flash

Plug the board in. The XIAO ESP32S3 shows up as a USB serial port
(`/dev/ttyACM0` on Linux, `/dev/cu.usbmodem…` on macOS).

```sh
idf.py -p /dev/ttyACM0 flash monitor
```

If the port does not appear or flashing fails, hold the BOOT button while
plugging the board in, then flash again. With only Docker, flash the build
from the host with esptool (`pip install esptool`):

```sh
cd build
python -m esptool --chip esp32s3 -p /dev/ttyACM0 -b 460800 write_flash @flash_args
```

`idf.py monitor` (or any serial terminal at 115200 baud) shows the log:
connections, bonds, the MTU and the connection interval iOS grants.

## The button and the LED

- **No bonds yet** (first boot, after a reset): pairing mode until something
  bonds; the LED blinks.
- **Short press** (0.1 to 5 s): pairing mode for 2 minutes. Each new bond
  made in pairing mode restarts the 2 minutes, so the key can be claimed and
  a second device can pair right after.
- **Hold 10 s**: factory reset. The LED stays on after 5 s, flashes, and the
  dongle restarts with no bonds and no key. Also forget the dongle on every
  phone and computer it was paired with.

## First test with an iPhone

1. Flash the dongle. Its LED blinks: pairing mode.
2. On the iPhone: Settings, Accessibility, Touch, AssistiveTouch: on (the
   pointer needs it; an iPad needs nothing).
3. Settings, Bluetooth: tap **RemoHop XXXX** and pair. Open Notes: the
   dongle is now a keyboard and a mouse, but nothing drives it yet.
4. On a Mac or a Linux computer next to it, build the test tool:

   ```sh
   cd tools/hiddongle
   go build ./cmd/hiddongle
   ```

5. Still within the pairing window (press the button again if it closed),
   give the dongle a key. The computer bonds with the dongle on the way
   (macOS asks to allow the connection; on Linux, see below):

   ```sh
   ./hiddongle claim
   ```

   The key goes to `~/.config/remohop/hid-dongle.key` on Linux and
   `~/Library/Application Support/remohop/hid-dongle.key` on macOS (`-key`
   to choose). Keep it private: it is what lets a computer type on the
   phone.

6. Drive the phone:

   ```sh
   ./hiddongle info                     # version, features, state
   ./hiddongle demo                     # Home, Spotlight, typing, Home
   ./hiddongle type "Hello from RemoHop"
   ./hiddongle key cmd+h cmd+space esc  # keyboard shortcuts
   ./hiddongle button home              # consumer AC Home
   ./hiddongle tap 0.5 0.5              # home, step to the middle, click
   ./hiddongle -v moveto 0.9 0.1        # -v prints every frame
   ./hiddongle ping 20                  # round trips through the dongle
   ```

   `./hiddongle -h` lists every command. The computer is bonded too, but the
   dongle sends its keys and pointer to the phone, not back to the computer
   that sends the commands (see "HID reports and several peers" in the
   design note).

### Calibrating the pointer

```sh
./hiddongle -step 8 -interval 15 -counts 200 calibrate
```

homes the pointer to the top left corner and moves it 200 counts right and
down, 8 per report every 15 ms. Take a screenshot on the phone, find the
pointer, divide its pixel position by the screen's scale (3 on most current
iPhones), and enter it. The tool prints the gain; then
`./hiddongle -gain G -step 8 screen 393 852` (with the phone's size in
points) sets it until the dongle restarts. Repeat with other steps (1, 2, 4, 16, 32)
to find where acceleration starts: that is item 4 of the design note's
verification plan.

### Linux

The tool talks to BlueZ over D-Bus. Pair the dongle while it is in pairing
mode before the first `claim`:

```sh
bluetoothctl
[bluetooth]# scan on
[bluetooth]# pair XX:XX:XX:XX:XX:XX
[bluetooth]# trust XX:XX:XX:XX:XX:XX
```

If BlueZ refuses to pair, a development build with
`REMOHOP_DEV_OPEN_CONTROL` lets the tool work without bonding (the key is
still required). Never use that build with a phone you care about: typed
text crosses the air unencrypted.

### macOS

Give the terminal Bluetooth access (System Settings, Privacy & Security,
Bluetooth). macOS attaches the bonded dongle as its own keyboard and mouse;
that is harmless, since the dongle sends nothing to the computer that drives
it while a phone is connected.

## Host tests

The protocol, key mapping, pointer maths, authentication and the engine are
plain C with no ESP-IDF dependency. They are tested on any computer:

```sh
make -C hardware/hid-dongle/test
```

The C tests and the Go package `tools/hiddongle/proto` both check the shared
vectors in [spec/vectors.txt](spec/vectors.txt) and
[spec/auth_vectors.txt](spec/auth_vectors.txt);
[spec/keycodes.json](spec/keycodes.json) is the DOM-code-to-HID table for
the iOS app, generated and checked by `tools/hiddongle/hidkey`.

## Files

| File | |
|---|---|
| `main/main.c` | start-up, frame queue and worker, button, LED, key storage |
| `main/ble.c` | NimBLE: GATT services, advertising, pairing policy, sending reports |
| `main/engine.c` | frames to HID reports and replies (portable) |
| `main/proto.c` | frame decoding and the canonical description (portable) |
| `main/pointer.c` | home, step and dead reckoning (portable) |
| `main/keymap.c` | ASCII to keyboard usages (portable) |
| `main/auth.c`, `main/sha256.c` | challenge and response, HMAC-SHA256 (portable) |
| `main/hid_desc.c` | the HID report map |
| `test/` | host tests |
| `spec/` | shared test vectors and the key table |
| `ci/sdkconfig.options` | the CI build with every option switched |
