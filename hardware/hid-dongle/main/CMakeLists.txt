idf_component_register(
    SRCS "main.c" "ble.c" "engine.c" "proto.c" "pointer.c" "keymap.c" "auth.c" "sha256.c" "hid_desc.c"
    INCLUDE_DIRS "."
    PRIV_REQUIRES bt nvs_flash esp_driver_gpio esp_timer
)
