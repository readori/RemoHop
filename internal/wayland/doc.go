// Package wayland reaches the screen and the input of a Wayland desktop
// through the compositor's D-Bus API. A Wayland client cannot read the
// screen or send input to other clients the way an X11 client can; the
// compositor offers both itself, and hands the picture over as a PipeWire
// stream. See docs/design/wayland-host.md.
//
// Only Linux has an implementation, with two backends. GNOME's: Mutter's
// org.gnome.Mutter.ScreenCast and org.gnome.Mutter.RemoteDesktop, which is
// what GNOME's own portal backend and gnome-remote-desktop use. And the
// desktop portal's (org.freedesktop.portal.ScreenCast and
// .RemoteDesktop), which KDE Plasma, sway and Hyprland offer, and which
// asks the user in a dialog.
//
// The wlroots and Hyprland portals record the screen but take no input.
// On those compositors WlrInput sends input through their own Wayland
// protocols (a virtual pointer and keyboard), over a Wayland connection of
// its own (package wlclient).
package wayland
