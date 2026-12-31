// The HID report map (USB HID 1.11 report descriptor) that the dongle
// serves in the HID service's Report Map characteristic.
#pragma once

#include <stddef.h>
#include <stdint.h>

// rhd_report_map returns the descriptor for this build: the optional
// Globe and absolute pointer reports are included when asked for.
const uint8_t *rhd_report_map(int globe, int absolute, size_t *len);
