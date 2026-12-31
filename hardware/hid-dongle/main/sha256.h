// SHA-256 and HMAC-SHA256 (FIPS 180-4, RFC 2104), small and portable, so
// that the authentication code builds and is tested the same way on the
// dongle and on a computer. Checked against the FIPS and RFC 4231 test
// vectors in test/.
#pragma once

#include <stddef.h>
#include <stdint.h>

typedef struct {
    uint32_t h[8];
    uint64_t bits;
    uint8_t buf[64];
    size_t n;
} rhd_sha256;

void rhd_sha256_init(rhd_sha256 *c);
void rhd_sha256_update(rhd_sha256 *c, const void *data, size_t len);
void rhd_sha256_final(rhd_sha256 *c, uint8_t out[32]);

typedef struct {
    rhd_sha256 inner, outer;
} rhd_hmac;

void rhd_hmac_init(rhd_hmac *m, const uint8_t *key, size_t key_len);
void rhd_hmac_update(rhd_hmac *m, const void *data, size_t len);
void rhd_hmac_final(rhd_hmac *m, uint8_t out[32]);
