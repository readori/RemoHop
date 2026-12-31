#include "pointer.h"

#include <stdlib.h>

#include "proto.h"

void rhd_pointer_init(rhd_pointer *p)
{
    rhd_pointer_config cfg = {
        .width = 393,
        .height = 852,
        .gain_x = 1000,
        .gain_y = 1000,
        .step = 8,
        .interval_ms = 15,
        .home_counts = 3000,
        .tolerance = 30,
        .error_permille = 20,
    };
    rhd_pointer_set_config(p, &cfg);
}

void rhd_pointer_config_decode(const uint8_t *d, rhd_pointer_config *cfg)
{
    cfg->width = rhd_u16(d);
    cfg->height = rhd_u16(d + 2);
    cfg->gain_x = rhd_u16(d + 4);
    cfg->gain_y = rhd_u16(d + 6);
    cfg->step = d[8];
    cfg->interval_ms = d[9];
    cfg->home_counts = rhd_u16(d + 10);
    cfg->tolerance = d[12];
    cfg->error_permille = d[13];
}

void rhd_pointer_set_config(rhd_pointer *p, const rhd_pointer_config *cfg)
{
    p->cfg = *cfg;
    p->known = false;
    p->x = p->y = 0;
    p->uncertainty = 0;
}

int rhd_pointer_home(rhd_pointer *p, uint8_t corner, rhd_step_fn fn, void *ctx)
{
    bool right = corner & 1, bottom = corner & 2;
    int8_t sx = right ? 127 : -127, sy = bottom ? 127 : -127;
    int n = (p->cfg.home_counts + 126) / 127;
    for (int i = 0; i < n; i++) {
        fn(ctx, sx, sy);
    }
    p->known = true;
    p->x = right ? (int32_t)p->cfg.width * 1000 : 0;
    p->y = bottom ? (int32_t)p->cfg.height * 1000 : 0;
    p->uncertainty = 0;
    return n;
}

// counts converts a distance in thousandths of a point to counts, rounded
// to the nearest.
static int32_t counts(int32_t dist, uint16_t gain)
{
    int32_t half = gain / 2;
    return dist >= 0 ? (dist + half) / gain : -((-dist + half) / gain);
}

static int32_t clamp(int32_t v, int32_t lo, int32_t hi)
{
    return v < lo ? lo : (v > hi ? hi : v);
}

int rhd_pointer_move_to(rhd_pointer *p, uint16_t x, uint16_t y, uint8_t flags, rhd_step_fn fn, void *ctx)
{
    const rhd_pointer_config *c = &p->cfg;
    int32_t tx = (int32_t)((uint64_t)x * c->width * 1000 / 65535);
    int32_t ty = (int32_t)((uint64_t)y * c->height * 1000 / 65535);
    int reports = 0;
    bool home = !p->known || (flags & RHD_MOVE_TO_HOME) ||
                ((flags & RHD_MOVE_TO_PRECISE) && p->uncertainty > (uint32_t)c->tolerance * 100);
    if (home) {
        uint8_t corner = 0;
        if ((int64_t)tx * 2 >= (int64_t)c->width * 1000) {
            corner |= 1;
        }
        if ((int64_t)ty * 2 >= (int64_t)c->height * 1000) {
            corner |= 2;
        }
        reports += rhd_pointer_home(p, corner, fn, ctx);
    }
    int32_t cx = counts(tx - p->x, c->gain_x);
    int32_t cy = counts(ty - p->y, c->gain_y);
    int32_t ax = abs(cx), ay = abs(cy);
    int32_t n = (ax + c->step - 1) / c->step;
    int32_t ny = (ay + c->step - 1) / c->step;
    if (ny > n) {
        n = ny;
    }
    // Spread the counts evenly: report i moves cx*(i+1)/n - cx*i/n, so
    // every report is the same size or one less and both axes finish
    // together.
    for (int32_t i = 0; i < n; i++) {
        int32_t dx = cx * (i + 1) / n - cx * i / n;
        int32_t dy = cy * (i + 1) / n - cy * i / n;
        fn(ctx, (int8_t)dx, (int8_t)dy);
    }
    reports += n;
    p->x = clamp(p->x + cx * c->gain_x, 0, (int32_t)c->width * 1000);
    p->y = clamp(p->y + cy * c->gain_y, 0, (int32_t)c->height * 1000);
    uint64_t moved = (uint64_t)ax * c->gain_x + (uint64_t)ay * c->gain_y;
    uint64_t unc = p->uncertainty + moved * c->error_permille / 1000;
    p->uncertainty = unc > UINT32_MAX ? UINT32_MAX : (uint32_t)unc;
    return reports;
}

int rhd_pointer_raw(rhd_pointer *p, int16_t dx, int16_t dy, rhd_step_fn fn, void *ctx)
{
    int32_t rx = dx, ry = dy;
    int reports = 0;
    while (rx != 0 || ry != 0) {
        int32_t sx = clamp(rx, -127, 127), sy = clamp(ry, -127, 127);
        fn(ctx, (int8_t)sx, (int8_t)sy);
        rx -= sx;
        ry -= sy;
        reports++;
    }
    p->known = false;
    return reports;
}
