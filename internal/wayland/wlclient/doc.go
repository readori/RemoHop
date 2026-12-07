// Package wlclient is a minimal Wayland client: the wire protocol over the
// compositor's socket, the registry, and round trips. It knows no interface
// beyond wl_display, wl_registry and wl_callback; callers send requests and
// read events by opcode, as the protocol's XML defines them. It exists so
// that the host can use a compositor's own protocols (wlroots' virtual
// pointer and keyboard) without cgo and libwayland.
//
// Only Linux has an implementation.
package wlclient
