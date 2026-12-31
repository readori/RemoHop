#include "auth.h"

#include <string.h>

#include "sha256.h"

static void proof(const uint8_t key[RHD_KEY_LEN], const char *label, const uint8_t *first,
                  const uint8_t *second, uint8_t out[RHD_PROOF_LEN])
{
    rhd_hmac m;
    uint8_t mac[32];
    rhd_hmac_init(&m, key, RHD_KEY_LEN);
    rhd_hmac_update(&m, label, strlen(label));
    rhd_hmac_update(&m, first, RHD_NONCE_LEN);
    rhd_hmac_update(&m, second, RHD_NONCE_LEN);
    rhd_hmac_final(&m, mac);
    memcpy(out, mac, RHD_PROOF_LEN);
    memset(mac, 0, sizeof(mac));
}

void rhd_auth_app_proof(const uint8_t key[RHD_KEY_LEN], const uint8_t dongle_nonce[RHD_NONCE_LEN],
                        const uint8_t app_nonce[RHD_NONCE_LEN], uint8_t out[RHD_PROOF_LEN])
{
    proof(key, "RHD1 app", dongle_nonce, app_nonce, out);
}

void rhd_auth_dongle_proof(const uint8_t key[RHD_KEY_LEN], const uint8_t dongle_nonce[RHD_NONCE_LEN],
                           const uint8_t app_nonce[RHD_NONCE_LEN], uint8_t out[RHD_PROOF_LEN])
{
    proof(key, "RHD1 dongle", app_nonce, dongle_nonce, out);
}

bool rhd_equal(const uint8_t *a, const uint8_t *b, size_t n)
{
    uint8_t d = 0;
    for (size_t i = 0; i < n; i++) {
        d |= a[i] ^ b[i];
    }
    return d == 0;
}
