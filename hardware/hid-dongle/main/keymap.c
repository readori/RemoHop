#include "keymap.h"

// Usage of each printable character 0x20..0x7e; the top bit means Shift.
#define S 0x80
static const uint8_t printable[95] = {
    0x2c,            // space
    0x1e | S,        // !
    0x34 | S,        // "
    0x20 | S,        // #
    0x21 | S,        // $
    0x22 | S,        // %
    0x24 | S,        // &
    0x34,            // '
    0x26 | S,        // (
    0x27 | S,        // )
    0x25 | S,        // *
    0x2e | S,        // +
    0x36,            // ,
    0x2d,            // -
    0x37,            // .
    0x38,            // /
    0x27,            // 0
    0x1e, 0x1f, 0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, // 1..9
    0x33 | S,        // :
    0x33,            // ;
    0x36 | S,        // <
    0x2e,            // =
    0x37 | S,        // >
    0x38 | S,        // ?
    0x1f | S,        // @
    // A..Z: filled in by the code below (letters are 0x04 + n)
    0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
    0x2f,            // [
    0x31,            // backslash
    0x30,            // ]
    0x23 | S,        // ^
    0x2d | S,        // _
    0x35,            // `
    // a..z: filled in by the code below
    0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
    0x2f | S,        // {
    0x31 | S,        // |
    0x30 | S,        // }
    0x35 | S,        // ~
};
#undef S

bool rhd_ascii_key(uint8_t c, uint8_t *usage, bool *shift)
{
    if (c >= 'a' && c <= 'z') {
        *usage = (uint8_t)(0x04 + (c - 'a'));
        *shift = false;
        return true;
    }
    if (c >= 'A' && c <= 'Z') {
        *usage = (uint8_t)(0x04 + (c - 'A'));
        *shift = true;
        return true;
    }
    if (c == '\n') {
        *usage = 0x28; // Return
        *shift = false;
        return true;
    }
    if (c == '\t') {
        *usage = 0x2b;
        *shift = false;
        return true;
    }
    if (c < 0x20 || c > 0x7e) {
        return false;
    }
    uint8_t v = printable[c - 0x20];
    *usage = v & 0x7f;
    *shift = (v & 0x80) != 0;
    return true;
}
