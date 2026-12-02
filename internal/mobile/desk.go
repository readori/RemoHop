package mobile

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/desktop/assets"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/localui"
	"github.com/readori/RemoHop/internal/signal"
	"github.com/readori/RemoHop/internal/web"
)

// The iOS app on a Mac shows the desktop app's window, not the phone's
// screens: a sidebar with Home, Connect, Sessions, the guide and Settings,
// and each computer it is connected to in a tab of its own. That window is
// the desktop app's page (internal/desktop/assets), served here by a
// second loopback server (internal/localui, as the desktop app does) and
// backed by this core. The page runs in "viewer" mode: this device
// connects to others and is never connected to from it, so the parts
// about incoming connections, unattended access, updates (the App Store
// does those) and the tray are not shown.
//
// Each tab is an iframe of this core's gateway page (embed=1), which the
// gateway allows to be framed by this page's origin only
// (web.Config.FrameAncestor). The API answers the calls the page makes,
// with the desktop app's paths and JSON (internal/desktop/server.go);
// the ones about this device as a host are not there.

// DeskListener is what the desk page asks of the native app.
type DeskListener interface {
	// DeskLanguage: the language was chosen on the page ("", "en" or
	// "zh"; "" follows the system). The app keeps it with its own
	// language setting and calls SetDeskLanguage back.
	DeskLanguage(lang string)
	// DeskOpenURL: open an https page (remohop.com, Telegram) in the
	// browser.
	DeskOpenURL(url string)
	// DeskOpenSettings: show the app's own settings (rendezvous server
	// details, this device's name, diagnostics).
	DeskOpenSettings()
}

// deskFile keeps the page's own choices (its theme) in the configuration
// directory.
const deskFile = "desk.json"

// maxDeskPeersAge is how long the saved hosts' presence is shown before
// the rendezvous server is asked again (as in the desktop app).
const maxDeskPeersAge = 30 * time.Second

type deskServer struct {
	*localui.Server
	origin string

	mu       sync.Mutex
	listener DeskListener
	lang     string
	theme    string
	subs     map[chan struct{}]struct{}
	peers    []deskPeer
	peersAt  time.Time
	peersMod time.Time
	peersErr string
}

var (
	deskMu sync.Mutex
	desk   *deskServer
	// deskOrigin is the desk page's origin once it runs: the gateway lets
	// it frame the gateway's page (startLocked), and deskFrame tells the
	// page which origin it may frame. Both are guarded by mu.
	deskOrigin string
	deskFrame  func(origin string)
)

// originOf is "http://HOST:PORT" of a loopback URL.
func originOf(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return p.Scheme + "://" + p.Host
}

// DeskURL starts the desk page's server, if it does not run yet, and
// returns its URL (with its token, like the gateway's: hand it to the web
// view only). The gateway is started again if it runs without allowing
// this page to frame it, which only happens once, at start-up.
//
// The server lasts as long as the process. It is meant for the iOS app on
// a Mac, where the system does not take a running app's sockets away;
// on an iPhone the app keeps the phone's own screens.
func DeskURL() (string, error) {
	d, err := configDir()
	if err != nil {
		return "", err
	}
	deskMu.Lock()
	defer deskMu.Unlock()
	if desk == nil {
		ls, err := localui.New(assets.FS, quietLogger())
		if err != nil {
			return "", err
		}
		s := &deskServer{Server: ls, subs: map[chan struct{}]struct{}{}, lang: pendingDeskLang, listener: pendingDeskListener}
		u := ls.URL()
		s.origin = u[:strings.Index(u[len("http://"):], "/")+len("http://")]
		s.theme = loadDeskTheme(d)
		s.routes()
		go func() {
			if err := ls.Serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				quietLogger().Warn("desk page server stopped", "err", err)
			}
		}()
		desk = s
	}
	// The page may frame only the gateway's origin, which it learns from
	// the response that loads it: the gateway runs before that, and one
	// that started again on another port tells it (startLocked); the app
	// then loads the page again.
	gwLife.Lock()
	defer gwLife.Unlock()
	mu.Lock()
	restart := deskOrigin != desk.origin && gw != nil
	deskOrigin = desk.origin
	deskFrame = desk.SetFrameSrc
	mu.Unlock()
	if restart {
		stopLocked()
	}
	if srv := current(); srv != nil {
		desk.SetFrameSrc(originOf(srv.URL()))
	} else if _, err := startLocked(); err != nil {
		return "", err
	}
	return desk.URL(), nil
}

// SetDeskListener sets (nil clears) the receiver of the desk page's
// requests to the app.
func SetDeskListener(l DeskListener) {
	if s := deskOrNil(); s != nil {
		s.mu.Lock()
		s.listener = l
		s.mu.Unlock()
		return
	}
	deskMu.Lock()
	pendingDeskListener = l
	deskMu.Unlock()
}

// pendingDeskListener is a listener set before the server started.
var pendingDeskListener DeskListener

// SetDeskLanguage tells the desk page the app's language ("", "en" or
// "zh"; anything else counts as ""), at start and whenever it changes.
func SetDeskLanguage(lang string) {
	lang = deskLang(lang)
	deskMu.Lock()
	pendingDeskLang = lang
	s := desk
	deskMu.Unlock()
	if s != nil {
		s.mu.Lock()
		s.lang = lang
		s.mu.Unlock()
		s.changed()
	}
}

var pendingDeskLang string

func deskOrNil() *deskServer {
	deskMu.Lock()
	defer deskMu.Unlock()
	return desk
}

func deskLang(l string) string {
	switch l {
	case "en", "zh":
		return l
	}
	return ""
}

func loadDeskTheme(d string) string {
	b, err := os.ReadFile(filepath.Join(d, deskFile))
	if err != nil {
		return ""
	}
	var v struct {
		Theme string `json:"theme"`
	}
	if json.Unmarshal(b, &v) != nil {
		return ""
	}
	return deskTheme(v.Theme)
}

func deskTheme(t string) string {
	switch t {
	case "light", "dark":
		return t
	}
	return ""
}

func (s *deskServer) saveTheme(theme string) error {
	d, err := configDir()
	if err != nil {
		return err
	}
	b, _ := json.Marshal(map[string]string{"theme": theme})
	return os.WriteFile(filepath.Join(d, deskFile), b, 0o600)
}

func (s *deskServer) subscribe() (<-chan struct{}, func()) {
	c := make(chan struct{}, 1)
	s.mu.Lock()
	s.subs[c] = struct{}{}
	s.mu.Unlock()
	return c, func() {
		s.mu.Lock()
		delete(s.subs, c)
		s.mu.Unlock()
	}
}

func (s *deskServer) changed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

func (s *deskServer) notify() DeskListener {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		deskMu.Lock()
		s.listener = pendingDeskListener
		deskMu.Unlock()
	}
	return s.listener
}

// deskState is the desktop app's PageState (internal/desktop) as far as
// the page reads it in viewer mode; the parts about this device as a host
// are there, empty, so that nothing in the page trips over them.
type deskState struct {
	Version    string         `json:"version"`
	Setup      bool           `json:"setup"`
	Viewer     bool           `json:"viewer"`
	Lang       string         `json:"lang"`
	Theme      string         `json:"theme"`
	Server     deskServerInfo `json:"server"`
	Incoming   deskIncoming   `json:"incoming"`
	Trusted    []struct{}     `json:"trusted"`
	Timeout    int            `json:"ask_timeout"`
	Update     *struct{}      `json:"update"`
	FFmpeg     struct{}       `json:"ffmpeg"`
	UI         deskUI         `json:"ui"`
	Autostart  deskAutostart  `json:"autostart"`
	Unattended struct{}       `json:"unattended"`
}

type deskServerInfo struct {
	Mode   string `json:"mode"`
	Addr   string `json:"addr,omitempty"`
	Chosen bool   `json:"chosen"`
}

type deskIncoming struct {
	On       bool       `json:"on"`
	Phase    string     `json:"phase"`
	Sessions []struct{} `json:"sessions"`
	Requests []struct{} `json:"requests"`
}

type deskUI struct {
	Native   bool   `json:"native"`
	Engine   string `json:"engine,omitempty"`
	Tray     bool   `json:"tray"`
	Platform string `json:"platform"`
}

type deskAutostart struct {
	Available bool `json:"available"`
	On        bool `json:"on"`
}

const (
	serverOfficial = "official"
	serverCustom   = "custom"
	serverNone     = "none"
)

// deskServerChoice reads the rendezvous server choice the way the desktop
// app shows it: the official server, one's own, or none.
func deskServerChoice() deskServerInfo {
	d, err := configDir()
	if err != nil {
		return deskServerInfo{Mode: serverNone}
	}
	all, _ := config.AllIn(d)
	v := strings.TrimSpace(all[signal.SettingAddr])
	switch {
	case v == "":
		return deskServerInfo{Mode: serverNone, Chosen: all[signal.SettingNone] == "on"}
	case v == signal.OfficialAddr || v == signal.OfficialAddr+":"+strconv.Itoa(signal.DefaultPort):
		return deskServerInfo{Mode: serverOfficial, Addr: signal.OfficialAddr, Chosen: true}
	}
	return deskServerInfo{Mode: serverCustom, Addr: v, Chosen: true}
}

func (s *deskServer) state() deskState {
	s.mu.Lock()
	lang, theme := s.lang, s.theme
	s.mu.Unlock()
	return deskState{
		Version:  web.Version,
		Setup:    true,
		Viewer:   true,
		Lang:     lang,
		Theme:    theme,
		Server:   deskServerChoice(),
		Incoming: deskIncoming{Phase: "off", Sessions: []struct{}{}, Requests: []struct{}{}},
		Trusted:  []struct{}{},
		UI:       deskUI{Native: true, Engine: "WKWebView", Platform: runtime.GOOS},
	}
}

// deskPeer is the desktop app's Peer (internal/desktop/peers.go).
type deskPeer struct {
	Target   string     `json:"target"`
	Alias    string     `json:"alias,omitempty"`
	Name     string     `json:"name,omitempty"`
	Platform string     `json:"platform,omitempty"`
	Account  bool       `json:"account,omitempty"`
	Login    string     `json:"login"`
	Presence string     `json:"presence"`
	LastSeen *time.Time `json:"last_seen,omitempty"`
}

func deskClean(s string) string { return cli.Sanitize(auth.CleanText(s, auth.MaxTokenName)) }

// peersList lists the saved hosts, asking the rendezvous server which are
// online at most every 30 seconds unless refresh is set; a change to the
// saved hosts shows at once.
func (s *deskServer) peersList(ctx context.Context, refresh bool) ([]deskPeer, string) {
	d, err := configDir()
	if err != nil {
		return []deskPeer{}, err.Error()
	}
	var mod time.Time
	if fi, err := os.Stat(filepath.Join(d, dial.PeersFile)); err == nil {
		mod = fi.ModTime()
	}
	s.mu.Lock()
	if !refresh && s.peers != nil && time.Since(s.peersAt) < maxDeskPeersAge && mod.Equal(s.peersMod) {
		p, e := s.peers, s.peersErr
		s.mu.Unlock()
		return p, e
	}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	devs, err := dial.Devices(ctx, dial.DevicesOptions{Options: dial.Options{Dir: d, Logger: quietLogger()}})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peersMod = mod
	if err != nil {
		s.peersErr = cli.Sanitize(err.Error())
		if s.peers == nil {
			s.peers = []deskPeer{}
		}
		return s.peers, s.peersErr
	}
	out := make([]deskPeer, 0, len(devs))
	for _, v := range devs {
		if v.ThisDevice || v.Target == "" {
			continue
		}
		out = append(out, deskPeer{Target: v.Target, Alias: deskClean(v.Alias), Name: deskClean(v.Name), Platform: deskClean(v.Platform),
			Account: v.Account, Login: v.Login, Presence: v.Presence, LastSeen: v.LastSeen})
	}
	s.peers, s.peersAt, s.peersErr = out, time.Now(), ""
	return out, ""
}

func (s *deskServer) forgetPeers() {
	s.mu.Lock()
	s.peersAt = time.Time{}
	s.mu.Unlock()
}

// setServer is the desktop app's SetServer: "official", "custom" with
// addr, or "none".
func (s *deskServer) setServer(mode, addr string) error {
	addr = strings.TrimSpace(addr)
	none := ""
	switch mode {
	case serverOfficial:
		addr = signal.OfficialAddr
	case serverCustom:
		if addr == "" {
			return localui.Errorf("no_server", "enter the server address")
		}
		if err := checkRendezvous(addr); err != nil {
			return localui.Errorf("bad_server", err.Error())
		}
	case serverNone:
		addr, none = "", "on"
	default:
		return localui.Errorf("bad_request", "unknown server choice")
	}
	if err := SetSetting(signal.SettingAddr, addr); err != nil {
		return err
	}
	if err := config.Set(signal.SettingNone, none); err != nil {
		return err
	}
	s.forgetPeers()
	s.changed()
	return nil
}

// consoleURL is the gateway's page for target, to be shown in a tab of the
// desk page (embed=1); the gateway runs (it is started if needed) and the
// desk page may frame it.
func (s *deskServer) consoleURL(target string) (string, error) {
	d, err := configDir()
	if err != nil {
		return "", err
	}
	q := url.Values{}
	if t := cli.NormalizeTarget(strings.TrimSpace(target)); t != "" {
		if err := checkTarget(d, t); err != nil {
			return "", localui.Errorf("bad_target", err.Error())
		}
		q.Set("connect", t)
	}
	u, err := EnsureGateway()
	if err != nil {
		return "", err
	}
	s.SetFrameSrc(originOf(u))
	s.mu.Lock()
	lang, theme := s.lang, s.theme
	s.mu.Unlock()
	if lang != "" {
		q.Set("lang", lang)
	}
	if theme != "" {
		q.Set("theme", theme)
	}
	q.Set("app", "desktop")
	q.Set("embed", "1")
	q.Set("parent", s.origin)
	return u + "?" + q.Encode(), nil
}

// deskSitePage is one of the pages the page links to (Settings › About
// and Support, and the guide), as in the desktop app (sitePage in
// internal/desktop/update.go): the page cannot ask for anything else.
func deskSitePage(page, lang string) (string, error) {
	switch page {
	case "telegram":
		return "https://t.me/remohop", nil
	case "privacy", "terms", "licensing", "support", "docs/ai-agents":
	default:
		return "", localui.Errorf("bad_request", "unknown page")
	}
	if lang == "zh" {
		return "https://remohop.com/" + page + "/", nil
	}
	return "https://remohop.com/en/" + page + "/", nil
}

var errDeskUnsupported = localui.Errorf("unsupported", "not available in this app")

func (s *deskServer) routes() {
	s.Hello(func() map[string]any { return map[string]any{"state": s.state()} })
	s.Events("/api/events", func() any { return s.state() }, s.subscribe)
	type req struct {
		Mode    string `json:"mode"`
		Addr    string `json:"addr"`
		Lang    string `json:"lang"`
		Theme   string `json:"theme"`
		Target  string `json:"target"`
		Alias   string `json:"alias"`
		Refresh bool   `json:"refresh"`
		Count   int    `json:"count"`
	}
	post := func(path string, h func(r *http.Request, q req) (any, error)) {
		s.Post(path, true, func(r *http.Request, b json.RawMessage) (any, error) {
			var q req
			if len(b) > 0 {
				if err := json.Unmarshal(b, &q); err != nil {
					return nil, localui.Errorf("bad_request", "bad request")
				}
			}
			return h(r, q)
		})
	}
	post("/api/server", func(_ *http.Request, q req) (any, error) { return nil, s.setServer(q.Mode, q.Addr) })
	post("/api/lang", func(_ *http.Request, q req) (any, error) {
		l := deskLang(q.Lang)
		s.mu.Lock()
		s.lang = l
		s.mu.Unlock()
		if n := s.notify(); n != nil {
			n.DeskLanguage(l)
		}
		s.changed()
		return nil, nil
	})
	post("/api/theme", func(_ *http.Request, q req) (any, error) {
		t := deskTheme(q.Theme)
		if err := s.saveTheme(t); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.theme = t
		s.mu.Unlock()
		s.changed()
		return nil, nil
	})
	post("/api/peers", func(r *http.Request, q req) (any, error) {
		peers, errText := s.peersList(r.Context(), q.Refresh)
		return map[string]any{"peers": peers, "error": errText}, nil
	})
	// Discovery on the local network needs the multicast entitlement,
	// which the app does not have: the page leaves the list out.
	post("/api/lan", func(*http.Request, req) (any, error) {
		return map[string]any{"hosts": []struct{}{}, "error": ""}, nil
	})
	post("/api/peer/alias", func(_ *http.Request, q req) (any, error) {
		if err := SetAlias(q.Target, q.Alias); err != nil {
			return nil, localui.Errorf("bad_alias", err.Error())
		}
		s.forgetPeers()
		return nil, nil
	})
	post("/api/peer/forget", func(_ *http.Request, q req) (any, error) {
		_, err := Forget(q.Target)
		s.forgetPeers()
		return nil, err
	})
	post("/api/peer/password", func(_ *http.Request, q req) (any, error) {
		pw, err := SavedPassword(q.Target)
		if err != nil {
			return nil, localui.Errorf("no_password", err.Error())
		}
		return map[string]any{"password": pw}, nil
	})
	post("/api/peer/password/forget", func(_ *http.Request, q req) (any, error) {
		err := ForgetSavedPassword(q.Target)
		s.forgetPeers()
		return nil, err
	})
	post("/api/console", func(_ *http.Request, q req) (any, error) {
		u, err := s.consoleURL(q.Target)
		if err != nil {
			return nil, err
		}
		return map[string]any{"url": u}, nil
	})
	post("/api/console/close", func(_ *http.Request, q req) (any, error) {
		if srv := current(); srv != nil {
			srv.DisconnectTarget(cli.NormalizeTarget(strings.TrimSpace(q.Target)))
		}
		return nil, nil
	})
	post("/api/tabs", func(*http.Request, req) (any, error) { return nil, nil })
	post("/api/open-page", func(_ *http.Request, q req) (any, error) {
		u, err := deskSitePage(q.Target, deskLang(q.Lang))
		if err != nil {
			return nil, err
		}
		n := s.notify()
		if n == nil {
			return nil, errDeskUnsupported
		}
		n.DeskOpenURL(u)
		return nil, nil
	})
	post("/api/native/settings", func(*http.Request, req) (any, error) {
		n := s.notify()
		if n == nil {
			return nil, errDeskUnsupported
		}
		n.DeskOpenSettings()
		return nil, nil
	})
	s.Post("/api/", false, func(*http.Request, json.RawMessage) (any, error) {
		return nil, &localui.Error{Status: http.StatusNotFound, Code: "not_found", Message: "no such API call"}
	})
}
