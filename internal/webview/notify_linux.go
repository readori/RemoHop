package webview

// Notifications on Linux: the desktop's notification service
// (org.freedesktop.Notifications on the session bus), which GNOME, KDE and
// the others provide. Without one, nothing shows.

import (
	"sync"

	"github.com/godbus/dbus/v5"
)

var (
	notifyMu   sync.Mutex
	notifyConn *dbus.Conn
)

// Notify shows a notification. The call goes to the session bus off the
// UI thread; a failure is dropped (the window and the tray still say it).
func (a *gtkApp) Notify(title, text string) {
	go func() {
		notifyMu.Lock()
		defer notifyMu.Unlock()
		if notifyConn == nil {
			c, err := dbus.ConnectSessionBus()
			if err != nil {
				return
			}
			notifyConn = c
		}
		obj := notifyConn.Object("org.freedesktop.Notifications", "/org/freedesktop/Notifications")
		call := obj.Call("org.freedesktop.Notifications.Notify", 0,
			"RemoHop", uint32(0), a.cfg.AppID, title, text, []string{"default", ""},
			map[string]dbus.Variant{"desktop-entry": dbus.MakeVariant(a.cfg.AppID)}, int32(-1))
		if call.Err != nil {
			notifyConn.Close()
			notifyConn = nil
		}
	}()
}
