// Characters to HID keyboard usages (page 0x07) on a US layout, for the
// text record. The phone's hardware keyboard layout decides what a key
// types, so text is right only when that layout is U.S.
#pragma once

#include <stdbool.h>
#include <stdint.h>

// Modifier bits of the keyboard report's first byte.
#define RHD_MOD_LCTRL 0x01
#define RHD_MOD_LSHIFT 0x02
#define RHD_MOD_LALT 0x04
#define RHD_MOD_LGUI 0x08
#define RHD_MOD_RCTRL 0x10
#define RHD_MOD_RSHIFT 0x20
#define RHD_MOD_RALT 0x40
#define RHD_MOD_RGUI 0x80

// The modifier usages, 0xE0 (left control) to 0xE7 (right GUI), map to
// bit (usage - 0xE0).
#define RHD_USAGE_FIRST_MOD 0xE0
#define RHD_USAGE_LAST_MOD 0xE7

// rhd_ascii_key gives the usage and whether Shift is needed for an ASCII
// character, or false when the character has no key (control characters
// other than tab and newline, and anything above 0x7e).
bool rhd_ascii_key(uint8_t c, uint8_t *usage, bool *shift);
