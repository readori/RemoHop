package desktop

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nativeui"
)

// The tray icons: the RemoHop mark in colour (Linux) and as a template
// (macOS draws only its alpha channel, in the menu bar's colour).
//
//go:embed assets/tray.png
var trayPNG []byte

//go:embed assets/tray-template.png
var trayTemplatePNG []byte

// The page's --bg in assets/style.css, light and dark: the main window
// shows it until the page has drawn, so it does not open white
// (TestPageBackgroundMatchesCSS keeps them in step).
const (
	pageBg     = "#f3f4f6"
	pageBgDark = "#0c0e12"
)

// nativeShell is the UI in native windows: the main window, a window per
// popped-out host, the "being controlled" banner and the tray icon.
type nativeShell struct {
	app  *App
	srv  *Server
	log  *slog.Logger
	info nativeui.Info

	ui     nativeui.App
	main   nativeui.Window
	banner nativeui.Window
	tray   bool

	mu      sync.Mutex
	names   []string
	quitted bool
	// shown: the main window is on screen, not put away in the tray.
	shown bool
}

func runNative(ctx context.Context, app *App, srv *Server, o runOptions, log *slog.Logger) error {
	info, err := nativeui.Probe()
	if err != nil {
		return err
	}
	data, _ := config.SubDir("webview")
	if data == "" {
		data = filepath.Join(app.Dir(), "webview")
	}
	checkWebViewData(data, log)
	sh := &nativeShell{app: app, srv: srv, log: log, info: info, shown: true}
	cfg := nativeui.Config{AppID: "remohop", DataDir: data, IconPNG: trayPNG, TemplatePNG: trayTemplatePNG,
		OnReopen: sh.Show, OnQuitRequest: sh.Quit}
	go func() {
		<-ctx.Done()
		sh.Quit()
	}()
	// The main window not opening (WebView2 failing to start, say) is
	// returned, so that the app goes on in a browser instead of quitting.
	var openErr error
	err = nativeui.Run(cfg, func(ui nativeui.App) {
		sh.ui = ui
		sh.tray = ui.SetTray(sh.trayMenu()) == nil
		w, err := ui.NewWindow(nativeui.Options{Title: "RemoHop", URL: srv.URL(),
			Width: pageWidth, Height: pageHeight, MinWidth: minWidth, MinHeight: minHeight, ScaleWidth: pageWidth, ScaleHeight: pageHeight,
			Hidden: o.hidden && sh.tray, OnClose: sh.onMainClose,
			Background: pageBg, DarkBackground: pageBgDark, Theme: app.Settings().Theme})
		if err != nil {
			log.Error("could not open the window", "err", err)
			openErr = err
			ui.SetTray(nil)
			ui.Quit()
			return
		}
		sh.main = w
		sh.setShown(!(o.hidden && sh.tray))
		srv.SetUI(sh)
		app.SetHooks(Hooks{
			Request:   sh.request,
			Sessions:  sh.setBanner,
			Restart:   sh.restart,
			Chat:      sh.chat,
			Talk:      sh.talk,
			Recording: sh.recording,
			Connected: sh.connected,
			Lang:      func(string) { ui.Dispatch(sh.refreshTray) },
		})
		log.Info("window open", "engine", info.Engine, "version", info.Version, "tray", sh.tray)
	})
	if err == nil {
		err = openErr
	}
	return err
}

// The size the pages are laid out for, which is also the size a window opens
// with, and the smallest a window can be made: 80% of it, the smallest zoom
// (nativeui.MinPageZoom). In between, and above, the page scales with the
// window.
const (
	pageWidth, pageHeight = 1280, 800
	minWidth, minHeight   = 1024, 640
)

// checkWebViewData makes sure this process can write the web view's data
// directory, and tries to repair its access list if it cannot: a
// directory left by a run with another elevation may not let this one in
// (see config.MakePrivate). Only an elevated run can repair it (a run
// without elevation may not change the list); the repair sets the same
// private list as the config directory's (this user, SYSTEM,
// Administrators), so it never lets anyone else in. What is still wrong
// is logged, with the folder's access list, for a report; the web view
// then says so itself when it fails to start, and the app goes on in a
// browser.
func checkWebViewData(dir string, log *slog.Logger) {
	err := config.CanWrite(dir)
	if err == nil {
		return
	}
	before := config.AccessReport(dir)
	if config.MakePrivate(dir) == nil && config.CanWrite(dir) == nil {
		log.Info("repaired the access list of the web view's data", "dir", dir, "was", before)
		return
	}
	log.Warn("the web view's data is not writable", "dir", dir, "err", err, "access", config.AccessReport(dir))
}

func (sh *nativeShell) trayMenu() *nativeui.Tray {
	sh.mu.Lock()
	names := sh.names
	sh.mu.Unlock()
	tip := st(sh.app, "tip")
	if len(names) > 0 {
		tip = fmt.Sprintf(st(sh.app, "controlled"), strings.Join(names, ", "))
	}
	return &nativeui.Tray{Tooltip: tip, OnActivate: sh.Show, Menu: []nativeui.MenuItem{
		{Label: st(sh.app, "show"), OnClick: sh.Show},
		{},
		{Label: st(sh.app, "quit"), OnClick: sh.Quit},
	}}
}

func (sh *nativeShell) refreshTray() {
	if sh.tray {
		sh.ui.SetTray(sh.trayMenu())
	}
}

// onMainClose: with a tray the window goes there and the app keeps
// running (incoming connections stay possible); without one, closing it
// quits.
func (sh *nativeShell) onMainClose() bool {
	if sh.tray {
		sh.main.Hide()
		sh.setShown(false)
		return false
	}
	sh.Quit()
	return false
}

func (sh *nativeShell) setShown(on bool) {
	sh.mu.Lock()
	sh.shown = on
	sh.mu.Unlock()
}

// Visible reports whether the main window is on screen (an upgrade
// restarts into the tray when it is not).
func (sh *nativeShell) Visible() bool {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.shown
}

// setBanner shows the "being controlled" banner while anyone is connected
// (for longer than a moment: Hooks.Sessions).
func (sh *nativeShell) setBanner(names []string) {
	sh.mu.Lock()
	sh.names = names
	sh.mu.Unlock()
	sh.ui.Dispatch(func() {
		sh.refreshTray()
		switch {
		case len(names) > 0 && sh.banner == nil:
			corner, mini, width, height := sh.bannerPlace()
			u := sh.srv.URL() + "overlay.html?corner=" + corner.String()
			if mini {
				u += "&mini=1"
			}
			w, err := sh.ui.NewWindow(nativeui.Options{Title: st(sh.app, "banner"), URL: u,
				Width: width, Height: height, Overlay: true, Corner: corner, OnClose: func() bool { return false }})
			if err == nil {
				sh.banner = w
			}
		case len(names) == 0 && sh.banner != nil:
			sh.banner.Close()
			sh.banner = nil
		}
	})
}

// The banner's sizes, full and folded into a tab on the screen's edge
// (overlay.html; a tab is at most nativeui.OverlayTabWidth wide, which is
// what puts it on the edge).
const (
	bannerWidth, bannerHeight = 412, 64
	bannerTabW, bannerTabH    = 24, 64
)

// bannerPlace is where the banner goes and how big it is, from the
// settings (App.SetBanner).
func (sh *nativeShell) bannerPlace() (c nativeui.Corner, mini bool, width, height int) {
	s := sh.app.Settings()
	c, _ = nativeui.ParseCorner(s.BannerCorner)
	if s.BannerMini {
		return c, true, bannerTabW, bannerTabH
	}
	return c, false, bannerWidth, bannerHeight
}

// PlaceBanner moves the banner to where the settings now say: the page
// was dragged to another corner of the screen, or folded or unfolded.
// Where the system cannot move it, it stays (and the next one opens
// there).
func (sh *nativeShell) PlaceBanner() {
	c, _, width, height := sh.bannerPlace()
	sh.ui.Dispatch(func() {
		if p, ok := sh.banner.(nativeui.Placer); ok && sh.banner != nil {
			p.Place(c, width, height)
		}
	})
}

// request brings the window up for a connection request, and says so
// from the tray as well: Windows does not let a program in the background
// come to the front (its task bar button flashes instead), and a window
// that was hidden in the tray may open behind others.
func (sh *nativeShell) request(r Request) {
	sh.Show()
	n, ok := sh.ui.(nativeui.Notifier)
	if !ok || !sh.tray {
		return
	}
	text := requestNote(sh.app, r)
	sh.ui.Dispatch(func() { n.Notify("RemoHop", text) })
}

// restart tells the person at the computer that a controller is
// restarting it, from the tray: the window may be hidden, and the
// computer goes away in a few seconds.
func (sh *nativeShell) restart(n hostd.RestartNotice) {
	nt, ok := sh.ui.(nativeui.Notifier)
	if !ok || !sh.tray {
		return
	}
	text := restartNote(sh.app, n)
	sh.ui.Dispatch(func() { nt.Notify("RemoHop", text) })
}

// chat says from the tray that a viewer wrote, while the window is
// hidden. The notice names who wrote, never what: the system may keep its
// notices (docs/design/session-chat.md).
func (sh *nativeShell) chat(name string) {
	n, ok := sh.ui.(nativeui.Notifier)
	if !ok || !sh.tray {
		return
	}
	text := chatNote(sh.app, name)
	sh.ui.Dispatch(func() { n.Notify("RemoHop", text) })
}

// talk says from the tray that a viewer started talking through this
// computer's speakers: the voice may come while the window is hidden.
func (sh *nativeShell) talk(name string) {
	n, ok := sh.ui.(nativeui.Notifier)
	if !ok || !sh.tray {
		return
	}
	text := talkNote(sh.app, name)
	sh.ui.Dispatch(func() { n.Notify("RemoHop", text) })
}

// recording says from the tray that the host records what a viewer sees
// of the screen: the window may be hidden.
func (sh *nativeShell) recording(name string) {
	n, ok := sh.ui.(nativeui.Notifier)
	if !ok || !sh.tray {
		return
	}
	text := recordingNote(sh.app, name)
	sh.ui.Dispatch(func() { n.Notify("RemoHop", text) })
}

// connected says from the tray that a device connected through the
// unattended-access service: the service asks nobody, so this and the
// banner are what the person at the computer sees of it.
func (sh *nativeShell) connected(name string) {
	n, ok := sh.ui.(nativeui.Notifier)
	if !ok || !sh.tray {
		return
	}
	text := connectedNote(sh.app, name)
	sh.ui.Dispatch(func() { n.Notify("RemoHop", text) })
}

func (sh *nativeShell) Show() {
	sh.setShown(true)
	sh.ui.Dispatch(func() {
		if sh.main != nil {
			sh.main.Show()
		}
	})
}

func (sh *nativeShell) Hide() {
	sh.ui.Dispatch(func() {
		if sh.main != nil && sh.tray {
			sh.main.Hide()
			sh.setShown(false)
		}
	})
}

func (sh *nativeShell) PopOut(url, title string) error {
	sh.ui.Dispatch(func() {
		if _, err := sh.ui.NewWindow(nativeui.Options{Title: title, URL: url,
			Width: pageWidth, Height: pageHeight, MinWidth: minWidth, MinHeight: minHeight, ScaleWidth: pageWidth, ScaleHeight: pageHeight}); err != nil {
			sh.log.Error("could not open a window", "err", err)
		}
	})
	return nil
}

func (sh *nativeShell) Quit() {
	sh.mu.Lock()
	done := sh.quitted
	sh.quitted = true
	sh.mu.Unlock()
	if !done && sh.ui != nil {
		sh.ui.Quit()
	}
}

func (sh *nativeShell) Info() UIInfo {
	return UIInfo{Native: true, Engine: sh.info.Engine, Tray: sh.tray, Platform: platform()}
}
