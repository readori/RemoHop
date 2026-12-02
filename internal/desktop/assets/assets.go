// Package assets is the desktop app's page: index.html, its script, styles,
// icons and the user guide. The desktop app (internal/desktop) serves it,
// and so does the iOS app when it runs on a Mac (internal/mobile, desk.go),
// which gives it the desktop app's window instead of the phone's screens.
package assets

import "embed"

// FS holds the page's files at its root (index.html, app.js, ...).
//
//go:embed *.html *.js *.css *.md *.svg
var FS embed.FS

// TrayPNG and TrayTemplatePNG are the tray icons (a colour one, and the
// black template macOS tints for its menu bar).
var (
	//go:embed tray.png
	TrayPNG []byte
	//go:embed tray-template.png
	TrayTemplatePNG []byte
)
