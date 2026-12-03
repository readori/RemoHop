// Placing a relative, accelerated pointer (AssistiveTouch on iPhone, the
// iPadOS pointer) at absolute positions: home to a corner, then step in
// small reports of constant size, and dead-reckon between homes. See
// docs/design/hid-dongle.md ("Pointer strategy"). Plain C, tested in test/.
#pragma once

#include <stdbool.h>
#include <stdint.h>

typedef struct {
    uint16_t width, height;  // screen size in points
    uint16_t gain_x, gain_y; // thousandths of a point per count, at the step size
    uint8_t step;            // the largest count per axis in one report (1..127)
    uint8_t interval_ms;     // time between reports
    uint16_t home_counts;    // counts pushed toward a corner to home
    uint8_t tolerance;       // tenths of a point: largest uncertainty for a precise move
    uint8_t error_permille;  // uncertainty added per move, thousandths of its length
} rhd_pointer_config;

typedef struct {
    rhd_pointer_config cfg;
    bool known;          // the position below is meaningful
    int32_t x, y;        // believed position, thousandths of a point
    uint32_t uncertainty; // thousandths of a point
} rhd_pointer;

// rhd_step_fn receives each report's movement, in counts.
typedef void (*rhd_step_fn)(void *ctx, int8_t dx, int8_t dy);

// The defaults: an iPhone-sized portrait screen and a gain of 1 point per
// count, until the app sends the real values.
void rhd_pointer_init(rhd_pointer *p);

// rhd_pointer_config_decode reads the 14-byte pointer config record
// (already validated by rhd_record_check).
void rhd_pointer_config_decode(const uint8_t *d, rhd_pointer_config *cfg);

// rhd_pointer_set_config takes a new configuration; the position becomes
// unknown (the screen may have rotated).
void rhd_pointer_set_config(rhd_pointer *p, const rhd_pointer_config *cfg);

// rhd_pointer_home pins the pointer in a corner: 0 top left, 1 top right,
// 2 bottom left, 3 bottom right. It returns the number of reports.
int rhd_pointer_home(rhd_pointer *p, uint8_t corner, rhd_step_fn fn, void *ctx);

// rhd_pointer_move_to moves to x, y (0..65535 across the screen), homing
// first to the nearest corner when the flags ask for it (RHD_MOVE_TO_HOME),
// when the position is unknown, or when RHD_MOVE_TO_PRECISE is set and the
// uncertainty is above the tolerance. It returns the number of reports.
int rhd_pointer_move_to(rhd_pointer *p, uint16_t x, uint16_t y, uint8_t flags, rhd_step_fn fn, void *ctx);

// rhd_pointer_raw passes a relative move through, in reports of at most
// 127 counts, and forgets the position (big reports are accelerated).
int rhd_pointer_raw(rhd_pointer *p, int16_t dx, int16_t dy, rhd_step_fn fn, void *ctx);
