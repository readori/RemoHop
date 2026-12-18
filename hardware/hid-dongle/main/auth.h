// The per-connection challenge and response of the control service: both
// sides prove that they hold the 128-bit key claimed during setup. See
// docs/design/hid-dongle.md ("Session start" and "Security").
#pragma once

#include <stdbool.h>
#include <stdint.h>

#include "proto.h"

// rhd_auth_app_proof is what the app sends in auth:
// HMAC-SHA256(key, "RHD1 app" | dongle nonce | app nonce), first 16 bytes.
void rhd_auth_app_proof(const uint8_t key[RHD_KEY_LEN], const uint8_t dongle_nonce[RHD_NONCE_LEN],
                        const uint8_t app_nonce[RHD_NONCE_LEN], uint8_t out[RHD_PROOF_LEN]);

// rhd_auth_dongle_proof is what the dongle sends back in auth result:
// HMAC-SHA256(key, "RHD1 dongle" | app nonce | dongle nonce), first 16 bytes.
void rhd_auth_dongle_proof(const uint8_t key[RHD_KEY_LEN], const uint8_t dongle_nonce[RHD_NONCE_LEN],
                           const uint8_t app_nonce[RHD_NONCE_LEN], uint8_t out[RHD_PROOF_LEN]);

// rhd_equal compares in constant time.
bool rhd_equal(const uint8_t *a, const uint8_t *b, size_t n);
