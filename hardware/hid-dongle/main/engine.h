// The engine turns frames from the app into HID reports and replies. It
// holds the keyboard and mouse state and each connection's authorisation.
// It has no ESP-IDF dependency: the platform gives it callbacks for
// sending reports and events, randomness and storing the key, so test/
// runs it on a computer.
#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "pointer.h"
#include "proto.h"

// Report IDs of the HID report map (hid_desc.c).
enum {
    RHD_REPORT_KEYBOARD = 1,
    RHD_REPORT_MOUSE = 2,
    RHD_REPORT_CONSUMER = 3,
    RHD_REPORT_GLOBE = 4,
    RHD_REPORT_ABSOLUTE = 5,
};

#define RHD_KEYBOARD_REPORT_LEN 8
#define RHD_MOUSE_REPORT_LEN 5
#define RHD_CONSUMER_REPORT_LEN 2
#define RHD_GLOBE_REPORT_LEN 1
#define RHD_ABSOLUTE_REPORT_LEN 5

// Pause after a keyboard, consumer or button report, in ms.
#define RHD_KEY_GAP_MS 8

typedef struct {
    void *ctx;
    // report sends one input report and then waits gap_ms before the next.
    void (*report)(void *ctx, uint8_t id, const uint8_t *data, size_t len, uint32_t gap_ms);
    // event sends one event frame to the connection whose frame is being
    // handled.
    void (*event)(void *ctx, const uint8_t *frame, size_t len);
    // random fills buf with cryptographically random bytes.
    void (*random)(void *ctx, uint8_t *buf, size_t len);
    // store_key saves the claimed key; 0 on success.
    int (*store_key)(void *ctx, const uint8_t key[RHD_KEY_LEN]);
} rhd_engine_io;

typedef struct {
    bool authorised;
    bool challenged;
    uint8_t dongle_nonce[RHD_NONCE_LEN];
    uint8_t app_nonce[RHD_NONCE_LEN];
} rhd_conn;

typedef struct {
    rhd_engine_io io;
    bool have_key;
    uint8_t key[RHD_KEY_LEN];
    bool pairing_mode; // set by the platform
    bool globe;        // the build has the Globe report
    bool absolute;     // the build has the absolute pointer report
    uint8_t fw_major, fw_minor;
    uint8_t mods;
    uint8_t keys[6];
    uint8_t buttons;
    uint16_t event_seq;
    rhd_pointer pointer;
} rhd_engine;

void rhd_engine_init(rhd_engine *e, const rhd_engine_io *io);
void rhd_conn_init(rhd_conn *c);

// rhd_engine_frame handles one frame from the app on connection c. It
// returns 0 when the frame was a valid frame (even if some records in it
// were refused, which error events report), or the frame-level error.
int rhd_engine_frame(rhd_engine *e, rhd_conn *c, const uint8_t *buf, size_t len);

// rhd_engine_release_all releases every key and button, for example when
// the connection that sent them goes away.
void rhd_engine_release_all(rhd_engine *e);

// rhd_engine_event builds and sends a one-record event frame.
void rhd_engine_event(rhd_engine *e, uint8_t type, const uint8_t *data, uint8_t len);

// rhd_engine_ack sends an ack for the frame seq with the given credits.
void rhd_engine_ack(rhd_engine *e, uint16_t seq, uint8_t credits);

// rhd_engine_error sends an error event.
void rhd_engine_error(rhd_engine *e, uint16_t seq, uint8_t index, uint8_t code);
