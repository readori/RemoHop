#include "proto.h"

#include <stdarg.h>
#include <stdio.h>
#include <string.h>

int rhd_frame_open(rhd_reader *r, const uint8_t *buf, size_t len)
{
    memset(r, 0, sizeof(*r));
    if (len < RHD_HEADER_LEN) {
        return RHD_ERR_FRAME;
    }
    if (buf[0] != RHD_VERSION) {
        return RHD_ERR_VERSION;
    }
    r->seq = rhd_u16(buf + 1);
    r->p = buf + RHD_HEADER_LEN;
    r->n = len - RHD_HEADER_LEN;
    return 0;
}

int rhd_frame_next(rhd_reader *r, rhd_record *rec)
{
    if (r->n == 0) {
        return 0;
    }
    if (r->n < 2 || (size_t)r->p[1] + 2 > r->n) {
        r->n = 0;
        return -RHD_ERR_FRAME;
    }
    rec->type = r->p[0];
    rec->len = r->p[1];
    rec->data = r->p + 2;
    r->p += 2 + rec->len;
    r->n -= 2 + (size_t)rec->len;
    r->index++;
    return 1;
}

static bool text_ok(const uint8_t *p, size_t n)
{
    for (size_t i = 0; i < n; i++) {
        uint8_t c = p[i];
        if (!((c >= 0x20 && c <= 0x7e) || c == '\n' || c == '\t')) {
            return false;
        }
    }
    return true;
}

static bool pointer_config_ok(const uint8_t *d)
{
    uint16_t w = rhd_u16(d), h = rhd_u16(d + 2);
    uint16_t gx = rhd_u16(d + 4), gy = rhd_u16(d + 6);
    uint8_t step = d[8], interval = d[9];
    uint16_t home = rhd_u16(d + 10);
    return w > 0 && h > 0 && gx > 0 && gy > 0 && step >= 1 && step <= 127 &&
           interval >= 1 && interval <= 100 && home > 0;
}

int rhd_record_check(const rhd_record *rec)
{
    const uint8_t *d = rec->data;
    uint8_t n = rec->len;
    bool ok;
    switch (rec->type) {
    case RHD_HELLO:
    case RHD_AUTH:
    case RHD_CLAIM:
        ok = n == 16;
        break;
    case RHD_PING:
        ok = n <= RHD_PING_MAX;
        break;
    case RHD_KEY:
        ok = n == 2 && d[0] != 0 && d[1] <= 1;
        break;
    case RHD_CONSUMER:
        ok = n == 3 && rhd_u16(d) != 0 && d[2] <= 1;
        break;
    case RHD_RELEASE_ALL:
        ok = n == 0;
        break;
    case RHD_TEXT:
        ok = n >= 1 && n <= RHD_TEXT_MAX && text_ok(d, n);
        break;
    case RHD_CHORD:
        ok = n == 2 && d[1] != 0;
        break;
    case RHD_GLOBE:
        ok = n == 1 && d[0] <= 1;
        break;
    case RHD_MOVE:
        ok = n == 4;
        break;
    case RHD_BUTTONS:
        ok = n == 1 && d[0] <= 0x1f;
        break;
    case RHD_WHEEL:
        ok = n == 2;
        break;
    case RHD_HOME:
        ok = n == 1 && d[0] <= 3;
        break;
    case RHD_MOVE_TO:
        ok = n == 5 && d[4] <= 3;
        break;
    case RHD_ABSOLUTE:
        ok = n == 5 && d[4] <= 0x1f;
        break;
    case RHD_POINTER_CONFIG:
        ok = n == RHD_POINTER_CONFIG_LEN && pointer_config_ok(d);
        break;
    default:
        return RHD_ERR_UNSUPPORTED;
    }
    return ok ? 0 : RHD_ERR_RECORD;
}

static bool event_ok(const rhd_record *rec)
{
    switch (rec->type) {
    case RHD_EV_CHALLENGE:
        return rec->len == 21;
    case RHD_EV_AUTH_RESULT:
        return (rec->len == 1 && rec->data[0] == 0) || (rec->len == 17 && rec->data[0] == 1);
    case RHD_EV_ACK:
        return rec->len == 3;
    case RHD_EV_ERROR:
        return rec->len == 4;
    case RHD_EV_PONG:
        return rec->len <= RHD_PING_MAX;
    case RHD_EV_CLAIM_RESULT:
        return rec->len == 1 && rec->data[0] <= 1;
    }
    return false;
}

void rhd_writer_init(rhd_writer *w, uint8_t *buf, size_t cap, uint16_t seq)
{
    w->buf = buf;
    w->cap = cap;
    w->len = 0;
    w->overflow = cap < RHD_HEADER_LEN;
    if (!w->overflow) {
        buf[0] = RHD_VERSION;
        rhd_put_u16(buf + 1, seq);
        w->len = RHD_HEADER_LEN;
    }
}

void rhd_writer_record(rhd_writer *w, uint8_t type, const uint8_t *data, uint8_t len)
{
    if (w->overflow || w->len + 2 + (size_t)len > w->cap) {
        w->overflow = true;
        return;
    }
    w->buf[w->len++] = type;
    w->buf[w->len++] = len;
    if (len > 0) {
        memcpy(w->buf + w->len, data, len);
    }
    w->len += len;
}

// out is a small bounded string builder.
typedef struct {
    char *s;
    size_t cap;
    size_t len;
} out_t;

static void outf(out_t *o, const char *fmt, ...)
{
    if (o->len + 1 >= o->cap) {
        return;
    }
    va_list ap;
    va_start(ap, fmt);
    int n = vsnprintf(o->s + o->len, o->cap - o->len, fmt, ap);
    va_end(ap);
    if (n < 0) {
        return;
    }
    o->len += (size_t)n;
    if (o->len >= o->cap) {
        o->len = o->cap - 1;
    }
}

static void outhex(out_t *o, const uint8_t *p, size_t n)
{
    for (size_t i = 0; i < n; i++) {
        outf(o, "%02x", p[i]);
    }
}

static void describe_record(out_t *o, const rhd_record *r)
{
    const uint8_t *d = r->data;
    bool valid = (r->type & 0x80) ? event_ok(r) : rhd_record_check(r) == 0;
    bool known = (r->type & 0x80) ? (r->type >= RHD_EV_CHALLENGE && r->type <= RHD_EV_CLAIM_RESULT)
                                  : rhd_record_check(r) != RHD_ERR_UNSUPPORTED;
    if (!known) {
        outf(o, "unknown type=0x%02x data=", r->type);
        outhex(o, d, r->len);
        return;
    }
    if (!valid) {
        outf(o, "bad type=0x%02x data=", r->type);
        outhex(o, d, r->len);
        return;
    }
    switch (r->type) {
    case RHD_HELLO:
        outf(o, "hello nonce=");
        outhex(o, d, 16);
        break;
    case RHD_AUTH:
        outf(o, "auth proof=");
        outhex(o, d, 16);
        break;
    case RHD_CLAIM:
        outf(o, "claim key=");
        outhex(o, d, 16);
        break;
    case RHD_PING:
        outf(o, "ping data=");
        outhex(o, d, r->len);
        break;
    case RHD_KEY:
        outf(o, "key usage=0x%02x down=%u", d[0], d[1]);
        break;
    case RHD_CONSUMER:
        outf(o, "consumer usage=0x%04x down=%u", rhd_u16(d), d[2]);
        break;
    case RHD_RELEASE_ALL:
        outf(o, "release_all");
        break;
    case RHD_TEXT:
        outf(o, "text \"");
        for (size_t i = 0; i < r->len; i++) {
            switch (d[i]) {
            case '"':
                outf(o, "\\\"");
                break;
            case '\\':
                outf(o, "\\\\");
                break;
            case '\n':
                outf(o, "\\n");
                break;
            case '\t':
                outf(o, "\\t");
                break;
            default:
                outf(o, "%c", d[i]);
            }
        }
        outf(o, "\"");
        break;
    case RHD_CHORD:
        outf(o, "chord mods=0x%02x usage=0x%02x", d[0], d[1]);
        break;
    case RHD_GLOBE:
        outf(o, "globe down=%u", d[0]);
        break;
    case RHD_MOVE:
        outf(o, "move dx=%d dy=%d", rhd_i16(d), rhd_i16(d + 2));
        break;
    case RHD_BUTTONS:
        outf(o, "buttons mask=0x%02x", d[0]);
        break;
    case RHD_WHEEL:
        outf(o, "wheel v=%d h=%d", (int8_t)d[0], (int8_t)d[1]);
        break;
    case RHD_HOME:
        outf(o, "home corner=%u", d[0]);
        break;
    case RHD_MOVE_TO:
        outf(o, "move_to x=%u y=%u flags=0x%02x", rhd_u16(d), rhd_u16(d + 2), d[4]);
        break;
    case RHD_ABSOLUTE:
        outf(o, "absolute x=%u y=%u buttons=0x%02x", rhd_u16(d), rhd_u16(d + 2), d[4]);
        break;
    case RHD_POINTER_CONFIG:
        outf(o, "pointer_config w=%u h=%u gx=%u gy=%u step=%u interval=%u home=%u tol=%u err=%u",
             rhd_u16(d), rhd_u16(d + 2), rhd_u16(d + 4), rhd_u16(d + 6), d[8], d[9],
             rhd_u16(d + 10), d[12], d[13]);
        break;
    case RHD_EV_CHALLENGE:
        outf(o, "challenge nonce=");
        outhex(o, d, 16);
        outf(o, " fw=%u.%u features=0x%04x state=0x%02x", d[16], d[17], rhd_u16(d + 18), d[20]);
        break;
    case RHD_EV_AUTH_RESULT:
        if (d[0]) {
            outf(o, "auth_result ok=1 proof=");
            outhex(o, d + 1, 16);
        } else {
            outf(o, "auth_result ok=0");
        }
        break;
    case RHD_EV_ACK:
        outf(o, "ack seq=%u credits=%u", rhd_u16(d), d[2]);
        break;
    case RHD_EV_ERROR:
        outf(o, "error seq=%u index=%u code=%u", rhd_u16(d), d[2], d[3]);
        break;
    case RHD_EV_PONG:
        outf(o, "pong data=");
        outhex(o, d, r->len);
        break;
    case RHD_EV_CLAIM_RESULT:
        outf(o, "claim_result ok=%u", d[0]);
        break;
    }
}

size_t rhd_describe(const uint8_t *buf, size_t len, char *s, size_t cap)
{
    out_t o = {s, cap, 0};
    if (cap == 0) {
        return 0;
    }
    s[0] = 0;
    rhd_reader r;
    int err = rhd_frame_open(&r, buf, len);
    if (err == RHD_ERR_FRAME) {
        outf(&o, "!frame");
        return o.len;
    }
    if (err == RHD_ERR_VERSION) {
        outf(&o, "!version");
        return o.len;
    }
    outf(&o, "v1 seq=%u", r.seq);
    rhd_record rec;
    int got;
    while ((got = rhd_frame_next(&r, &rec)) == 1) {
        outf(&o, "; ");
        describe_record(&o, &rec);
    }
    if (got < 0) {
        outf(&o, "; !truncated");
    }
    return o.len;
}
