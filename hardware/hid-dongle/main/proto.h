// The control protocol between the RemoHop app and the dongle: frames of
// records, as described in docs/design/hid-dongle.md ("Control protocol").
// Plain C with no ESP-IDF dependency, so that test/ builds it on any
// computer and checks it against spec/vectors.txt.
#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#define RHD_VERSION 1
#define RHD_HEADER_LEN 3
// The largest frame the dongle takes: an ATT MTU of 247 minus 3.
#define RHD_MAX_FRAME 244

// Record types from the app.
enum {
    RHD_HELLO = 0x01,
    RHD_AUTH = 0x02,
    RHD_CLAIM = 0x03,
    RHD_PING = 0x04,
    RHD_KEY = 0x10,
    RHD_CONSUMER = 0x11,
    RHD_RELEASE_ALL = 0x12,
    RHD_TEXT = 0x13,
    RHD_CHORD = 0x14,
    RHD_GLOBE = 0x15,
    RHD_MOVE = 0x20,
    RHD_BUTTONS = 0x21,
    RHD_WHEEL = 0x22,
    RHD_HOME = 0x23,
    RHD_MOVE_TO = 0x24,
    RHD_ABSOLUTE = 0x25,
    RHD_POINTER_CONFIG = 0x30,
};

// Record types from the dongle.
enum {
    RHD_EV_CHALLENGE = 0x81,
    RHD_EV_AUTH_RESULT = 0x82,
    RHD_EV_ACK = 0x83,
    RHD_EV_ERROR = 0x84,
    RHD_EV_PONG = 0x85,
    RHD_EV_CLAIM_RESULT = 0x86,
};

// Error codes, in error records and as return values.
enum {
    RHD_ERR_FRAME = 1,
    RHD_ERR_VERSION = 2,
    RHD_ERR_RECORD = 3,
    RHD_ERR_UNSUPPORTED = 4,
    RHD_ERR_NOT_AUTHORISED = 5,
    RHD_ERR_BUSY = 6,
    RHD_ERR_NOT_PAIRING = 7,
};

// move_to flags.
#define RHD_MOVE_TO_HOME 0x01
#define RHD_MOVE_TO_PRECISE 0x02

#define RHD_NONCE_LEN 16
#define RHD_KEY_LEN 16
#define RHD_PROOF_LEN 16
#define RHD_PING_MAX 32
#define RHD_TEXT_MAX 200
#define RHD_POINTER_CONFIG_LEN 14

// The challenge's state bits.
#define RHD_STATE_PAIRING 0x01
#define RHD_STATE_CLAIMED 0x02

// The challenge's feature bits.
#define RHD_FEATURE_GLOBE 0x0001
#define RHD_FEATURE_ABSOLUTE 0x0002

// The sequence number in the ack sent right after a successful auth:
// no frame completed yet.
#define RHD_SEQ_NONE 0xFFFF

typedef struct {
    uint8_t type;
    uint8_t len;
    const uint8_t *data;
} rhd_record;

typedef struct {
    uint16_t seq;
    const uint8_t *p;
    size_t n;
    uint8_t index; // of the next record
} rhd_reader;

// rhd_frame_open checks the header. It returns 0, RHD_ERR_FRAME (too short)
// or RHD_ERR_VERSION.
int rhd_frame_open(rhd_reader *r, const uint8_t *buf, size_t len);

// rhd_frame_next reads the next record: 1 when it read one, 0 at the end of
// the frame, -RHD_ERR_FRAME when a record runs past the end (the rest of the
// frame is then unusable).
int rhd_frame_next(rhd_reader *r, rhd_record *rec);

// rhd_record_check validates a record from the app: 0, RHD_ERR_RECORD (a
// known type with a wrong length or value) or RHD_ERR_UNSUPPORTED (an
// unknown type).
int rhd_record_check(const rhd_record *rec);

// Little-endian helpers.
static inline uint16_t rhd_u16(const uint8_t *p) { return (uint16_t)(p[0] | (p[1] << 8)); }
static inline int16_t rhd_i16(const uint8_t *p) { return (int16_t)rhd_u16(p); }
static inline void rhd_put_u16(uint8_t *p, uint16_t v)
{
    p[0] = (uint8_t)v;
    p[1] = (uint8_t)(v >> 8);
}

// rhd_writer builds a frame in a caller's buffer.
typedef struct {
    uint8_t *buf;
    size_t cap;
    size_t len;
    bool overflow;
} rhd_writer;

void rhd_writer_init(rhd_writer *w, uint8_t *buf, size_t cap, uint16_t seq);
void rhd_writer_record(rhd_writer *w, uint8_t type, const uint8_t *data, uint8_t len);

// rhd_describe writes the canonical text form of a frame (in either
// direction), the one spec/vectors.txt uses, into out. It returns the
// length written (truncated to cap - 1).
size_t rhd_describe(const uint8_t *buf, size_t len, char *out, size_t cap);
