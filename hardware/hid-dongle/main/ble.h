// The Bluetooth side of the dongle: NimBLE host, GAP (advertising,
// pairing policy) and the GATT services (HID, Device Information, Battery
// and the RemoHop control service).
#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#define RHD_MAX_CONN 3
#define RHD_NO_CONN 0xFFFF

// rhd_ble_start starts the NimBLE host task. Call once, after NVS.
void rhd_ble_start(void);

// rhd_ble_send_report sends an input report to the HID hosts: every
// connection subscribed to that report except sender, or sender itself when
// it is the only subscriber (see "HID reports and several peers" in the
// design note). It returns false when no one received it.
bool rhd_ble_send_report(uint8_t id, const uint8_t *data, size_t len, uint16_t sender);

// rhd_ble_send_event notifies one connection on the control service's event
// characteristic.
void rhd_ble_send_event(uint16_t conn, const uint8_t *frame, size_t len);

// rhd_ble_bond_count is the number of bonded peers.
int rhd_ble_bond_count(void);

// rhd_ble_forget_all erases every bond.
void rhd_ble_forget_all(void);

// Implemented by main.c, called from the NimBLE host task.

// rhd_on_frame receives a write to the input characteristic. slot and gen
// identify the connection (gen changes with each new connection in the
// slot). It returns false when the frame could not be queued.
bool rhd_on_frame(int slot, uint32_t gen, uint16_t conn, const uint8_t *data, size_t len);

// rhd_on_disconnect is called when the connection in slot ends.
void rhd_on_disconnect(int slot, uint32_t gen);

// rhd_pairing_mode says whether new bonds are accepted now.
bool rhd_pairing_mode(void);

// rhd_on_bonded is called when a new bond was accepted in pairing mode.
void rhd_on_bonded(void);
