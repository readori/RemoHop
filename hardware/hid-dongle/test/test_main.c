// Host tests for the dongle firmware's portable modules. Run with
// make -C hardware/hid-dongle/test.
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "auth.h"
#include "engine.h"
#include "hid_desc.h"
#include "keymap.h"
#include "pointer.h"
#include "proto.h"
#include "sha256.h"

static int failures;
static const char *spec_dir = "../spec";

static void fail(const char *fmt, ...)
{
    va_list ap;
    va_start(ap, fmt);
    fprintf(stderr, "FAIL: ");
    vfprintf(stderr, fmt, ap);
    fprintf(stderr, "\n");
    va_end(ap);
    failures++;
}

#define CHECK(cond, ...)       \
    do {                       \
        if (!(cond)) {         \
            fail(__VA_ARGS__); \
        }                      \
    } while (0)

static size_t unhex(const char *s, uint8_t *out, size_t cap)
{
    size_t n = 0;
    int half = -1;
    for (; *s; s++) {
        int v;
        if (*s >= '0' && *s <= '9') {
            v = *s - '0';
        } else if (*s >= 'a' && *s <= 'f') {
            v = *s - 'a' + 10;
        } else if (*s >= 'A' && *s <= 'F') {
            v = *s - 'A' + 10;
        } else {
            continue; // spaces
        }
        if (half < 0) {
            half = v;
        } else {
            if (n < cap) {
                out[n] = (uint8_t)(half << 4 | v);
            }
            n++;
            half = -1;
        }
    }
    return n;
}

static void tohex(const uint8_t *p, size_t n, char *out)
{
    for (size_t i = 0; i < n; i++) {
        sprintf(out + 2 * i, "%02x", p[i]);
    }
    out[2 * n] = 0;
}

// for_each_vector calls fn for each name|a|b line of a spec file.
static int for_each_vector(const char *file, void (*fn)(const char *name, char *a, char *b))
{
    char path[512];
    snprintf(path, sizeof(path), "%s/%s", spec_dir, file);
    FILE *f = fopen(path, "r");
    if (f == NULL) {
        fail("cannot open %s", path);
        return 0;
    }
    char line[2048];
    int count = 0;
    while (fgets(line, sizeof(line), f)) {
        line[strcspn(line, "\r\n")] = 0;
        if (line[0] == 0 || line[0] == '#') {
            continue;
        }
        char *a = strchr(line, '|');
        char *b = a ? strchr(a + 1, '|') : NULL;
        if (b == NULL) {
            fail("%s: malformed line %s", file, line);
            continue;
        }
        *a++ = 0;
        *b++ = 0;
        fn(line, a, b);
        count++;
    }
    fclose(f);
    return count;
}

// Frames.

static void frame_vector(const char *name, char *hex, char *want)
{
    uint8_t buf[512];
    size_t n = unhex(hex, buf, sizeof(buf));
    char got[2048];
    rhd_describe(buf, n, got, sizeof(got));
    CHECK(strcmp(got, want) == 0, "vector %s:\n  got  %s\n  want %s", name, got, want);
}

static void test_vectors(void)
{
    int n = for_each_vector("vectors.txt", frame_vector);
    CHECK(n > 40, "only %d frame vectors", n);
}

static void test_writer(void)
{
    uint8_t buf[8];
    rhd_writer w;
    rhd_writer_init(&w, buf, sizeof(buf), 0x0102);
    uint8_t d[2] = {0x04, 0x01};
    rhd_writer_record(&w, RHD_KEY, d, 2);
    CHECK(!w.overflow && w.len == 7, "writer length %zu", w.len);
    CHECK(buf[1] == 0x02 && buf[2] == 0x01, "writer sequence bytes");
    rhd_writer_record(&w, RHD_KEY, d, 2);
    CHECK(w.overflow && w.len == 7, "writer must stop at its capacity");
}

// Authentication.

static void auth_vector(const char *name, char *in, char *out)
{
    uint8_t v[48], want[32], got[16];
    if (unhex(in, v, sizeof(v)) != 48 || unhex(out, want, sizeof(want)) != 32) {
        fail("auth vector %s malformed", name);
        return;
    }
    rhd_auth_app_proof(v, v + 16, v + 32, got);
    CHECK(memcmp(got, want, 16) == 0, "auth vector %s: app proof", name);
    rhd_auth_dongle_proof(v, v + 16, v + 32, got);
    CHECK(memcmp(got, want + 16, 16) == 0, "auth vector %s: dongle proof", name);
}

static void sha_case(const char *msg, size_t len, const char *want)
{
    rhd_sha256 c;
    uint8_t out[32];
    char hex[65];
    rhd_sha256_init(&c);
    rhd_sha256_update(&c, msg, len);
    rhd_sha256_final(&c, out);
    tohex(out, 32, hex);
    CHECK(strcmp(hex, want) == 0, "sha256 of %zu bytes: %s", len, hex);
}

static void hmac_case(const uint8_t *key, size_t klen, const char *msg, const char *want)
{
    rhd_hmac m;
    uint8_t out[32];
    char hex[65];
    rhd_hmac_init(&m, key, klen);
    rhd_hmac_update(&m, msg, strlen(msg));
    rhd_hmac_final(&m, out);
    tohex(out, 32, hex);
    CHECK(strcmp(hex, want) == 0, "hmac (key %zu bytes): %s", klen, hex);
}

static void test_auth(void)
{
    // FIPS 180-4 examples.
    sha_case("", 0, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855");
    sha_case("abc", 3, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad");
    const char *two = "abcdbcdecdefdefgefghfghighijhijkijkljklmklmnlmnomnopnopq";
    sha_case(two, strlen(two), "248d6a61d20638b8e5c026930c3e6039a33ce45964ff2167f6ecedd419db06c1");
    // A million 'a', fed in uneven pieces.
    rhd_sha256 c;
    uint8_t out[32];
    char hex[65], chunk[997];
    memset(chunk, 'a', sizeof(chunk));
    rhd_sha256_init(&c);
    size_t left = 1000000;
    while (left > 0) {
        size_t n = left < sizeof(chunk) ? left : sizeof(chunk);
        rhd_sha256_update(&c, chunk, n);
        left -= n;
    }
    rhd_sha256_final(&c, out);
    tohex(out, 32, hex);
    CHECK(strcmp(hex, "cdc76e5c9914fb9281a1c7e284d73e67f1809a48a497200e046d39ccc7112cd0") == 0,
          "sha256 of a million a: %s", hex);

    // RFC 4231 test cases 1, 2 and 6.
    uint8_t k1[20];
    memset(k1, 0x0b, sizeof(k1));
    hmac_case(k1, sizeof(k1), "Hi There", "b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7");
    hmac_case((const uint8_t *)"Jefe", 4, "what do ya want for nothing?",
              "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843");
    uint8_t k6[131];
    memset(k6, 0xaa, sizeof(k6));
    hmac_case(k6, sizeof(k6), "Test Using Larger Than Block-Size Key - Hash Key First",
              "60e431591ee0b67f0d8a26aacbf5b77f8e0bc6213728c5140546040f0ee37f54");

    int n = for_each_vector("auth_vectors.txt", auth_vector);
    CHECK(n >= 2, "only %d auth vectors", n);

    uint8_t a[4] = {1, 2, 3, 4}, b[4] = {1, 2, 3, 5};
    CHECK(rhd_equal(a, a, 4) && !rhd_equal(a, b, 4), "rhd_equal");
}

// Key mapping.

static void test_keymap(void)
{
    struct {
        char c;
        uint8_t usage;
        bool shift;
    } cases[] = {
        {'a', 0x04, false}, {'z', 0x1d, false}, {'A', 0x04, true}, {'Z', 0x1d, true},
        {'1', 0x1e, false}, {'9', 0x26, false}, {'0', 0x27, false}, {'!', 0x1e, true},
        {'@', 0x1f, true},  {'#', 0x20, true},  {'$', 0x21, true},  {'%', 0x22, true},
        {'^', 0x23, true},  {'&', 0x24, true},  {'*', 0x25, true},  {'(', 0x26, true},
        {')', 0x27, true},  {' ', 0x2c, false}, {'-', 0x2d, false}, {'_', 0x2d, true},
        {'=', 0x2e, false}, {'+', 0x2e, true},  {'[', 0x2f, false}, {'{', 0x2f, true},
        {']', 0x30, false}, {'}', 0x30, true},  {'\\', 0x31, false}, {'|', 0x31, true},
        {';', 0x33, false}, {':', 0x33, true},  {'\'', 0x34, false}, {'"', 0x34, true},
        {'`', 0x35, false}, {'~', 0x35, true},  {',', 0x36, false}, {'<', 0x36, true},
        {'.', 0x37, false}, {'>', 0x37, true},  {'/', 0x38, false}, {'?', 0x38, true},
        {'\n', 0x28, false}, {'\t', 0x2b, false},
    };
    for (size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        uint8_t usage = 0;
        bool shift = false;
        bool ok = rhd_ascii_key((uint8_t)cases[i].c, &usage, &shift);
        CHECK(ok && usage == cases[i].usage && shift == cases[i].shift, "key for 0x%02x: %d 0x%02x %d", cases[i].c,
              ok, usage, shift);
    }
    // Every printable character has a key, and no two characters share a
    // key and Shift state.
    int seen[256][2];
    memset(seen, 0, sizeof(seen));
    for (int c = 0x20; c <= 0x7e; c++) {
        uint8_t usage;
        bool shift;
        if (!rhd_ascii_key((uint8_t)c, &usage, &shift) || usage == 0) {
            fail("no key for 0x%02x", c);
            continue;
        }
        CHECK(!seen[usage][shift], "0x%02x shares usage 0x%02x shift %d", c, usage, shift);
        seen[usage][shift] = c;
    }
    uint8_t usage;
    bool shift;
    CHECK(!rhd_ascii_key(0x7f, &usage, &shift) && !rhd_ascii_key(0x01, &usage, &shift) &&
              !rhd_ascii_key(0xc3, &usage, &shift),
          "characters without a key");
}

// Pointer.

typedef struct {
    int n;
    int8_t dx[2000], dy[2000];
    long sx, sy;
} steps;

static void record_step(void *ctx, int8_t dx, int8_t dy)
{
    steps *s = ctx;
    if (s->n < 2000) {
        s->dx[s->n] = dx;
        s->dy[s->n] = dy;
    }
    s->n++;
    s->sx += dx;
    s->sy += dy;
}

static void test_pointer(void)
{
    rhd_pointer p;
    rhd_pointer_init(&p);
    steps s = {0};

    // Home: ceil(3000 / 127) = 24 reports toward the corner.
    int n = rhd_pointer_home(&p, 3, record_step, &s);
    CHECK(n == 24 && s.n == 24 && s.dx[0] == 127 && s.dy[0] == 127, "home bottom right: %d reports", n);
    CHECK(p.known && p.x == 393000 && p.y == 852000 && p.uncertainty == 0, "home position");

    // Unknown position: move_to homes to the nearest corner first.
    rhd_pointer_init(&p);
    memset(&s, 0, sizeof(s));
    n = rhd_pointer_move_to(&p, 10000, 60000, 0, record_step, &s);
    CHECK(s.dx[0] == -127 && s.dy[0] == 127, "nearest corner is bottom left");
    // Target: x = 10000 * 393 / 65535 = 59.97 points, y = 60000 * 852 / 65535 = 780.04.
    // From (0, 852): +60 and -72 counts at gain 1.
    long hx = 24 * -127, hy = 24 * 127;
    CHECK(s.sx - hx == 60 && s.sy - hy == -72, "stepped %ld, %ld", s.sx - hx, s.sy - hy);
    CHECK(n == 24 + 9, "reports: %d (24 home + 9 steps of at most 8)", n);
    for (int i = 24; i < s.n; i++) {
        CHECK(abs(s.dx[i]) <= 8 && abs(s.dy[i]) <= 8, "step %d too big: %d, %d", i, s.dx[i], s.dy[i]);
        // Even spread: the largest step on each axis, or one less.
        CHECK(abs(s.dy[i]) >= 7, "step %d uneven: %d", i, s.dy[i]);
    }
    CHECK(abs(p.x - 59970) < 1000 && abs(p.y - 780040) < 1000, "believed position %d, %d", p.x, p.y);

    // Known position, no home: just the steps. 2% of 132 points moved so far
    // is 2.64 points of uncertainty, under the 3-point tolerance.
    CHECK(p.uncertainty == 2640, "uncertainty %u", p.uncertainty);
    memset(&s, 0, sizeof(s));
    n = rhd_pointer_move_to(&p, 10000 + 167, 60000, RHD_MOVE_TO_PRECISE, record_step, &s);
    CHECK(n == 1 && s.sx == 1 && s.sy == 0, "small precise move: %d reports, %ld", n, s.sx);
    // Now above the tolerance: a precise move homes again.
    memset(&s, 0, sizeof(s));
    rhd_pointer_move_to(&p, 20000, 60000, 0, record_step, &s);
    CHECK(s.n < 24, "a plain move does not home");
    memset(&s, 0, sizeof(s));
    rhd_pointer_move_to(&p, 20000, 60000, RHD_MOVE_TO_PRECISE, record_step, &s);
    CHECK(s.n >= 24 && s.dx[0] == -127, "a precise move above tolerance homes (%d reports)", s.n);

    // Explicit home flag.
    memset(&s, 0, sizeof(s));
    rhd_pointer_move_to(&p, 65535, 0, RHD_MOVE_TO_HOME, record_step, &s);
    CHECK(s.dx[0] == 127 && s.dy[0] == -127 && s.n == 24, "home flag to top right: %d", s.n);

    // A diagonal move: both axes finish together.
    rhd_pointer_config cfg = p.cfg;
    cfg.gain_x = 500; // half a point per count: twice the counts
    rhd_pointer_set_config(&p, &cfg);
    CHECK(!p.known, "new config forgets the position");
    rhd_pointer_home(&p, 0, record_step, &s);
    memset(&s, 0, sizeof(s));
    n = rhd_pointer_move_to(&p, 32768, 16384, 0, record_step, &s);
    // x: 196.5 points = 393 counts; y: 213 points = 213 counts.
    CHECK(s.sx == 393 && s.sy == 213, "diagonal counts %ld, %ld", s.sx, s.sy);
    CHECK(n == 50, "diagonal reports %d", n);
    CHECK(s.dx[n - 1] != 0 && s.dy[n - 1] != 0, "both axes move in the last report");

    // Raw moves split into reports of 127 and forget the position.
    memset(&s, 0, sizeof(s));
    n = rhd_pointer_raw(&p, 300, -5, record_step, &s);
    CHECK(n == 3 && s.sx == 300 && s.sy == -5 && s.dx[0] == 127 && s.dy[1] == 0, "raw move");
    CHECK(!p.known, "raw move forgets the position");

    // Config decoding matches the default record of the vectors.
    uint8_t rec[14];
    unhex("8901 5403 e803 e803 08 0f b80b 1e 14", rec, sizeof(rec));
    rhd_pointer_config d;
    rhd_pointer_config_decode(rec, &d);
    rhd_pointer q;
    rhd_pointer_init(&q);
    CHECK(memcmp(&d, &q.cfg, sizeof(d)) == 0, "decoded config equals the defaults");
}

// Engine.

typedef struct {
    uint8_t id;
    uint8_t data[8];
    size_t len;
} report;

static struct {
    report reports[512];
    int nreports;
    char events[16][512];
    int nevents;
    uint8_t stored[16];
    int stores;
} io_log;

static void t_report(void *ctx, uint8_t id, const uint8_t *data, size_t len, uint32_t gap)
{
    if (io_log.nreports < 512) {
        report *r = &io_log.reports[io_log.nreports];
        r->id = id;
        r->len = len;
        memcpy(r->data, data, len);
    }
    io_log.nreports++;
}

static void t_event(void *ctx, const uint8_t *frame, size_t len)
{
    if (io_log.nevents < 16) {
        rhd_describe(frame, len, io_log.events[io_log.nevents], sizeof(io_log.events[0]));
    }
    io_log.nevents++;
}

static void t_random(void *ctx, uint8_t *buf, size_t len)
{
    for (size_t i = 0; i < len; i++) {
        buf[i] = (uint8_t)(0x10 + i);
    }
}

static int t_store(void *ctx, const uint8_t key[16])
{
    memcpy(io_log.stored, key, 16);
    io_log.stores++;
    return 0;
}

static void reset_log(void) { memset(&io_log, 0, sizeof(io_log)); }

static int send(rhd_engine *e, rhd_conn *c, const char *hex)
{
    uint8_t buf[512];
    size_t n = unhex(hex, buf, sizeof(buf));
    return rhd_engine_frame(e, c, buf, n);
}

static bool kb(int i, uint8_t mods, uint8_t key0)
{
    report *r = &io_log.reports[i];
    return r->id == RHD_REPORT_KEYBOARD && r->len == 8 && r->data[0] == mods && r->data[2] == key0;
}

static void test_engine(void)
{
    rhd_engine_io io = {.report = t_report, .event = t_event, .random = t_random, .store_key = t_store};
    rhd_engine e;
    rhd_engine_init(&e, &io);
    e.fw_minor = 1;
    e.globe = true;
    rhd_conn c;
    rhd_conn_init(&c);

    // Not authorised: input is refused with the record's index.
    reset_log();
    send(&e, &c, "01 0700 04 00 10 02 0401 10 02 0400");
    CHECK(io_log.nreports == 0, "no reports before auth");
    CHECK(io_log.nevents == 2 && strcmp(io_log.events[1], "v1 seq=1; error seq=7 index=1 code=5") == 0,
          "not authorised: %s", io_log.events[1]);

    // Claim outside pairing mode is refused.
    reset_log();
    send(&e, &c, "01 0000 03 10 000102030405060708090a0b0c0d0e0f");
    CHECK(io_log.stores == 0 && strstr(io_log.events[0], "code=7"), "claim outside pairing: %s", io_log.events[0]);

    // Claim in pairing mode stores the key.
    e.pairing_mode = true;
    reset_log();
    send(&e, &c, "01 0000 03 10 000102030405060708090a0b0c0d0e0f");
    CHECK(io_log.stores == 1 && e.have_key && strstr(io_log.events[0], "claim_result ok=1"), "claim: %s",
          io_log.events[0]);

    // Hello and auth, with the auth vector "counting": the fake random
    // source gives the dongle nonce 10..1f.
    reset_log();
    send(&e, &c, "01 0100 01 10 202122232425262728292a2b2c2d2e2f");
    CHECK(strstr(io_log.events[0], "challenge nonce=101112131415161718191a1b1c1d1e1f fw=0.1 features=0x0001 "
                                   "state=0x03") != NULL,
          "challenge: %s", io_log.events[0]);
    send(&e, &c, "01 0200 02 10 37313d5e6f4694c0900ec0bbe90e513a");
    CHECK(c.authorised, "auth with the right proof");
    CHECK(strstr(io_log.events[1], "auth_result ok=1 proof=3e7e9c75fa8c9903cc8aedaf2416fc8d") != NULL,
          "auth result: %s", io_log.events[1]);

    // A second auth on the same challenge fails: one attempt per challenge.
    reset_log();
    send(&e, &c, "01 0300 02 10 37313d5e6f4694c0900ec0bbe90e513a");
    CHECK(!c.authorised && strstr(io_log.events[0], "auth_result ok=0"), "replayed auth: %s", io_log.events[0]);

    // A wrong proof fails.
    send(&e, &c, "01 0400 01 10 202122232425262728292a2b2c2d2e2f");
    send(&e, &c, "01 0500 02 10 37313d5e6f4694c0900ec0bbe90e513b");
    CHECK(!c.authorised, "wrong proof");
    send(&e, &c, "01 0600 01 10 202122232425262728292a2b2c2d2e2f");
    send(&e, &c, "01 0700 02 10 37313d5e6f4694c0900ec0bbe90e513a");
    CHECK(c.authorised, "auth again");

    // Keys: Shift down, A down, A up, Shift up.
    reset_log();
    send(&e, &c, "01 0500 10 02 e101 10 02 0401 10 02 0400 10 02 e100");
    CHECK(io_log.nreports == 4 && kb(0, 0x02, 0) && kb(1, 0x02, 0x04) && kb(2, 0x02, 0) && kb(3, 0, 0),
          "shift+a reports");
    CHECK(io_log.nevents == 0, "no events for good input");

    // Seven keys: the seventh is ignored.
    reset_log();
    send(&e, &c, "01 0600 10 02 0401 10 02 0501 10 02 0601 10 02 0701 10 02 0801 10 02 0901 10 02 0a01");
    CHECK(io_log.nreports == 6, "six-key rollover: %d reports", io_log.nreports);
    send(&e, &c, "01 0700 12 00");
    CHECK(kb(6, 0, 0), "release all clears the keyboard");

    // Text "aA!oo": the same key twice in a row (a then A, o then o) needs
    // a report without it in between.
    reset_log();
    send(&e, &c, "01 0800 13 05 6141216f6f");
    CHECK(kb(0, 0, 0x04) && kb(1, 0x02, 0) && kb(2, 0x02, 0x04) && kb(3, 0x02, 0x1e) && kb(4, 0, 0x12) &&
              kb(5, 0, 0) && kb(6, 0, 0x12) && kb(7, 0, 0),
          "text reports");
    CHECK(io_log.nreports == 8, "text report count %d", io_log.nreports);

    // Chord Cmd+H: modifier, modifier+key, modifier, nothing.
    reset_log();
    send(&e, &c, "01 0900 14 02 080b");
    CHECK(io_log.nreports == 4 && kb(0, 0x08, 0) && kb(1, 0x08, 0x0b) && kb(2, 0x08, 0) && kb(3, 0, 0),
          "chord reports");

    // Consumer Home press and release.
    reset_log();
    send(&e, &c, "01 0a00 11 03 230201 11 03 230200");
    report *r = &io_log.reports[0];
    CHECK(io_log.nreports == 2 && r->id == RHD_REPORT_CONSUMER && r->data[0] == 0x23 && r->data[1] == 0x02 &&
              io_log.reports[1].data[0] == 0,
          "consumer reports");

    // Buttons and wheel: positive wheel on the wire (down) is negative in HID.
    reset_log();
    send(&e, &c, "01 0b00 21 01 01 22 02 0300 21 01 00");
    r = io_log.reports;
    CHECK(io_log.nreports == 3 && r[0].id == RHD_REPORT_MOUSE && r[0].data[0] == 1 && r[1].data[0] == 1 &&
              (int8_t)r[1].data[3] == -3 && r[2].data[0] == 0,
          "buttons and wheel");

    // The absolute report is unsupported in this build.
    reset_log();
    send(&e, &c, "01 0c00 25 05 6400c80001");
    CHECK(io_log.nreports == 0 && strstr(io_log.events[0], "code=4"), "absolute unsupported: %s", io_log.events[0]);
    e.absolute = true;
    reset_log();
    send(&e, &c, "01 0d00 25 05 ffffffff01");
    r = io_log.reports;
    CHECK(io_log.nreports == 1 && r[0].id == RHD_REPORT_ABSOLUTE && r[0].data[1] == 0xff && r[0].data[2] == 0x7f,
          "absolute report scaled to 32767");

    // A bad record is reported, and the next one still runs.
    reset_log();
    send(&e, &c, "01 0e00 10 02 0402 10 02 0401");
    CHECK(io_log.nevents == 1 && strstr(io_log.events[0], "index=0 code=3") && io_log.nreports == 1,
          "bad record then good: %s", io_log.events[0]);

    // Frame errors.
    reset_log();
    CHECK(send(&e, &c, "02 0f00") == RHD_ERR_VERSION && strstr(io_log.events[0], "seq=15 index=0 code=2"),
          "bad version: %s", io_log.events[0]);
    reset_log();
    send(&e, &c, "01 1000 10 02 0400 10 05");
    CHECK(io_log.nreports == 1 && strstr(io_log.events[0], "seq=16 index=1 code=1"), "truncated: %s",
          io_log.events[0]);

    // move_to goes through the pointer maths: 24 home reports and the steps.
    reset_log();
    send(&e, &c, "01 1100 24 05 0000 0000 00");
    CHECK(io_log.nreports == 24, "move_to top left from unknown: %d", io_log.nreports);

    // The report map: keyboard, mouse, consumer; Globe and absolute add to it.
    size_t base, with_globe, all;
    rhd_report_map(0, 0, &base);
    rhd_report_map(1, 0, &with_globe);
    rhd_report_map(1, 1, &all);
    CHECK(base > 100 && with_globe > base && all > with_globe, "report map sizes %zu %zu %zu", base, with_globe, all);
}

int main(int argc, char **argv)
{
    if (argc > 1) {
        spec_dir = argv[1];
    }
    test_vectors();
    test_writer();
    test_auth();
    test_keymap();
    test_pointer();
    test_engine();
    if (failures) {
        fprintf(stderr, "%d failure(s)\n", failures);
        return 1;
    }
    printf("all dongle host tests passed\n");
    return 0;
}
