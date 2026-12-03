#include "ble.h"

#include <stdio.h>
#include <string.h>

#include "esp_log.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "host/ble_hs.h"
#include "host/ble_store.h"
#include "host/util/util.h"
#include "nimble/nimble_port.h"
#include "nimble/nimble_port_freertos.h"
#include "services/gap/ble_svc_gap.h"
#include "services/gatt/ble_svc_gatt.h"

#include "engine.h"
#include "hid_desc.h"
#include "proto.h"
#include "sdkconfig.h"
#include "version.h"

static const char *TAG = "rhd-ble";

void ble_store_config_init(void);

#ifdef CONFIG_REMOHOP_GLOBE_KEY
#define WITH_GLOBE 1
#else
#define WITH_GLOBE 0
#endif
#ifdef CONFIG_REMOHOP_ABS_POINTER
#define WITH_ABSOLUTE 1
#else
#define WITH_ABSOLUTE 0
#endif

// The control service's characteristics need an encrypted link, unless a
// development build says otherwise (the app-level key is still needed).
#ifdef CONFIG_REMOHOP_DEV_OPEN_CONTROL
#define CTRL_WRITE (BLE_GATT_CHR_F_WRITE | BLE_GATT_CHR_F_WRITE_NO_RSP)
#define CTRL_NOTIFY (BLE_GATT_CHR_F_NOTIFY)
#else
#define CTRL_WRITE (BLE_GATT_CHR_F_WRITE | BLE_GATT_CHR_F_WRITE_NO_RSP | BLE_GATT_CHR_F_WRITE_ENC)
#define CTRL_NOTIFY (BLE_GATT_CHR_F_NOTIFY | BLE_GATT_CHR_F_READ | BLE_GATT_CHR_F_READ_ENC)
#endif

// What a connection subscribed to (bits of conn_slot.subs).
enum {
    SUB_KEYBOARD,
    SUB_MOUSE,
    SUB_CONSUMER,
    SUB_GLOBE,
    SUB_ABSOLUTE,
    SUB_BOOT_KEYBOARD,
    SUB_BOOT_MOUSE,
    SUB_EVENT,
    SUB_COUNT,
};

typedef struct {
    bool used;
    bool secure; // encrypted and bonded
    uint16_t conn;
    uint32_t gen;
    uint16_t subs;
} conn_slot;

static conn_slot slots[RHD_MAX_CONN];
static uint32_t next_gen = 1;
static int known_bonds;
static uint8_t own_addr_type;
static char device_name[20];
static uint8_t protocol_mode = 1; // 1 report protocol, 0 boot protocol
static uint8_t leds;

// Value handles, filled in at registration.
static uint16_t h_sub[SUB_COUNT];
static uint16_t h_battery;

// UUIDs.
// 52480001-5d3c-4b8e-9f21-6c0d4e5a8b10 and following; BLE_UUID128_INIT
// takes the bytes in little-endian order.
#define RHD_UUID(n) \
    BLE_UUID128_INIT(0x10, 0x8b, 0x5a, 0x4e, 0x0d, 0x6c, 0x21, 0x9f, 0x8e, 0x4b, 0x3c, 0x5d, n, 0x00, 0x48, 0x52)
static const ble_uuid128_t ctrl_svc_uuid = RHD_UUID(0x01);
static const ble_uuid128_t ctrl_input_uuid = RHD_UUID(0x02);
static const ble_uuid128_t ctrl_event_uuid = RHD_UUID(0x03);

// Access callback arguments: what is being read or written.
enum {
    A_HID_INFO,
    A_REPORT_MAP,
    A_CONTROL_POINT,
    A_PROTOCOL_MODE,
    A_REPORT_IN, // reads of input reports return zeros
    A_KEYBOARD_OUT,
    A_MANUFACTURER,
    A_MODEL,
    A_FIRMWARE,
    A_PNP_ID,
    A_BATTERY,
    A_CTRL_INPUT,
    A_CTRL_EVENT,
};
#define ARG(x) ((void *)(uintptr_t)(x))

// Report Reference descriptors: report ID, type (1 input, 2 output).
static const uint8_t ref_kb_in[2] = {RHD_REPORT_KEYBOARD, 1};
static const uint8_t ref_kb_out[2] = {RHD_REPORT_KEYBOARD, 2};
static const uint8_t ref_mouse[2] = {RHD_REPORT_MOUSE, 1};
static const uint8_t ref_consumer[2] = {RHD_REPORT_CONSUMER, 1};
#if WITH_GLOBE
static const uint8_t ref_globe[2] = {RHD_REPORT_GLOBE, 1};
#endif
#if WITH_ABSOLUTE
static const uint8_t ref_absolute[2] = {RHD_REPORT_ABSOLUTE, 1};
#endif

static int access_cb(uint16_t conn, uint16_t attr, struct ble_gatt_access_ctxt *ctxt, void *arg);
static int ref_cb(uint16_t conn, uint16_t attr, struct ble_gatt_access_ctxt *ctxt, void *arg);

#define REPORT_REF(ref)                                                                                         \
    (struct ble_gatt_dsc_def[])                                                                                 \
    {                                                                                                           \
        {.uuid = BLE_UUID16_DECLARE(0x2908), .att_flags = BLE_ATT_F_READ | BLE_ATT_F_READ_ENC,                  \
         .access_cb = ref_cb, .arg = (void *)(ref)},                                                            \
            {0},                                                                                                \
    }

#define INPUT_REPORT(sub, ref)                                                                                  \
    {.uuid = BLE_UUID16_DECLARE(0x2A4D), .access_cb = access_cb, .arg = ARG(A_REPORT_IN),                       \
     .flags = BLE_GATT_CHR_F_READ | BLE_GATT_CHR_F_READ_ENC | BLE_GATT_CHR_F_NOTIFY,                            \
     .val_handle = &h_sub[sub], .descriptors = REPORT_REF(ref)}

static const struct ble_gatt_svc_def services[] = {
    {
        .type = BLE_GATT_SVC_TYPE_PRIMARY,
        .uuid = BLE_UUID16_DECLARE(0x180A), // Device Information
        .characteristics =
            (struct ble_gatt_chr_def[]){
                {.uuid = BLE_UUID16_DECLARE(0x2A29), .access_cb = access_cb, .arg = ARG(A_MANUFACTURER),
                 .flags = BLE_GATT_CHR_F_READ},
                {.uuid = BLE_UUID16_DECLARE(0x2A24), .access_cb = access_cb, .arg = ARG(A_MODEL),
                 .flags = BLE_GATT_CHR_F_READ},
                {.uuid = BLE_UUID16_DECLARE(0x2A26), .access_cb = access_cb, .arg = ARG(A_FIRMWARE),
                 .flags = BLE_GATT_CHR_F_READ},
                {.uuid = BLE_UUID16_DECLARE(0x2A50), .access_cb = access_cb, .arg = ARG(A_PNP_ID),
                 .flags = BLE_GATT_CHR_F_READ},
                {0},
            },
    },
    {
        .type = BLE_GATT_SVC_TYPE_PRIMARY,
        .uuid = BLE_UUID16_DECLARE(0x180F), // Battery
        .characteristics =
            (struct ble_gatt_chr_def[]){
                {.uuid = BLE_UUID16_DECLARE(0x2A19), .access_cb = access_cb, .arg = ARG(A_BATTERY),
                 .flags = BLE_GATT_CHR_F_READ | BLE_GATT_CHR_F_READ_ENC | BLE_GATT_CHR_F_NOTIFY,
                 .val_handle = &h_battery},
                {0},
            },
    },
    {
        .type = BLE_GATT_SVC_TYPE_PRIMARY,
        .uuid = BLE_UUID16_DECLARE(0x1812), // HID
        .characteristics =
            (struct ble_gatt_chr_def[]){
                {.uuid = BLE_UUID16_DECLARE(0x2A4A), .access_cb = access_cb, .arg = ARG(A_HID_INFO),
                 .flags = BLE_GATT_CHR_F_READ | BLE_GATT_CHR_F_READ_ENC},
                {.uuid = BLE_UUID16_DECLARE(0x2A4B), .access_cb = access_cb, .arg = ARG(A_REPORT_MAP),
                 .flags = BLE_GATT_CHR_F_READ | BLE_GATT_CHR_F_READ_ENC},
                {.uuid = BLE_UUID16_DECLARE(0x2A4C), .access_cb = access_cb, .arg = ARG(A_CONTROL_POINT),
                 .flags = BLE_GATT_CHR_F_WRITE_NO_RSP | BLE_GATT_CHR_F_WRITE_ENC},
                {.uuid = BLE_UUID16_DECLARE(0x2A4E), .access_cb = access_cb, .arg = ARG(A_PROTOCOL_MODE),
                 .flags = BLE_GATT_CHR_F_READ | BLE_GATT_CHR_F_READ_ENC | BLE_GATT_CHR_F_WRITE_NO_RSP |
                          BLE_GATT_CHR_F_WRITE_ENC},
                INPUT_REPORT(SUB_KEYBOARD, ref_kb_in),
                {.uuid = BLE_UUID16_DECLARE(0x2A4D), .access_cb = access_cb, .arg = ARG(A_KEYBOARD_OUT),
                 .flags = BLE_GATT_CHR_F_READ | BLE_GATT_CHR_F_READ_ENC | BLE_GATT_CHR_F_WRITE |
                          BLE_GATT_CHR_F_WRITE_NO_RSP | BLE_GATT_CHR_F_WRITE_ENC,
                 .descriptors = REPORT_REF(ref_kb_out)},
                INPUT_REPORT(SUB_MOUSE, ref_mouse),
                INPUT_REPORT(SUB_CONSUMER, ref_consumer),
#if WITH_GLOBE
                INPUT_REPORT(SUB_GLOBE, ref_globe),
#endif
#if WITH_ABSOLUTE
                INPUT_REPORT(SUB_ABSOLUTE, ref_absolute),
#endif
                // Boot protocol keyboard input and output, boot mouse input.
                {.uuid = BLE_UUID16_DECLARE(0x2A22), .access_cb = access_cb, .arg = ARG(A_REPORT_IN),
                 .flags = BLE_GATT_CHR_F_READ | BLE_GATT_CHR_F_READ_ENC | BLE_GATT_CHR_F_NOTIFY,
                 .val_handle = &h_sub[SUB_BOOT_KEYBOARD]},
                {.uuid = BLE_UUID16_DECLARE(0x2A32), .access_cb = access_cb, .arg = ARG(A_KEYBOARD_OUT),
                 .flags = BLE_GATT_CHR_F_READ | BLE_GATT_CHR_F_READ_ENC | BLE_GATT_CHR_F_WRITE |
                          BLE_GATT_CHR_F_WRITE_NO_RSP | BLE_GATT_CHR_F_WRITE_ENC},
                {.uuid = BLE_UUID16_DECLARE(0x2A33), .access_cb = access_cb, .arg = ARG(A_REPORT_IN),
                 .flags = BLE_GATT_CHR_F_READ | BLE_GATT_CHR_F_READ_ENC | BLE_GATT_CHR_F_NOTIFY,
                 .val_handle = &h_sub[SUB_BOOT_MOUSE]},
                {0},
            },
    },
    {
        .type = BLE_GATT_SVC_TYPE_PRIMARY,
        .uuid = &ctrl_svc_uuid.u,
        .characteristics =
            (struct ble_gatt_chr_def[]){
                {.uuid = &ctrl_input_uuid.u, .access_cb = access_cb, .arg = ARG(A_CTRL_INPUT),
                 .flags = CTRL_WRITE},
                {.uuid = &ctrl_event_uuid.u, .access_cb = access_cb, .arg = ARG(A_CTRL_EVENT),
                 .flags = CTRL_NOTIFY, .val_handle = &h_sub[SUB_EVENT]},
                {0},
            },
    },
    {0},
};

static conn_slot *slot_of(uint16_t conn)
{
    for (int i = 0; i < RHD_MAX_CONN; i++) {
        if (slots[i].used && slots[i].conn == conn) {
            return &slots[i];
        }
    }
    return NULL;
}

static int append(struct ble_gatt_access_ctxt *ctxt, const void *data, size_t len)
{
    return os_mbuf_append(ctxt->om, data, len) == 0 ? 0 : BLE_ATT_ERR_INSUFFICIENT_RES;
}

static int ref_cb(uint16_t conn, uint16_t attr, struct ble_gatt_access_ctxt *ctxt, void *arg)
{
    return append(ctxt, arg, 2);
}

static int access_cb(uint16_t conn, uint16_t attr, struct ble_gatt_access_ctxt *ctxt, void *arg)
{
    static const uint8_t zeros[RHD_KEYBOARD_REPORT_LEN] = {0};
    bool read = ctxt->op == BLE_GATT_ACCESS_OP_READ_CHR;
    switch ((uintptr_t)arg) {
    case A_HID_INFO: {
        // bcdHID 1.11, no country code, normally connectable.
        static const uint8_t info[4] = {0x11, 0x01, 0x00, 0x02};
        return append(ctxt, info, sizeof(info));
    }
    case A_REPORT_MAP: {
        size_t len;
        const uint8_t *map = rhd_report_map(WITH_GLOBE, WITH_ABSOLUTE, &len);
        return append(ctxt, map, len);
    }
    case A_CONTROL_POINT:
        return 0; // suspend and exit suspend: nothing to do
    case A_PROTOCOL_MODE:
        if (read) {
            return append(ctxt, &protocol_mode, 1);
        }
        if (OS_MBUF_PKTLEN(ctxt->om) == 1) {
            uint8_t v = ctxt->om->om_data[0];
            if (v <= 1) {
                protocol_mode = v;
                ESP_LOGI(TAG, "protocol mode %s", v ? "report" : "boot");
            }
        }
        return 0;
    case A_REPORT_IN:
        return read ? append(ctxt, zeros, sizeof(zeros)) : 0;
    case A_KEYBOARD_OUT:
        if (read) {
            return append(ctxt, &leds, 1);
        }
        if (OS_MBUF_PKTLEN(ctxt->om) >= 1) {
            leds = ctxt->om->om_data[0];
        }
        return 0;
    case A_MANUFACTURER:
        return append(ctxt, "RemoHop", 7);
    case A_MODEL:
        return append(ctxt, RHD_MODEL, strlen(RHD_MODEL));
    case A_FIRMWARE:
        return append(ctxt, RHD_FW_STRING, strlen(RHD_FW_STRING));
    case A_PNP_ID: {
        // Vendor ID source USB-IF, then vendor, product and version. 1209:0001
        // is a pid.codes test ID: a placeholder until RemoHop has its own.
        static const uint8_t pnp[7] = {0x02, 0x09, 0x12, 0x01, 0x00, RHD_FW_MINOR, RHD_FW_MAJOR};
        return append(ctxt, pnp, sizeof(pnp));
    }
    case A_BATTERY: {
        uint8_t level = 100;
        return append(ctxt, &level, 1);
    }
    case A_CTRL_EVENT:
        return 0; // reads return nothing; events are notified
    case A_CTRL_INPUT: {
        uint8_t buf[RHD_MAX_FRAME];
        uint16_t len = 0;
        if (OS_MBUF_PKTLEN(ctxt->om) > sizeof(buf)) {
            return BLE_ATT_ERR_INVALID_ATTR_VALUE_LEN;
        }
        if (ble_hs_mbuf_to_flat(ctxt->om, buf, sizeof(buf), &len) != 0) {
            return BLE_ATT_ERR_UNLIKELY;
        }
        conn_slot *s = slot_of(conn);
        if (s == NULL) {
            return BLE_ATT_ERR_UNLIKELY;
        }
        if (!rhd_on_frame((int)(s - slots), s->gen, conn, buf, len)) {
            // Queue full: tell the app which frame was dropped.
            uint8_t ev[RHD_HEADER_LEN + 2 + 4];
            uint8_t d[4] = {0, 0, 0, RHD_ERR_BUSY};
            if (len >= RHD_HEADER_LEN) {
                d[0] = buf[1];
                d[1] = buf[2];
            }
            rhd_writer w;
            rhd_writer_init(&w, ev, sizeof(ev), 0);
            rhd_writer_record(&w, RHD_EV_ERROR, d, sizeof(d));
            rhd_ble_send_event(conn, ev, w.len);
        }
        return 0;
    }
    }
    return BLE_ATT_ERR_UNLIKELY;
}

static int notify(uint16_t conn, uint16_t handle, const uint8_t *data, size_t len)
{
    // The host runs out of buffers when reports go faster than connection
    // events drain them: wait a little and try again.
    for (int tries = 0; tries < 50; tries++) {
        struct os_mbuf *om = ble_hs_mbuf_from_flat(data, len);
        if (om == NULL) {
            vTaskDelay(pdMS_TO_TICKS(2));
            continue;
        }
        int rc = ble_gatts_notify_custom(conn, handle, om);
        if (rc != BLE_HS_ENOMEM && rc != BLE_HS_EBUSY) {
            return rc;
        }
        vTaskDelay(pdMS_TO_TICKS(2));
    }
    return BLE_HS_ENOMEM;
}

bool rhd_ble_send_report(uint8_t id, const uint8_t *data, size_t len, uint16_t sender)
{
    int sub;
    const uint8_t *payload = data;
    size_t n = len;
    if (protocol_mode == 0) {
        // Boot protocol: only the keyboard and the first three mouse bytes.
        if (id == RHD_REPORT_KEYBOARD) {
            sub = SUB_BOOT_KEYBOARD;
        } else if (id == RHD_REPORT_MOUSE) {
            sub = SUB_BOOT_MOUSE;
            n = 3;
        } else {
            return false;
        }
    } else {
        static const int subs[] = {
            [RHD_REPORT_KEYBOARD] = SUB_KEYBOARD, [RHD_REPORT_MOUSE] = SUB_MOUSE,
            [RHD_REPORT_CONSUMER] = SUB_CONSUMER, [RHD_REPORT_GLOBE] = SUB_GLOBE,
            [RHD_REPORT_ABSOLUTE] = SUB_ABSOLUTE,
        };
        if (id == 0 || id >= sizeof(subs) / sizeof(subs[0])) {
            return false;
        }
        sub = subs[id];
    }
    uint16_t handle = h_sub[sub];
    if (handle == 0) {
        return false;
    }
    int targets = 0;
    bool sender_subscribed = false;
    for (int i = 0; i < RHD_MAX_CONN; i++) {
        conn_slot *s = &slots[i];
        if (!s->used || !s->secure || !(s->subs & (1u << sub))) {
            continue;
        }
        if (s->conn == sender) {
            sender_subscribed = true;
            continue;
        }
        if (notify(s->conn, handle, payload, n) == 0) {
            targets++;
        }
    }
    if (targets == 0 && sender_subscribed && notify(sender, handle, payload, n) == 0) {
        targets++;
    }
    return targets > 0;
}

void rhd_ble_send_event(uint16_t conn, const uint8_t *frame, size_t len)
{
    conn_slot *s = slot_of(conn);
    if (s == NULL || !(s->subs & (1u << SUB_EVENT))) {
        return;
    }
    notify(conn, h_sub[SUB_EVENT], frame, len);
}

int rhd_ble_bond_count(void)
{
    int n = 0;
    ble_store_util_count(BLE_STORE_OBJ_TYPE_PEER_SEC, &n);
    return n;
}

void rhd_ble_forget_all(void)
{
    ble_store_clear();
    known_bonds = 0;
}

static void advertise(void);

static int gap_event(struct ble_gap_event *event, void *arg)
{
    struct ble_gap_conn_desc desc;
    switch (event->type) {
    case BLE_GAP_EVENT_CONNECT:
        if (event->connect.status != 0) {
            advertise();
            return 0;
        }
        for (int i = 0; i < RHD_MAX_CONN; i++) {
            if (!slots[i].used) {
                slots[i] = (conn_slot){.used = true, .conn = event->connect.conn_handle, .gen = next_gen++};
                break;
            }
        }
        ESP_LOGI(TAG, "connected, handle %d", event->connect.conn_handle);
        // Ask for encryption at once: a bonded host resumes it, and HID
        // works only on an encrypted link.
        ble_gap_security_initiate(event->connect.conn_handle);
        advertise();
        return 0;

    case BLE_GAP_EVENT_DISCONNECT: {
        uint16_t conn = event->disconnect.conn.conn_handle;
        conn_slot *s = slot_of(conn);
        ESP_LOGI(TAG, "disconnected, handle %d, reason 0x%x", conn, event->disconnect.reason);
        if (s != NULL) {
            rhd_on_disconnect((int)(s - slots), s->gen);
            s->used = false;
        }
        advertise();
        return 0;
    }

    case BLE_GAP_EVENT_ADV_COMPLETE:
        advertise();
        return 0;

    case BLE_GAP_EVENT_ENC_CHANGE: {
        uint16_t conn = event->enc_change.conn_handle;
        if (event->enc_change.status != 0 || ble_gap_conn_find(conn, &desc) != 0) {
            ESP_LOGW(TAG, "encryption failed on %d: %d", conn, event->enc_change.status);
            return 0;
        }
        if (!desc.sec_state.bonded) {
            // Encryption without a bond would bypass the pairing window.
            ESP_LOGW(TAG, "peer %d encrypted without bonding; dropping it", conn);
            ble_gap_terminate(conn, BLE_ERR_REM_USER_CONN_TERM);
            return 0;
        }
        int bonds = rhd_ble_bond_count();
        if (bonds > known_bonds) {
            if (!rhd_pairing_mode()) {
                ESP_LOGW(TAG, "new bond outside pairing mode; deleting it");
                ble_store_util_delete_peer(&desc.peer_id_addr);
                ble_gap_terminate(conn, BLE_ERR_REM_USER_CONN_TERM);
                return 0;
            }
            ESP_LOGI(TAG, "new bond accepted");
            rhd_on_bonded();
        }
        known_bonds = bonds;
        conn_slot *s = slot_of(conn);
        if (s != NULL) {
            s->secure = true;
        }
        // HID wants a short connection interval: 11.25 to 15 ms.
        struct ble_gap_upd_params p = {
            .itvl_min = 9,
            .itvl_max = 12,
            .latency = 0,
            .supervision_timeout = 400,
        };
        ble_gap_update_params(conn, &p);
        return 0;
    }

    case BLE_GAP_EVENT_REPEAT_PAIRING:
        // A known peer wants to pair again. Outside pairing mode this could
        // be someone spoofing its address to overwrite the bond.
        if (!rhd_pairing_mode()) {
            ESP_LOGW(TAG, "repeat pairing refused outside pairing mode");
            return BLE_GAP_REPEAT_PAIRING_IGNORE;
        }
        if (ble_gap_conn_find(event->repeat_pairing.conn_handle, &desc) == 0) {
            ble_store_util_delete_peer(&desc.peer_id_addr);
            known_bonds = rhd_ble_bond_count();
        }
        return BLE_GAP_REPEAT_PAIRING_RETRY;

    case BLE_GAP_EVENT_SUBSCRIBE: {
        conn_slot *s = slot_of(event->subscribe.conn_handle);
        if (s == NULL) {
            return 0;
        }
        for (int i = 0; i < SUB_COUNT; i++) {
            if (h_sub[i] != 0 && h_sub[i] == event->subscribe.attr_handle) {
                if (event->subscribe.cur_notify) {
                    s->subs |= 1u << i;
                } else {
                    s->subs &= ~(1u << i);
                }
            }
        }
        return 0;
    }

    case BLE_GAP_EVENT_MTU:
        ESP_LOGI(TAG, "MTU %d on %d", event->mtu.value, event->mtu.conn_handle);
        return 0;

    case BLE_GAP_EVENT_CONN_UPDATE:
        if (ble_gap_conn_find(event->conn_update.conn_handle, &desc) == 0) {
            ESP_LOGI(TAG, "connection interval %d x 1.25 ms, latency %d", desc.conn_itvl, desc.conn_latency);
        }
        return 0;
    }
    return 0;
}

static void advertise(void)
{
    if (ble_gap_adv_active()) {
        return;
    }
    int used = 0;
    for (int i = 0; i < RHD_MAX_CONN; i++) {
        used += slots[i].used;
    }
    if (used >= RHD_MAX_CONN) {
        return;
    }
    struct ble_hs_adv_fields f = {0};
    f.flags = BLE_HS_ADV_F_DISC_GEN | BLE_HS_ADV_F_BREDR_UNSUP;
    f.appearance = 0x03C0; // generic HID
    f.appearance_is_present = 1;
    f.uuids16 = (ble_uuid16_t[]){BLE_UUID16_INIT(0x1812)};
    f.num_uuids16 = 1;
    f.uuids16_is_complete = 1;
    f.name = (uint8_t *)device_name;
    f.name_len = strlen(device_name);
    f.name_is_complete = 1;
    int rc = ble_gap_adv_set_fields(&f);
    if (rc != 0) {
        ESP_LOGE(TAG, "advertising data: %d", rc);
        return;
    }
    struct ble_hs_adv_fields rsp = {0};
    rsp.uuids128 = (ble_uuid128_t *)&ctrl_svc_uuid;
    rsp.num_uuids128 = 1;
    rsp.uuids128_is_complete = 1;
    rc = ble_gap_adv_rsp_set_fields(&rsp);
    if (rc != 0) {
        ESP_LOGE(TAG, "scan response: %d", rc);
        return;
    }
    struct ble_gap_adv_params p = {
        .conn_mode = BLE_GAP_CONN_MODE_UND,
        .disc_mode = BLE_GAP_DISC_MODE_GEN,
        .itvl_min = BLE_GAP_ADV_ITVL_MS(30),
        .itvl_max = BLE_GAP_ADV_ITVL_MS(60),
    };
    rc = ble_gap_adv_start(own_addr_type, NULL, BLE_HS_FOREVER, &p, gap_event, NULL);
    if (rc != 0) {
        ESP_LOGE(TAG, "advertising: %d", rc);
    }
}

static void on_sync(void)
{
    ble_hs_util_ensure_addr(0);
    ble_hs_id_infer_auto(0, &own_addr_type);
    uint8_t addr[6] = {0};
    ble_hs_id_copy_addr(own_addr_type, addr, NULL);
    snprintf(device_name, sizeof(device_name), "RemoHop %02X%02X", addr[1], addr[0]);
    ble_svc_gap_device_name_set(device_name);
    known_bonds = rhd_ble_bond_count();
    ESP_LOGI(TAG, "%s, %d bonded peer(s)", device_name, known_bonds);
    advertise();
}

static void on_reset(int reason)
{
    ESP_LOGE(TAG, "host reset, reason %d", reason);
}

// store_status refuses to evict an old bond for a new one outside pairing
// mode; in pairing mode the oldest bond makes room.
static int store_status(struct ble_store_status_event *event, void *arg)
{
    if (event->event_code == BLE_STORE_EVENT_OVERFLOW && !rhd_pairing_mode()) {
        return BLE_HS_ESTORE_CAP;
    }
    return ble_store_util_status_rr(event, arg);
}

static void host_task(void *param)
{
    nimble_port_run();
    nimble_port_freertos_deinit();
}

void rhd_ble_start(void)
{
    ESP_ERROR_CHECK(nimble_port_init());
    ble_hs_cfg.reset_cb = on_reset;
    ble_hs_cfg.sync_cb = on_sync;
    ble_hs_cfg.store_status_cb = store_status;
    // LE Secure Connections, bonding, no input or output on the dongle:
    // "Just Works" pairing. The app-level key covers what that lacks.
    ble_hs_cfg.sm_io_cap = BLE_SM_IO_CAP_NO_IO;
    ble_hs_cfg.sm_bonding = 1;
    ble_hs_cfg.sm_mitm = 0;
    ble_hs_cfg.sm_sc = 1;
    ble_hs_cfg.sm_our_key_dist = BLE_SM_PAIR_KEY_DIST_ENC | BLE_SM_PAIR_KEY_DIST_ID;
    ble_hs_cfg.sm_their_key_dist = BLE_SM_PAIR_KEY_DIST_ENC | BLE_SM_PAIR_KEY_DIST_ID;

    ble_svc_gap_init();
    ble_svc_gatt_init();
    ble_svc_gap_device_appearance_set(0x03C0);
    ESP_ERROR_CHECK(ble_gatts_count_cfg(services));
    ESP_ERROR_CHECK(ble_gatts_add_svcs(services));
    ble_store_config_init();
    nimble_port_freertos_init(host_task);
}
