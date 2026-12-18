// The RemoHop HID dongle: a BLE keyboard and mouse that the RemoHop app
// drives through the control service. See docs/design/hid-dongle.md.
#include <string.h>

#include "driver/gpio.h"
#include "esp_log.h"
#include "esp_random.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"
#include "freertos/task.h"
#include "nvs.h"
#include "nvs_flash.h"

#include "ble.h"
#include "engine.h"
#include "sdkconfig.h"
#include "version.h"

static const char *TAG = "rhd";

// Frames waiting for the worker. Credits in acks are the free slots here.
#define QUEUE_LEN 8
#define PAIRING_WINDOW_US (120LL * 1000 * 1000)
#define LONG_PRESS_US (10LL * 1000 * 1000)
#define SHORT_PRESS_MAX_US (5LL * 1000 * 1000)

typedef struct {
    uint8_t slot;
    uint8_t release; // the connection went away: release what it held
    uint16_t conn;
    uint32_t gen;
    uint16_t len;
    uint8_t data[RHD_MAX_FRAME];
} queued_frame;

static QueueHandle_t queue;
static rhd_engine engine;
// Per-connection protocol state, owned by the worker task.
static rhd_conn conns[RHD_MAX_CONN];
static uint32_t conn_gen[RHD_MAX_CONN];
// The connection whose frame the worker is handling.
static uint16_t current_conn = RHD_NO_CONN;
static volatile int64_t pairing_until; // esp_timer time; 0 when off
static volatile bool factory_reset_pending;

// NVS: the claimed key.
#define NVS_NS "rhd"
#define NVS_KEY "key"

static bool load_key(uint8_t key[RHD_KEY_LEN])
{
    nvs_handle_t h;
    if (nvs_open(NVS_NS, NVS_READONLY, &h) != ESP_OK) {
        return false;
    }
    size_t len = RHD_KEY_LEN;
    esp_err_t err = nvs_get_blob(h, NVS_KEY, key, &len);
    nvs_close(h);
    return err == ESP_OK && len == RHD_KEY_LEN;
}

static int store_key(void *ctx, const uint8_t key[RHD_KEY_LEN])
{
    nvs_handle_t h;
    if (nvs_open(NVS_NS, NVS_READWRITE, &h) != ESP_OK) {
        return -1;
    }
    esp_err_t err = nvs_set_blob(h, NVS_KEY, key, RHD_KEY_LEN);
    if (err == ESP_OK) {
        err = nvs_commit(h);
    }
    nvs_close(h);
    ESP_LOGI(TAG, "key %s", err == ESP_OK ? "claimed" : "not saved");
    return err == ESP_OK ? 0 : -1;
}

static void erase_key(void)
{
    nvs_handle_t h;
    if (nvs_open(NVS_NS, NVS_READWRITE, &h) == ESP_OK) {
        nvs_erase_key(h, NVS_KEY);
        nvs_commit(h);
        nvs_close(h);
    }
}

// Pairing mode.

bool rhd_pairing_mode(void)
{
    int64_t until = pairing_until;
    return until != 0 && esp_timer_get_time() < until;
}

static void start_pairing(void)
{
    pairing_until = esp_timer_get_time() + PAIRING_WINDOW_US;
    ESP_LOGI(TAG, "pairing mode for 2 minutes");
}

void rhd_on_bonded(void)
{
    // Leave time for the claim and for a second device after a bond.
    start_pairing();
}

// Engine callbacks.

static void io_report(void *ctx, uint8_t id, const uint8_t *data, size_t len, uint32_t gap_ms)
{
    rhd_ble_send_report(id, data, len, current_conn);
    if (gap_ms > 0) {
        vTaskDelay(pdMS_TO_TICKS(gap_ms));
    }
}

static void io_event(void *ctx, const uint8_t *frame, size_t len)
{
    if (current_conn != RHD_NO_CONN) {
        rhd_ble_send_event(current_conn, frame, len);
    }
}

static void io_random(void *ctx, uint8_t *buf, size_t len)
{
    // True random while the radio is on, which it always is here.
    esp_fill_random(buf, len);
}

// Called from the NimBLE host task.

bool rhd_on_frame(int slot, uint32_t gen, uint16_t conn, const uint8_t *data, size_t len)
{
    static queued_frame f; // the host task is the only writer
    f.slot = (uint8_t)slot;
    f.release = 0;
    f.conn = conn;
    f.gen = gen;
    f.len = (uint16_t)len;
    memcpy(f.data, data, len);
    return xQueueSend(queue, &f, 0) == pdTRUE;
}

void rhd_on_disconnect(int slot, uint32_t gen)
{
    static queued_frame f;
    f.slot = (uint8_t)slot;
    f.release = 1;
    f.conn = RHD_NO_CONN;
    f.gen = gen;
    f.len = 0;
    // Wait for room: keys must not stay held down.
    xQueueSend(queue, &f, portMAX_DELAY);
}

static void worker(void *arg)
{
    static queued_frame f;
    int unacked = 0;
    uint16_t last_seq = 0;
    uint16_t last_conn = RHD_NO_CONN;
    for (;;) {
        xQueueReceive(queue, &f, portMAX_DELAY);
        engine.pairing_mode = rhd_pairing_mode();
        rhd_conn *c = &conns[f.slot];
        if (conn_gen[f.slot] != f.gen) {
            // A new connection in this slot: start unauthorised.
            rhd_conn_init(c);
            conn_gen[f.slot] = f.gen;
        }
        if (f.release) {
            if (c->authorised) {
                current_conn = RHD_NO_CONN;
                rhd_engine_release_all(&engine);
            }
            rhd_conn_init(c);
            continue;
        }
        bool was_authorised = c->authorised;
        current_conn = f.conn;
        int err = rhd_engine_frame(&engine, c, f.data, f.len);
        if (err == 0) {
            if (!was_authorised && c->authorised) {
                // The app starts with the whole queue as credit.
                rhd_engine_ack(&engine, RHD_SEQ_NONE, QUEUE_LEN);
                unacked = 0;
            } else if (c->authorised) {
                last_seq = (uint16_t)(f.data[1] | (f.data[2] << 8));
                last_conn = f.conn;
                unacked++;
            }
        }
        // Coalesce acks: one when the queue drains, or every four frames.
        if (unacked > 0 && (uxQueueMessagesWaiting(queue) == 0 || unacked >= 4)) {
            current_conn = last_conn;
            rhd_engine_ack(&engine, last_seq, (uint8_t)uxQueueSpacesAvailable(queue));
            unacked = 0;
        }
        current_conn = RHD_NO_CONN;
    }
}

// Button and LED.

static void led(bool on)
{
#if CONFIG_REMOHOP_LED_GPIO >= 0
#ifdef CONFIG_REMOHOP_LED_ACTIVE_LOW
    gpio_set_level(CONFIG_REMOHOP_LED_GPIO, !on);
#else
    gpio_set_level(CONFIG_REMOHOP_LED_GPIO, on);
#endif
#endif
}

static void factory_reset(void)
{
    ESP_LOGW(TAG, "factory reset: forgetting all bonds and the key");
    for (int i = 0; i < 10; i++) {
        led(i & 1);
        vTaskDelay(pdMS_TO_TICKS(100));
    }
    rhd_ble_forget_all();
    erase_key();
    esp_restart();
}

static void button_task(void *arg)
{
    gpio_config_t in = {
        .pin_bit_mask = 1ULL << CONFIG_REMOHOP_BUTTON_GPIO,
        .mode = GPIO_MODE_INPUT,
        .pull_up_en = GPIO_PULLUP_ENABLE,
    };
    gpio_config(&in);
#if CONFIG_REMOHOP_LED_GPIO >= 0
    gpio_config_t out = {
        .pin_bit_mask = 1ULL << CONFIG_REMOHOP_LED_GPIO,
        .mode = GPIO_MODE_OUTPUT,
    };
    gpio_config(&out);
#endif
    int64_t pressed_at = 0;
    int tick = 0;
    for (;;) {
        vTaskDelay(pdMS_TO_TICKS(20));
        tick++;
        int64_t now = esp_timer_get_time();
        bool down = gpio_get_level(CONFIG_REMOHOP_BUTTON_GPIO) == 0;
        if (down && pressed_at == 0) {
            pressed_at = now;
        } else if (down && now - pressed_at >= LONG_PRESS_US) {
            factory_reset();
        } else if (!down && pressed_at != 0) {
            int64_t held = now - pressed_at;
            pressed_at = 0;
            if (held >= 100 * 1000 && held < SHORT_PRESS_MAX_US) {
                start_pairing();
            }
        }
        // No bonds yet: stay in pairing mode until the first one.
        if (rhd_ble_bond_count() == 0 && !rhd_pairing_mode()) {
            start_pairing();
        }
        // LED: blinks in pairing mode, on while held toward a reset, else off.
        if (pressed_at != 0 && now - pressed_at >= SHORT_PRESS_MAX_US) {
            led(true);
        } else if (rhd_pairing_mode()) {
            led((tick / 10) & 1);
        } else {
            led(false);
        }
    }
}

void app_main(void)
{
    esp_err_t err = nvs_flash_init();
    if (err == ESP_ERR_NVS_NO_FREE_PAGES || err == ESP_ERR_NVS_NEW_VERSION_FOUND) {
        ESP_ERROR_CHECK(nvs_flash_erase());
        err = nvs_flash_init();
    }
    ESP_ERROR_CHECK(err);

    rhd_engine_io io = {
        .report = io_report,
        .event = io_event,
        .random = io_random,
        .store_key = store_key,
    };
    rhd_engine_init(&engine, &io);
    engine.fw_major = RHD_FW_MAJOR;
    engine.fw_minor = RHD_FW_MINOR;
#ifdef CONFIG_REMOHOP_GLOBE_KEY
    engine.globe = true;
#endif
#ifdef CONFIG_REMOHOP_ABS_POINTER
    engine.absolute = true;
#endif
    engine.have_key = load_key(engine.key);
    ESP_LOGI(TAG, "RemoHop dongle %s, key %s", RHD_FW_STRING, engine.have_key ? "claimed" : "not claimed");

    queue = xQueueCreate(QUEUE_LEN, sizeof(queued_frame));
    xTaskCreate(worker, "rhd-worker", 4096, NULL, 5, NULL);
    rhd_ble_start();
    xTaskCreate(button_task, "rhd-button", 3072, NULL, 3, NULL);
}
