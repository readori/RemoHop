#include "engine.h"

#include <string.h>

#include "auth.h"
#include "keymap.h"

void rhd_engine_init(rhd_engine *e, const rhd_engine_io *io)
{
    memset(e, 0, sizeof(*e));
    e->io = *io;
    rhd_pointer_init(&e->pointer);
}

void rhd_conn_init(rhd_conn *c)
{
    memset(c, 0, sizeof(*c));
}

void rhd_engine_event(rhd_engine *e, uint8_t type, const uint8_t *data, uint8_t len)
{
    uint8_t buf[RHD_HEADER_LEN + 2 + 64];
    rhd_writer w;
    rhd_writer_init(&w, buf, sizeof(buf), e->event_seq++);
    rhd_writer_record(&w, type, data, len);
    if (!w.overflow) {
        e->io.event(e->io.ctx, buf, w.len);
    }
}

void rhd_engine_ack(rhd_engine *e, uint16_t seq, uint8_t credits)
{
    uint8_t d[3];
    rhd_put_u16(d, seq);
    d[2] = credits;
    rhd_engine_event(e, RHD_EV_ACK, d, sizeof(d));
}

void rhd_engine_error(rhd_engine *e, uint16_t seq, uint8_t index, uint8_t code)
{
    uint8_t d[4];
    rhd_put_u16(d, seq);
    d[2] = index;
    d[3] = code;
    rhd_engine_event(e, RHD_EV_ERROR, d, sizeof(d));
}

// Reports.

static void send_keyboard(rhd_engine *e, uint8_t mods, const uint8_t keys[6])
{
    uint8_t r[RHD_KEYBOARD_REPORT_LEN] = {mods, 0};
    memcpy(r + 2, keys, 6);
    e->io.report(e->io.ctx, RHD_REPORT_KEYBOARD, r, sizeof(r), RHD_KEY_GAP_MS);
}

static void send_held(rhd_engine *e)
{
    send_keyboard(e, e->mods, e->keys);
}

static void send_mouse(rhd_engine *e, int8_t dx, int8_t dy, int8_t wheel, int8_t pan, uint32_t gap)
{
    uint8_t r[RHD_MOUSE_REPORT_LEN] = {e->buttons, (uint8_t)dx, (uint8_t)dy, (uint8_t)wheel, (uint8_t)pan};
    e->io.report(e->io.ctx, RHD_REPORT_MOUSE, r, sizeof(r), gap);
}

static void step(void *ctx, int8_t dx, int8_t dy)
{
    rhd_engine *e = ctx;
    send_mouse(e, dx, dy, 0, 0, e->pointer.cfg.interval_ms);
}

static void key(rhd_engine *e, uint8_t usage, bool down)
{
    if (usage >= RHD_USAGE_FIRST_MOD && usage <= RHD_USAGE_LAST_MOD) {
        uint8_t bit = (uint8_t)(1u << (usage - RHD_USAGE_FIRST_MOD));
        e->mods = down ? (e->mods | bit) : (e->mods & ~bit);
        send_held(e);
        return;
    }
    int at = -1, free_slot = -1;
    for (int i = 0; i < 6; i++) {
        if (e->keys[i] == usage) {
            at = i;
        }
        if (e->keys[i] == 0 && free_slot < 0) {
            free_slot = i;
        }
    }
    if (down) {
        if (at >= 0) {
            return; // already down (auto-repeat from the viewer)
        }
        if (free_slot < 0) {
            return; // a seventh key: ignored, like a 6-key-rollover keyboard
        }
        e->keys[free_slot] = usage;
    } else {
        if (at < 0) {
            return;
        }
        e->keys[at] = 0;
    }
    send_held(e);
}

static void type_text(rhd_engine *e, const uint8_t *s, uint8_t n)
{
    static const uint8_t none[6] = {0};
    uint8_t prev = 0;
    for (uint8_t i = 0; i < n; i++) {
        uint8_t usage;
        bool shift;
        if (!rhd_ascii_key(s[i], &usage, &shift)) {
            continue;
        }
        uint8_t mods = shift ? RHD_MOD_LSHIFT : 0;
        uint8_t keys[6] = {usage};
        // The same key twice in a row needs a report without it in
        // between, or the host sees one long press.
        if (usage == prev) {
            send_keyboard(e, mods, none);
        }
        send_keyboard(e, mods, keys);
        prev = usage;
    }
    send_held(e);
}

static void chord(rhd_engine *e, uint8_t mods, uint8_t usage)
{
    static const uint8_t none[6] = {0};
    uint8_t keys[6] = {usage};
    send_keyboard(e, mods, none);
    send_keyboard(e, mods, keys);
    send_keyboard(e, mods, none);
    send_held(e);
}

void rhd_engine_release_all(rhd_engine *e)
{
    uint8_t zero[RHD_CONSUMER_REPORT_LEN] = {0};
    e->mods = 0;
    memset(e->keys, 0, sizeof(e->keys));
    send_held(e);
    e->io.report(e->io.ctx, RHD_REPORT_CONSUMER, zero, sizeof(zero), RHD_KEY_GAP_MS);
    if (e->globe) {
        e->io.report(e->io.ctx, RHD_REPORT_GLOBE, zero, RHD_GLOBE_REPORT_LEN, RHD_KEY_GAP_MS);
    }
    e->buttons = 0;
    send_mouse(e, 0, 0, 0, 0, RHD_KEY_GAP_MS);
}

// Session records.

static void hello(rhd_engine *e, rhd_conn *c, const uint8_t *nonce)
{
    memcpy(c->app_nonce, nonce, RHD_NONCE_LEN);
    e->io.random(e->io.ctx, c->dongle_nonce, RHD_NONCE_LEN);
    c->challenged = true;
    c->authorised = false;
    uint8_t d[21];
    memcpy(d, c->dongle_nonce, RHD_NONCE_LEN);
    d[16] = e->fw_major;
    d[17] = e->fw_minor;
    uint16_t features = (e->globe ? RHD_FEATURE_GLOBE : 0) | (e->absolute ? RHD_FEATURE_ABSOLUTE : 0);
    rhd_put_u16(d + 18, features);
    d[20] = (e->pairing_mode ? RHD_STATE_PAIRING : 0) | (e->have_key ? RHD_STATE_CLAIMED : 0);
    rhd_engine_event(e, RHD_EV_CHALLENGE, d, sizeof(d));
}

static void auth(rhd_engine *e, rhd_conn *c, const uint8_t *proof)
{
    uint8_t want[RHD_PROOF_LEN];
    bool ok = false;
    if (c->challenged && e->have_key) {
        rhd_auth_app_proof(e->key, c->dongle_nonce, c->app_nonce, want);
        ok = rhd_equal(want, proof, RHD_PROOF_LEN);
    }
    // A challenge is good for one attempt.
    c->challenged = false;
    c->authorised = ok;
    if (!ok) {
        uint8_t no = 0;
        rhd_engine_event(e, RHD_EV_AUTH_RESULT, &no, 1);
        return;
    }
    uint8_t d[1 + RHD_PROOF_LEN] = {1};
    rhd_auth_dongle_proof(e->key, c->dongle_nonce, c->app_nonce, d + 1);
    rhd_engine_event(e, RHD_EV_AUTH_RESULT, d, sizeof(d));
}

static int claim(rhd_engine *e, const uint8_t *key)
{
    if (!e->pairing_mode) {
        return RHD_ERR_NOT_PAIRING;
    }
    uint8_t ok = e->io.store_key(e->io.ctx, key) == 0;
    if (ok) {
        memcpy(e->key, key, RHD_KEY_LEN);
        e->have_key = true;
    }
    rhd_engine_event(e, RHD_EV_CLAIM_RESULT, &ok, 1);
    return 0;
}

// input handles one validated record that needs authorisation.
static int input(rhd_engine *e, const rhd_record *r)
{
    const uint8_t *d = r->data;
    switch (r->type) {
    case RHD_KEY:
        key(e, d[0], d[1]);
        break;
    case RHD_CONSUMER: {
        uint8_t rep[RHD_CONSUMER_REPORT_LEN] = {0};
        if (d[2]) {
            memcpy(rep, d, 2);
        }
        e->io.report(e->io.ctx, RHD_REPORT_CONSUMER, rep, sizeof(rep), RHD_KEY_GAP_MS);
        break;
    }
    case RHD_RELEASE_ALL:
        rhd_engine_release_all(e);
        break;
    case RHD_TEXT:
        type_text(e, d, r->len);
        break;
    case RHD_CHORD:
        chord(e, d[0], d[1]);
        break;
    case RHD_GLOBE:
        if (!e->globe) {
            return RHD_ERR_UNSUPPORTED;
        }
        e->io.report(e->io.ctx, RHD_REPORT_GLOBE, d, RHD_GLOBE_REPORT_LEN, RHD_KEY_GAP_MS);
        break;
    case RHD_MOVE:
        rhd_pointer_raw(&e->pointer, rhd_i16(d), rhd_i16(d + 2), step, e);
        break;
    case RHD_BUTTONS:
        e->buttons = d[0];
        send_mouse(e, 0, 0, 0, 0, RHD_KEY_GAP_MS);
        break;
    case RHD_WHEEL:
        send_mouse(e, 0, 0, (int8_t)-(int8_t)d[0], (int8_t)d[1], RHD_KEY_GAP_MS);
        break;
    case RHD_HOME:
        rhd_pointer_home(&e->pointer, d[0], step, e);
        break;
    case RHD_MOVE_TO:
        rhd_pointer_move_to(&e->pointer, rhd_u16(d), rhd_u16(d + 2), d[4], step, e);
        break;
    case RHD_ABSOLUTE: {
        if (!e->absolute) {
            return RHD_ERR_UNSUPPORTED;
        }
        uint8_t rep[RHD_ABSOLUTE_REPORT_LEN] = {d[4]};
        // 0..65535 on the wire, 0..32767 in the report.
        rhd_put_u16(rep + 1, rhd_u16(d) >> 1);
        rhd_put_u16(rep + 3, rhd_u16(d + 2) >> 1);
        e->io.report(e->io.ctx, RHD_REPORT_ABSOLUTE, rep, sizeof(rep), RHD_KEY_GAP_MS);
        break;
    }
    case RHD_POINTER_CONFIG: {
        rhd_pointer_config cfg;
        rhd_pointer_config_decode(d, &cfg);
        rhd_pointer_set_config(&e->pointer, &cfg);
        break;
    }
    }
    return 0;
}

int rhd_engine_frame(rhd_engine *e, rhd_conn *c, const uint8_t *buf, size_t len)
{
    rhd_reader r;
    int err = rhd_frame_open(&r, buf, len);
    if (err) {
        uint16_t seq = len >= RHD_HEADER_LEN ? rhd_u16(buf + 1) : 0;
        rhd_engine_error(e, seq, 0, (uint8_t)err);
        return err;
    }
    rhd_record rec;
    int got;
    while ((got = rhd_frame_next(&r, &rec)) == 1) {
        uint8_t index = (uint8_t)(r.index - 1);
        int code = rhd_record_check(&rec);
        if (code == 0) {
            switch (rec.type) {
            case RHD_HELLO:
                hello(e, c, rec.data);
                break;
            case RHD_AUTH:
                auth(e, c, rec.data);
                break;
            case RHD_CLAIM:
                code = claim(e, rec.data);
                break;
            case RHD_PING:
                rhd_engine_event(e, RHD_EV_PONG, rec.data, rec.len);
                break;
            default:
                if (!c->authorised) {
                    // Refuse the rest of the frame: later records may
                    // depend on this one (a key up after a key down).
                    rhd_engine_error(e, r.seq, index, RHD_ERR_NOT_AUTHORISED);
                    return 0;
                }
                code = input(e, &rec);
            }
        }
        if (code) {
            rhd_engine_error(e, r.seq, index, (uint8_t)code);
        }
    }
    if (got < 0) {
        rhd_engine_error(e, r.seq, r.index, RHD_ERR_FRAME);
    }
    return 0;
}
