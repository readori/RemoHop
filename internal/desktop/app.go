package desktop

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/ffmpeg"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nativeui"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/signal"
	ua "github.com/readori/RemoHop/internal/unattended"
	"github.com/readori/RemoHop/internal/update"
	"github.com/readori/RemoHop/internal/web"
)

// AskTimeout is how long a connection request waits for an answer.
const AskTimeout = 60 * time.Second

// Phases of "This computer".
const (
	PhaseOff        = "off"       // incoming connections are switched off
	PhaseStarting   = "starting"  // host running, not registered yet
	PhaseReady      = "ready"     // reachable: ID (or address) and password known
	PhaseError      = "error"     // the host could not start
	PhaseElsewhere  = "elsewhere" // another RemoHop host serves this computer (the service, a terminal)
	PhaseNoServer   = "no_server" // ready, but without a rendezvous server: reachable by address only
	serverOfficial  = "official"
	serverCustom    = "custom"
	serverNone      = "none"
	defaultPort     = "21116"
	maxPeersRefresh = 30 * time.Second
)

// Config configures an App.
type Config struct {
	// Dir is the remohop config directory; empty means the default.
	Dir string
	// Signal overrides the configured rendezvous server (--signal).
	Signal string
	Logger *slog.Logger
	// AskTimeout defaults to the package's AskTimeout.
	AskTimeout time.Duration
	// UIOrigin is the origin of the app's own page, which shows the
	// console of each host in a frame (web.Config.FrameAncestor).
	UIOrigin string

	// Seams for tests.
	Host     func(*hostd.Config)
	Gateway  func(*web.Config)
	NoSignal bool
	Now      func() time.Time
	// LANBrowse replaces the look at the local network (dial.DiscoverLAN).
	LANBrowse func(ctx context.Context, dir string) ([]dial.LANHost, error)
	// The update check (update.go): the version file's address (empty:
	// update.URL), the HTTP client, the first check's delay and the
	// interval. NoUpdateCheck leaves the check out altogether.
	UpdateURL     string
	UpdateClient  *http.Client
	UpdateDelay   time.Duration
	UpdateEvery   time.Duration
	NoUpdateCheck bool
	// One-click upgrades: the release download address (update.Fetcher
	// Base), the trusted keys and what restarts the program; the defaults
	// are GitHub, update.Keys and restartInto.
	UpdateBase    string
	UpdateKeys    []ed25519.PublicKey
	UpdateRestart func(update.Plan) error
	UpdatePlan    *update.Plan // what an upgrade replaces (tests); default: this program
	// Installing updates automatically (autoupdate.go): how long nothing
	// must go on before a downloaded release goes in place (default a
	// minute; negative: at once) and how often the app looks (a minute).
	UpdateIdle     time.Duration
	UpdateIdlePoll time.Duration
	// FFmpeg finds and installs the ffmpeg screen sharing needs; nil
	// means the real one.
	FFmpeg *ffmpeg.Installer
}

// Hooks are how the window shell learns what needs the user's attention.
// They run on the App's goroutines and must not block.
type Hooks struct {
	// Request: a connection request arrived (bring the window up).
	Request func(r Request)
	// Sessions: who is connected changed (the "being controlled" banner
	// and the tray). names is empty when nobody is. A device counts once
	// it has been connected for briefSession.
	Sessions func(names []string)
	// Lang: the user picked a language.
	Lang func(lang string)
	// Restart: a controller had this computer restart, which happens in
	// a few seconds (the shell says so from the tray).
	Restart func(n hostd.RestartNotice)
	// Chat: a viewer wrote while the window is hidden; name is who.
	Chat func(name string)
	// Talk: a viewer started talking through this computer's speakers
	// (the shell says so from the tray); name is who.
	Talk func(name string)
	// Recording: the host started recording what a viewer sees of the
	// screen (a grant that records; the shell says so from the tray);
	// name is who views.
	Recording func(name string)
	// Connected: a device connected through the unattended-access
	// service, which asks nobody and has no window of its own (the shell
	// says so from the tray), and has been for briefSession; name is who.
	Connected func(name string)
}

// App is the desktop app's state and logic: this computer's host, the
// connection requests, the gateway behind the console, the address book.
// The UI server (server.go) shows and drives it.
type App struct {
	cfg Config
	log *slog.Logger
	dir string

	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	settings  Settings
	hooks     Hooks
	subs      map[chan struct{}]struct{}
	phase     string
	errCode   string
	errText   string
	otherID   string
	svcServes bool // the Windows unattended-access service serves this computer (startHost)
	// front: host is the front end of the host that serves this computer
	// (startFront): it has no ID of its own, and adds the app's password
	// and its question to the serving host's ID.
	front bool
	// startGen counts the starts and stops of the app's host, so that one
	// that waited (waitForService) can tell that it is no longer wanted.
	startGen  int
	host      *hostd.Host
	hostStop  context.CancelFunc
	hostDone  chan struct{}
	started   time.Time
	server    string
	firstSeen map[int]bool // approval N -> the device never asked before
	// chatNoticed: chat threads the tray told of while the window was
	// hidden (chat.go).
	chatNoticed map[int]bool
	lastNames   string
	// elsewhereSessions' last reading.
	elseMu   sync.Mutex
	elseAt   time.Time
	elseList []ServiceSession
	elseMore int
	elseID   string
	// totpSetup is a two-step secret shown for setup, not yet confirmed
	// (totp.go).
	totpSetup *hostd.TOTPSetup

	gw        *web.Server
	gwDone    chan error
	onGateway func(origin string) // the UI server lets the page frame it

	peersMu sync.Mutex
	peers   []Peer
	peersAt time.Time
	// peersMtime is the saved-peers file's modification time when peers
	// was made.
	peersMtime time.Time
	peersErr   string

	// The last look at the local network (lan.go).
	lanMu sync.Mutex
	lan   []LANPeer
	lanAt time.Time

	upd updateInfo
	// quit ends the app (the shell's Quit, set by the UI server); hidden
	// reports whether its window is in the tray. An upgrade restarts
	// with them.
	quit   func()
	hidden func() bool
	// testActivity replaces activityNow in tests.
	testActivity func() activity
	// svcRestarted: the background service was looked at after an
	// upgrade (autoLoop's goroutine only).
	svcRestarted bool
	// giveBackAt is when the app may try again to give the computer back
	// to its service (giveBack; autoLoop's goroutine only).
	giveBackAt time.Time

	ffmpeg *ffmpeg.Installer
}

// NewApp loads the settings. Start brings things up.
func NewApp(cfg Config) (*App, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.AskTimeout <= 0 {
		cfg.AskTimeout = AskTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	dir := cfg.Dir
	if dir == "" {
		d, err := config.Dir()
		if err != nil {
			return nil, err
		}
		dir = d
	}
	st, err := loadSettings(dir)
	if err != nil {
		cfg.Logger.Warn("the app's settings could not be read; starting with defaults", "err", err)
	}
	a := &App{cfg: cfg, log: cfg.Logger, dir: dir, settings: st, phase: PhaseOff,
		subs: map[chan struct{}]struct{}{}, firstSeen: map[int]bool{}, chatNoticed: map[int]bool{}, upd: newUpdateInfo(cli.Version)}
	if cfg.UpdatePlan != nil {
		a.upd.method, a.upd.plan, a.upd.planOK = update.Method{Kind: update.KindDownload}, *cfg.UpdatePlan, true
	}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	a.ffmpeg = cfg.FFmpeg
	if a.ffmpeg == nil {
		a.ffmpeg = &ffmpeg.Installer{}
	}
	a.ffmpeg.OnChange = a.wake
	return a, nil
}

// SetHooks sets the shell's hooks.
func (a *App) SetHooks(h Hooks) {
	a.mu.Lock()
	a.hooks = h
	a.mu.Unlock()
}

// Dir is the config directory the app uses.
func (a *App) Dir() string { return a.dir }

// Settings returns a copy of the settings.
func (a *App) Settings() Settings {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.settings
	s.Trusted = append([]TrustedDevice(nil), s.Trusted...)
	s.Seen = nil
	return s
}

// update changes the settings under the lock and saves them.
func (a *App) update(fn func(s *Settings)) error {
	a.mu.Lock()
	fn(&a.settings)
	s := a.settings
	a.mu.Unlock()
	err := saveSettings(a.dir, s)
	if err != nil {
		a.log.Warn("could not save the app's settings", "err", err)
	}
	a.wake()
	return err
}

// Subscribe returns a channel that receives whenever the state may have
// changed, and a function that ends the subscription.
func (a *App) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	a.mu.Lock()
	a.subs[ch] = struct{}{}
	a.mu.Unlock()
	return ch, func() {
		a.mu.Lock()
		delete(a.subs, ch)
		a.mu.Unlock()
	}
}

func (a *App) wake() {
	a.mu.Lock()
	for ch := range a.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	a.mu.Unlock()
}

// Start starts the gateway behind the console and, if incoming
// connections are on, this computer's host.
func (a *App) Start() error {
	if err := a.startGateway(); err != nil {
		return err
	}
	a.mu.Lock()
	on := a.settings.Incoming
	a.mu.Unlock()
	switch {
	case on && a.serviceWanted():
		go a.startHost() // which may wait for the service
	case on:
		a.startHost()
	}
	go a.watchSessions()
	a.watchChat()
	a.upgradeFFmpeg()
	a.cleanupUpdate()
	if !a.cfg.NoUpdateCheck {
		go a.updateLoop()
	}
	go a.autoLoop()
	a.mu.Lock()
	if to := a.settings.UpdatedTo; to != "" && to == a.upd.current {
		a.log.Info("update: this is the version put in place", "version", to)
	}
	a.mu.Unlock()
	return nil
}

// Stop ends every incoming session, takes the host offline and closes the
// gateway (and with it the connections to other computers).
func (a *App) Stop() {
	a.stopHost()
	a.cancel()
	a.mu.Lock()
	gw, done := a.gw, a.gwDone
	a.gw = nil
	a.mu.Unlock()
	if gw != nil {
		gw.Close()
		<-done
	}
}

func (a *App) startGateway() error {
	wc := web.Config{Listen: "127.0.0.1:0", ConfigDir: a.cfg.Dir, Persistent: true, Logger: a.log, FrameAncestor: a.cfg.UIOrigin,
		OpenDocument: a.openPrinted}
	if a.cfg.Gateway != nil {
		a.cfg.Gateway(&wc)
	}
	gw, err := web.New(wc)
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- gw.Serve(a.ctx) }()
	go watchWake(a.ctx, gw.CheckSessions)
	a.mu.Lock()
	a.gw, a.gwDone = gw, done
	a.mu.Unlock()
	if a.onGateway != nil {
		u, _ := url.Parse(gw.URL())
		a.onGateway(u.Scheme + "://" + u.Host)
	}
	return nil
}

// ConsoleURL is the address of the console (the web client's page in the
// in-process gateway), connecting to target if it is not empty.
func (a *App) ConsoleURL(target string) (string, error) {
	a.mu.Lock()
	gw := a.gw
	lang, theme := a.settings.Lang, a.settings.Theme
	a.mu.Unlock()
	if gw == nil {
		return "", errors.New("the console is not running")
	}
	u := gw.URL()
	q := url.Values{}
	if t := cli.NormalizeTarget(strings.TrimSpace(target)); t != "" {
		if err := checkTarget(t); err != nil {
			return "", err
		}
		q.Set("connect", t)
	}
	if lang != "" {
		q.Set("lang", lang)
	}
	if theme != "" {
		q.Set("theme", theme)
	}
	q.Set("app", "desktop")
	if a.cfg.UIOrigin != "" {
		q.Set("embed", "1")
		q.Set("parent", a.cfg.UIOrigin)
	}
	return u + "?" + q.Encode(), nil
}

// CloseConsole ends the sessions to target (its tab was closed).
func (a *App) CloseConsole(target string) {
	a.mu.Lock()
	gw := a.gw
	a.mu.Unlock()
	if gw != nil {
		gw.DisconnectTarget(cli.NormalizeTarget(strings.TrimSpace(target)))
	}
}

// checkTarget accepts what the connect field may hold: a 9-digit ID, a
// saved name, or host:port.
func checkTarget(t string) error {
	if len(t) > 255 {
		return Errorf("bad_target", "that is not an ID or an address")
	}
	for _, r := range t {
		if r <= ' ' || r == '/' || r == '\\' || r == '?' || r == '#' || r == '@' {
			return Errorf("bad_target", "that is not an ID or an address")
		}
	}
	return nil
}

// --- this computer -----------------------------------------------------------

// SetIncoming switches incoming connections on or off. Off ends every
// incoming session.
func (a *App) SetIncoming(on bool) error {
	if err := a.update(func(s *Settings) { s.Incoming = on }); err != nil {
		return err
	}
	if on {
		// Look for ffmpeg afresh: it may have been installed meanwhile.
		a.ffmpeg.Refresh()
		a.startHost()
	} else {
		a.stopHost()
	}
	return nil
}

func (a *App) startHost() {
	a.mu.Lock()
	if a.host != nil {
		a.mu.Unlock()
		return
	}
	a.phase, a.errCode, a.errText, a.otherID, a.svcServes = PhaseStarting, "", "", "", false
	a.startGen++
	gen := a.startGen
	a.mu.Unlock()
	a.wake()

	// On Windows the unattended-access service has an identity of its
	// own, which StartExclusive below does not see: while it runs, it is
	// the one that serves this computer, as it is on macOS and Linux,
	// and the app's host (another ID, gone when the app quits) stays off.
	if a.serviceRuns() {
		a.mu.Lock()
		a.phase, a.otherID, a.svcServes = PhaseElsewhere, signal.FormatID(a.settings.ServiceID), true
		a.mu.Unlock()
		a.log.Info("the unattended-access service serves this computer")
		a.wake()
		a.startFront(serviceDir())
		return
	}

	if !a.waitForService(gen) {
		return // switched off, or started again, meanwhile
	}

	hc := a.hostConfig()
	if !a.cfg.NoSignal {
		addr, opts, err := signal.Resolve(a.cfg.Signal)
		switch {
		case errors.Is(err, signal.ErrNotConfigured):
			// No server: reachable by address only.
		case err != nil:
			a.fail("start_failed", err)
			return
		default:
			if addr == "" {
				addr = signal.Display("", opts)
			}
			hc.Signal, hc.SignalOptions = addr, opts
		}
	}
	if a.cfg.Dir == "" {
		if s, err := config.All(); err == nil {
			hc.Listen = s[hostd.SettingListen]
		}
	}
	if a.cfg.Host != nil {
		a.cfg.Host(&hc)
	}
	h, release, err := hostd.StartExclusive(hc)
	if err != nil {
		if e, ok := errors.AsType[*hostd.AlreadyRunningError](err); ok {
			a.mu.Lock()
			a.phase, a.otherID = PhaseElsewhere, signal.FormatID(e.Status.ID)
			a.mu.Unlock()
			a.log.Info("another RemoHop host serves this computer", "id", e.Status.ID)
			a.wake()
			// It runs on this user's settings folder (the service on
			// macOS and Linux, or `remohop host` in a terminal).
			a.startFront(a.dir)
			return
		}
		a.fail("start_failed", err)
		return
	}
	h.OnChange(a.wake)
	ctx, stop := context.WithCancel(a.ctx)
	done := make(chan struct{})
	a.mu.Lock()
	a.host, a.hostStop, a.hostDone, a.started, a.server = h, stop, done, a.cfg.Now(), hc.Signal
	a.mu.Unlock()
	go func() {
		defer close(done)
		err := h.Run(ctx)
		release()
		a.mu.Lock()
		if a.host == h {
			a.host = nil
		}
		a.mu.Unlock()
		if ctx.Err() == nil {
			if err == nil {
				err = errors.New("the host stopped unexpectedly")
			}
			a.fail("start_failed", err)
		}
		a.wake()
	}()
	a.log.Info("incoming connections on", "server", hc.Signal)
	a.wake()
}

// hostConfig is what the app's host is in every case: the host of someone
// sitting at the computer, who is asked about every connection.
func (a *App) hostConfig() hostd.Config {
	hc := hostd.Config{
		Dir:        a.cfg.Dir,
		AskTimeout: a.cfg.AskTimeout,
		NoPairing:  true,
		Control:    true,
		Logger:     a.log,
		OnApproval: a.onApproval,
		OnRestart:  a.onRestart,
		OnNotice:   a.onNotice,
		Overrides:  &hostd.Overrides{AskAll: true, TempPasswordOnly: true},
	}
	a.mu.Lock()
	hc.Password = a.settings.OwnPassword
	a.mu.Unlock()
	return hc
}

// startFront runs the app's host as the front end of the host that serves
// this computer from the settings folder serving (hostd, front.go). That
// host keeps the computer's one ID. The app adds what it always offered the
// person at the computer: a password to read out, and a question on the
// screen before anyone gets in with it. A connection made with that
// password is served by the app, as this user; the serving host's own
// password goes on working as before.
//
// The phase stays PhaseElsewhere. Without a front end (a serving host from
// before there was one, or one that cannot lend its ID) the page says, as
// it did, that the other host serves the computer.
func (a *App) startFront(serving string) {
	hc := a.hostConfig()
	hc.FrontOf = serving
	if a.cfg.Host != nil {
		a.cfg.Host(&hc)
	}
	h, err := hostd.New(hc)
	if err != nil {
		a.log.Warn("the app could not add its password to the ID of the host that serves this computer", "err", err)
		return
	}
	h.OnChange(a.wake)
	ctx, stop := context.WithCancel(a.ctx)
	done := make(chan struct{})
	a.mu.Lock()
	if a.host != nil || a.phase != PhaseElsewhere {
		// Switched off, or started again, meanwhile.
		a.mu.Unlock()
		stop()
		go h.Run(ctx) // a host is closed by running it to its end
		return
	}
	a.host, a.hostStop, a.hostDone, a.started, a.server, a.front = h, stop, done, a.cfg.Now(), "", true
	a.mu.Unlock()
	go func() {
		defer close(done)
		if err := h.Run(ctx); err != nil {
			a.log.Warn("the app's front end stopped", "err", err)
		}
		a.mu.Lock()
		if a.host == h {
			a.host, a.front = nil, false
		}
		a.mu.Unlock()
		a.wake()
	}()
	a.wake()
}

func (a *App) fail(code string, err error) {
	a.mu.Lock()
	a.phase, a.errCode, a.errText = PhaseError, code, err.Error()
	a.mu.Unlock()
	a.log.Error("incoming connections could not start", "err", err)
	a.wake()
}

func (a *App) stopHost() {
	a.mu.Lock()
	stop, done := a.hostStop, a.hostDone
	a.startGen++
	a.host, a.hostStop, a.hostDone, a.front = nil, nil, nil, false
	a.phase, a.errCode, a.errText, a.otherID, a.svcServes = PhaseOff, "", "", "", false
	a.mu.Unlock()
	if stop != nil {
		stop()
		<-done
		a.log.Info("incoming connections off")
	}
	a.wake()
}

// restartHost applies a new rendezvous server.
func (a *App) restartHost() {
	a.mu.Lock()
	on := a.settings.Incoming
	a.mu.Unlock()
	if on {
		a.stopHost()
		a.startHost()
	}
}

func (a *App) running() (*hostd.Host, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.host == nil {
		return nil, Errorf("not_running", "incoming connections are off")
	}
	return a.host, nil
}

// onApproval runs for each login (or access request) that waits for the
// user. A remembered device is let in at once with the access chosen when
// it was remembered; everything else waits for the user, and the shell is
// told so it can bring the window up.
func (a *App) onApproval(p hostd.Approval) {
	now := a.cfg.Now()
	a.mu.Lock()
	h := a.host
	t, trusted := a.settings.trusted(p.Identity)
	login := len(p.Access) == 0 && p.Action == ""
	if login && !trusted {
		a.firstSeen[p.N] = !a.settings.see(p.Identity, now)
	}
	hook := a.hooks.Request
	a.mu.Unlock()
	if login {
		a.update(func(*Settings) {}) // save what see() recorded
	}
	if login && trusted && h != nil {
		if err := h.DecideWith(p.N, true, features(t.Control, t.Files)); err == nil {
			a.log.Info("a remembered device connected", "identity", p.Identity, "control", t.Control, "files", t.Files)
			a.wake()
			return
		}
	}
	a.wake()
	if hook != nil {
		hook(a.requestOf(p, now))
	}
}

// onRestart runs when a controller's restart of this computer was
// accepted: the shell shows a notice for the seconds before it happens.
func (a *App) onRestart(n hostd.RestartNotice) {
	a.mu.Lock()
	hook := a.hooks.Restart
	a.mu.Unlock()
	a.log.Info("a controller is restarting this computer", "client", n.Who, "at", n.At)
	if hook != nil {
		hook(n)
	}
}

// onNotice runs when a session starts or stops doing something the
// person at the computer should know of while it goes on: a viewer
// talking through the speakers, a remote desktop session being recorded
// (a grant that records). The shell says so from the tray when it starts
// (the window may be hidden); the host's audit log has both ends.
func (a *App) onNotice(n hostd.Notice) {
	if n.Kind == hostd.NoticeRecording {
		a.onRecording(n)
		return
	}
	if n.Kind != hostd.NoticeTalk {
		return
	}
	if !n.On {
		a.log.Info("a viewer stopped talking through this computer's speakers", "client", n.Who)
		return
	}
	a.log.Info("a viewer is talking through this computer's speakers", "client", n.Who)
	a.mu.Lock()
	hook := a.hooks.Talk
	a.mu.Unlock()
	if hook != nil {
		hook(n.Who)
	}
}

// onRecording is onNotice for a remote desktop session that the host
// records.
func (a *App) onRecording(n hostd.Notice) {
	if !n.On {
		a.log.Info("a remote desktop session's recording ended", "client", n.Who)
		return
	}
	a.log.Info("a remote desktop session is being recorded on this computer", "client", n.Who)
	a.mu.Lock()
	hook := a.hooks.Recording
	a.mu.Unlock()
	if hook != nil {
		hook(n.Who)
	}
}

// features is what a login gets: the screen, system information and chat
// always (that is what "view only" means), mouse and keyboard with
// control, files and the clipboard with files.
func features(control, files bool) []perm.Feature {
	f := []perm.Feature{perm.Screen, perm.Info, perm.Chat}
	if control {
		f = append(f, perm.Input)
	}
	if files {
		f = append(f, perm.File, perm.Clip)
	}
	return f
}

// Decide answers request n. For a login, control and files are what the
// device may do (unknown devices are offered view only), and remember
// trusts it for the next time. For an access request, allow grants what it
// asked for.
func (a *App) Decide(n int, allow, control, files, remember bool) error {
	h, err := a.running()
	if err != nil {
		return err
	}
	var p *hostd.Approval
	for _, x := range h.Pending() {
		if x.N == n {
			p = &x
			break
		}
	}
	if p == nil {
		return Errorf("gone", "that request is no longer waiting")
	}
	if len(p.Access) > 0 || p.Action != "" {
		err = h.Decide(n, allow)
	} else {
		err = h.DecideWith(n, allow, features(control, files))
		if err == nil && allow && remember {
			a.update(func(s *Settings) {
				s.trust(TrustedDevice{Identity: p.Identity, Name: clean(p.Device), Control: control, Files: files, Added: a.cfg.Now().UTC()})
			})
		}
	}
	a.mu.Lock()
	delete(a.firstSeen, n)
	a.mu.Unlock()
	a.wake()
	return err
}

// SetSessionAccess changes what connected session id may do.
func (a *App) SetSessionAccess(id int, control, files bool) error {
	h, err := a.running()
	if err != nil {
		return err
	}
	err = h.SetSessionFeatures(id, false, features(control, files))
	a.wake()
	return err
}

// Disconnect ends session id; id 0 ends them all.
func (a *App) Disconnect(id int) error {
	h, err := a.running()
	if err != nil {
		return err
	}
	if id == 0 {
		for _, s := range h.Sessions() {
			h.Disconnect(s.ID(), hostd.ReasonDisconnectedAtHost)
		}
		a.wake()
		return nil
	}
	err = h.Disconnect(id, hostd.ReasonDisconnectedAtHost)
	a.wake()
	return err
}

// SetOwnPassword makes password the one for incoming connections, kept
// across starts, instead of a new temporary one at every start; "" goes
// back to temporary passwords. Every connection still asks. The rule is
// hostd.CheckOwnPassword.
func (a *App) SetOwnPassword(password string) error {
	pw := strings.TrimSpace(password) // kept as typed (dashes and all) for the user to read; the host normalises
	if auth.NormalizePassword(pw) == "" {
		pw = ""
	} else if err := hostd.CheckOwnPassword(pw); err != nil {
		return Errorf("weak_own_password", err.Error())
	}
	if err := a.update(func(s *Settings) { s.OwnPassword = pw }); err != nil {
		return err
	}
	if h, err := a.running(); err == nil {
		if err := h.SetFixedPassword(pw); err != nil {
			return err
		}
	}
	if pw == "" {
		a.log.Info("incoming connections use a temporary password again")
	} else {
		a.log.Info("incoming connections use the user's own password")
	}
	a.wake()
	return nil
}

// Regenerate replaces the temporary password.
func (a *App) Regenerate() error {
	h, err := a.running()
	if err != nil {
		return err
	}
	return h.RotatePassword()
}

// ForgetDevice stops trusting a remembered device.
func (a *App) ForgetDevice(identity string) error {
	var found bool
	a.update(func(s *Settings) { found = s.forget(identity) })
	if !found {
		return Errorf("gone", "no such remembered device")
	}
	return nil
}

// EditDevice changes a remembered device: the name it is listed under and
// the access it gets when it connects next (a session already open keeps
// what it has; its switches in Connected now change that).
func (a *App) EditDevice(identity, name string, control, files bool) error {
	name = clean(strings.TrimSpace(name))
	var found bool
	a.update(func(s *Settings) {
		for i := range s.Trusted {
			if s.Trusted[i].Identity == identity {
				found = true
				if name != "" {
					s.Trusted[i].Name = name
				}
				s.Trusted[i].Control, s.Trusted[i].Files = control, files
			}
		}
	})
	if !found {
		return Errorf("gone", "no such remembered device")
	}
	return nil
}

// elsewhereSessions lists the devices connected to the other RemoHop host
// that serves this computer from this user's settings folder (the
// unattended-access service on macOS and Linux, or `remohop host` in a
// terminal), from its status file; read at most once a second. id is that
// host's ID as the file has it now: a host that had not registered when
// the app found it gets its ID a moment later, or when it comes online.
// Whoever finds another ID than the last look did tells the pages, which
// may have been drawn with that one (watchSessions looks every second).
func (a *App) elsewhereSessions(now time.Time) (list []ServiceSession, more int, id string) {
	a.elseMu.Lock()
	defer a.elseMu.Unlock()
	if !a.elseAt.IsZero() && now.Sub(a.elseAt) < time.Second && !now.Before(a.elseAt) {
		return a.elseList, a.elseMore, a.elseID
	}
	defer func(last string) {
		if a.elseID != last {
			a.wake()
		}
	}(a.elseID)
	a.elseAt, a.elseList, a.elseMore, a.elseID = now, nil, 0, ""
	hs, _ := hostd.ReadStatus(a.dir)
	if hs == nil || hs.PID == os.Getpid() {
		return nil, 0, ""
	}
	a.elseID = hs.ID
	for _, c := range hs.Clients {
		if len(a.elseList) == ua.MaxPublicSessions {
			a.elseMore++
			continue
		}
		label := clean(c.Device)
		if label == "" {
			label = clean(strings.TrimPrefix(c.Peer, "key "))
		}
		if label == "" {
			label = c.Identity
		}
		secs := 0
		if !c.Since.IsZero() {
			secs = max(int(now.Sub(c.Since)/time.Second), 0)
		}
		a.elseList = append(a.elseList, ServiceSession{ID: fmt.Sprintf("svc:%s:%d", c.Identity, c.Since.Unix()), Label: label, Seconds: secs, since: c.Since})
	}
	return a.elseList, a.elseMore, a.elseID
}

// briefSession is how long a device is connected before the person at the
// computer is told, by the banner and from the tray. A program that
// controls this computer with single commands connects for each of them, for
// a fraction of a second and hundreds of times an hour: a banner that comes
// and goes with every one is only in the way. The page's own lists have
// them all, at once.
const briefSession = 2500 * time.Millisecond

// brief reports whether a device that connected at since did so a moment
// ago. A time in the future (the clock was set back) is not.
func brief(now, since time.Time) bool {
	age := now.Sub(since)
	return age >= 0 && age < briefSession
}

// watchSessions tells the shell whenever who is connected changes.
func (a *App) watchSessions() {
	ch, cancel := a.Subscribe()
	defer cancel()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	// The service's connections told so far (ServiceSession.ID).
	told := map[string]bool{}
	for {
		st := a.State()
		var names []string
		var again <-chan time.Time // set while somebody just connected
		for _, s := range st.Incoming.Sessions {
			if s.Brief {
				again = time.After(briefSession / 10)
				continue
			}
			names = append(names, s.Label)
		}
		// The unattended-access service's connections count too: it
		// serves this computer in place of the app's own host, and only
		// the app can tell the person at the computer.
		var fresh []string
		here := map[string]bool{}
		for _, s := range st.Incoming.ServiceSessions {
			if s.Brief {
				again = time.After(briefSession / 10)
				continue
			}
			names = append(names, s.Label)
			here[s.ID] = true
			if !told[s.ID] {
				told[s.ID] = true
				fresh = append(fresh, s.Label)
			}
		}
		for id := range told {
			if !here[id] {
				delete(told, id)
			}
		}
		for i := 0; i < st.Incoming.ServiceMore; i++ {
			names = append(names, "…")
		}
		key := strings.Join(names, "\x00")
		a.mu.Lock()
		changed := key != a.lastNames
		a.lastNames = key
		hook, connected := a.hooks.Sessions, a.hooks.Connected
		a.mu.Unlock()
		if changed && hook != nil {
			hook(names)
		}
		for _, name := range fresh {
			a.log.Info("a device connected through the unattended-access service", "name", name)
			if connected != nil {
				connected(name)
			}
		}
		if changed && len(st.Incoming.ServiceSessions)+st.Incoming.ServiceMore > 0 || len(fresh) > 0 {
			// The pages (the banner's among them) follow the state.
			a.wake()
		}
		select {
		case <-a.ctx.Done():
			return
		case <-ch:
		case <-t.C:
		case <-again:
		}
	}
}

// --- the rendezvous server ----------------------------------------------------

// serverChoice reports which rendezvous server is configured.
func (a *App) serverChoice() (mode, addr string) {
	all, _ := config.AllIn(a.dir)
	v := strings.TrimSpace(all[signal.SettingAddr])
	switch {
	case v == "":
		// Also when quick support (which shares the setting) chose none.
		return serverNone, ""
	case v == OfficialServer || v == OfficialServer+":"+defaultPort:
		return serverOfficial, OfficialServer
	}
	return serverCustom, v
}

// SetServer picks the rendezvous server: "official", "custom" with addr,
// or "none" (connect by address only).
func (a *App) SetServer(mode, addr string) error {
	addr = strings.TrimSpace(addr)
	switch mode {
	case serverOfficial:
		addr = OfficialServer
	case serverCustom:
		if addr == "" {
			return Errorf("no_server", "enter the server address")
		}
		if err := checkServer(addr); err != nil {
			return Errorf("bad_server", err.Error())
		}
	case serverNone:
		addr = ""
	default:
		return Errorf("bad_request", "unknown server choice")
	}
	// Quick support reads the same choice: "none" is remembered so that
	// it does not ask again either.
	none := ""
	if mode == serverNone {
		none = "on"
	}
	if err := a.setConfig(signal.SettingAddr, addr); err != nil {
		return err
	}
	if err := a.setConfig(signal.SettingNone, none); err != nil {
		return err
	}
	if a.onChosenServer() {
		// Saved again as it was: nobody is cut off for that.
		a.log.Info("rendezvous server chosen; it is in use already", "mode", mode)
	} else {
		a.log.Info("rendezvous server changed", "mode", mode)
		a.restartHost()
	}
	a.serviceServerChanged()
	a.peersMu.Lock()
	a.peersAt = time.Time{}
	a.peersMu.Unlock()
	a.wake()
	return nil
}

// setConfig changes a remohop setting (config.json in the config
// directory, shared with the command line).
func (a *App) setConfig(key, value string) error { return config.Set(key, value) }

// checkServer accepts a host name or address with an optional port.
func checkServer(server string) error {
	host, port, err := signal.SplitAddr(server)
	if err != nil {
		return err
	}
	bad := fmt.Errorf("%q is not a server address; it looks like signal.example.com or signal.example.com:21116", server)
	n := 0
	for _, r := range port {
		if r < '0' || r > '9' {
			return bad
		}
		n = n*10 + int(r-'0')
		if n > 65535 {
			return bad
		}
	}
	if n < 1 {
		return bad
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	if host == "" || len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasPrefix(host, "-") {
		return bad
	}
	for _, r := range host {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-') {
			return bad
		}
	}
	return nil
}

// FinishSetup ends the first-run wizard: the server choice ("" skips it)
// and the language ("" follows the system).
func (a *App) FinishSetup(mode, addr, lang string) error {
	if mode != "" {
		if err := a.SetServer(mode, addr); err != nil {
			return err
		}
	}
	return a.update(func(s *Settings) {
		s.Setup = true
		if l := normLang(lang); l != "" || lang == "" {
			s.Lang = l
		}
	})
}

// SetLang sets the language ("" follows the system).
func (a *App) SetLang(lang string) error {
	l := normLang(lang)
	if lang != "" && l == "" {
		return Errorf("bad_request", "lang is zh, en or empty")
	}
	err := a.update(func(s *Settings) { s.Lang = l })
	a.mu.Lock()
	hook := a.hooks.Lang
	a.mu.Unlock()
	if hook != nil {
		hook(l)
	}
	return err
}

// SetTheme sets the theme ("" follows the system).
func (a *App) SetTheme(theme string) error {
	t := normTheme(theme)
	if theme != "" && t == "" {
		return Errorf("bad_request", "theme is light, dark or empty")
	}
	return a.update(func(s *Settings) { s.Theme = t })
}

// BannerPlace is where the "being controlled" banner sits: Corner is
// "br", "bl", "tr" or "tl", Mini that it is folded into an icon.
type BannerPlace struct {
	Corner string `json:"corner"`
	Mini   bool   `json:"mini"`
}

// SetBanner keeps where the "being controlled" banner sits: a corner of
// the screen ("br", "bl", "tr", "tl") and whether it is folded into a
// tab on the screen's edge. The window shell moves it (Server, PlaceBanner).
func (a *App) SetBanner(corner string, mini bool) error {
	c, ok := nativeui.ParseCorner(corner)
	if !ok {
		return Errorf("bad_request", "corner is br, bl, tr or tl")
	}
	return a.update(func(s *Settings) { s.BannerCorner, s.BannerMini = string(c), mini })
}

// --- state ---------------------------------------------------------------------

// Request is a connection request as the page shows it.
type Request struct {
	N        int    `json:"n"`
	Name     string `json:"name,omitempty"`
	Device   string `json:"device,omitempty"`
	Identity string `json:"identity"`
	From     string `json:"from,omitempty"`
	Auth     string `json:"auth"`
	Left     int    `json:"left"`
	// FirstSeen: this device never asked before.
	FirstSeen bool `json:"first_seen"`
	// Access is set for a connected session that asks for more ("input",
	// "file"); Session is its ID.
	Access  []string `json:"access,omitempty"`
	Session int      `json:"session,omitempty"`
	// Action is set when a session on a grant asks to run a command or
	// change a file (hostd.Approval.Action), on one line with control
	// characters escaped; Grant is the grant's name.
	Action string `json:"action,omitempty"`
	Grant  string `json:"grant,omitempty"`
}

// Session is a connected device.
type Session struct {
	ID       int    `json:"id"`
	Label    string `json:"label"`
	Device   string `json:"device,omitempty"`
	Identity string `json:"identity"`
	From     string `json:"from,omitempty"`
	Path     string `json:"path"`
	Seconds  int    `json:"seconds"`
	Control  bool   `json:"control"`
	Files    bool   `json:"files"`
	Trusted  bool   `json:"trusted"`
	// Brief: connected a moment ago (briefSession); the banner leaves it
	// out until it is not.
	Brief bool `json:"brief,omitempty"`
}

// Incoming is "This computer".
type Incoming struct {
	On        bool   `json:"on"`
	Phase     string `json:"phase"`
	ErrorCode string `json:"error_code,omitempty"`
	Error     string `json:"error,omitempty"`
	ID        string `json:"id,omitempty"`
	OtherID   string `json:"other_id,omitempty"`
	// OtherOffline: the Windows unattended-access service, which serves
	// this computer (PhaseElsewhere), says it is not connected to its
	// rendezvous server.
	OtherOffline bool `json:"other_offline,omitempty"`
	// Front: the host that serves this computer (PhaseElsewhere) accepts
	// the app's Password on its ID (OtherID), and the app asks about and
	// serves the connections made with it (startFront).
	Front    bool   `json:"front,omitempty"`
	Password string `json:"password,omitempty"`
	// PasswordMode: "temporary" (new at every start, "New" replaces it)
	// or "fixed" (the user's own, SetOwnPassword).
	PasswordMode string `json:"password_mode"`
	// TOTP is the two-step check of password logins: "on", "off" or
	// "broken" (totp.go).
	TOTP      string    `json:"totp"`
	Online    bool      `json:"online"`
	Transport string    `json:"transport,omitempty"`
	Addresses []string  `json:"addresses,omitempty"`
	Waited    int       `json:"waited,omitempty"`
	Device    string    `json:"device,omitempty"`
	Requests  []Request `json:"requests"`
	Sessions  []Session `json:"sessions"`
	// ServiceSessions: the devices connected to the Windows
	// unattended-access service, which serves this computer
	// (PhaseElsewhere), as it publishes them (unattended.Public), and
	// ServiceMore how many more it did not name. The service has no
	// window: the banner and the tray say from these that the computer is
	// being viewed or controlled.
	ServiceSessions []ServiceSession `json:"service_sessions,omitempty"`
	ServiceMore     int              `json:"service_more,omitempty"`
}

// ServiceSession is a device connected to the unattended-access service.
type ServiceSession struct {
	// ID tells this connection from another of the same device.
	ID      string `json:"id"`
	Label   string `json:"label"`
	Seconds int    `json:"seconds"`
	Brief   bool   `json:"brief,omitempty"` // as in Session
	since   time.Time
}

// State is everything the page shows.
type State struct {
	Version string `json:"version"`
	Setup   bool   `json:"setup"`
	Lang    string `json:"lang"`
	Theme   string `json:"theme"`
	// Banner is where the "being controlled" banner sits (App.SetBanner).
	Banner   BannerPlace     `json:"banner"`
	Server   ServerState     `json:"server"`
	Incoming Incoming        `json:"incoming"`
	Trusted  []TrustedDevice `json:"trusted"`
	Timeout  int             `json:"ask_timeout"`
	Update   UpdateState     `json:"update"`
	// FFmpeg: whether screen sharing lacks ffmpeg, and its one-click
	// install (InstallFFmpeg).
	FFmpeg ffmpeg.UIState `json:"ffmpeg"`
	// Chat: the conversations with viewers (chat.go).
	Chat ChatState `json:"chat"`
}

// ServerState is the rendezvous server choice.
type ServerState struct {
	Mode string `json:"mode"` // official, custom, none
	Addr string `json:"addr,omitempty"`
	// Chosen: the user made this choice (here, in quick support or with
	// `remohop config`); otherwise none is only the absence of one.
	Chosen bool `json:"chosen"`
}

func clean(s string) string { return cli.Sanitize(auth.CleanText(s, auth.MaxTokenName)) }

func addrOnly(ap netip.AddrPort) string {
	if !ap.IsValid() {
		return ""
	}
	return ap.Addr().String()
}

func (a *App) requestOf(p hostd.Approval, now time.Time) Request {
	// The host's own deadline, which moves if it is extended; the ask
	// timeout from the start only for a host that sets none.
	deadline := p.Deadline
	if deadline.IsZero() {
		deadline = p.Since.Add(a.cfg.AskTimeout)
	}
	left := int((deadline.Sub(now) + time.Second - 1) / time.Second)
	a.mu.Lock()
	first := a.firstSeen[p.N]
	a.mu.Unlock()
	r := Request{N: p.N, Name: clean(p.Name), Device: clean(p.Device), Identity: p.Identity, From: addrOnly(p.From),
		Auth: string(p.Auth), Left: max(left, 0), FirstSeen: first, Session: p.Session,
		Action: cli.OneLine(p.Action), Grant: clean(p.Grant)}
	for _, f := range p.Access {
		r.Access = append(r.Access, string(f))
	}
	if len(r.Access) > 0 {
		// hostd describes an access request as an action too ("access:
		// input"); the page shows it as what it is, a request for more.
		r.Action, r.Grant = "", ""
	}
	return r
}

// State reports what the page shows.
func (a *App) State() State {
	mode, addr := a.serverChoice()
	all, _ := config.AllIn(a.dir)
	chosen := mode != serverNone || config.Bool(all[signal.SettingNone], false)
	a.mu.Lock()
	st := State{Version: cli.Version, Setup: a.settings.Setup, Lang: a.settings.Lang, Theme: a.settings.Theme,
		Banner: BannerPlace{Corner: nativeui.Corner(a.settings.BannerCorner).String(), Mini: a.settings.BannerMini},
		Server: ServerState{Mode: mode, Addr: addr, Chosen: chosen}, Timeout: int(a.cfg.AskTimeout / time.Second),
		Trusted: append([]TrustedDevice{}, a.settings.Trusted...)}
	in := Incoming{On: a.settings.Incoming, Phase: a.phase, ErrorCode: a.errCode, Error: a.errText, OtherID: a.otherID,
		Requests: []Request{}, Sessions: []Session{}, PasswordMode: "temporary"}
	own := a.settings.OwnPassword
	if own != "" {
		in.PasswordMode = "fixed"
	}
	h, started, server, svcServes, front := a.host, a.started, a.server, a.svcServes, a.front
	trusted := map[string]bool{}
	for _, t := range a.settings.Trusted {
		trusted[t.Identity] = true
	}
	a.mu.Unlock()
	in.TOTP = a.totpState() // a file read: outside a.mu
	if svcServes {
		if p, ok := servicePublic(); ok {
			if p.ID != "" {
				in.OtherID = signal.FormatID(p.ID)
			}
			in.OtherOffline = !p.Online && p.Signal != ""
			now := a.cfg.Now()
			for _, x := range p.Sessions {
				label := clean(x.Name)
				if label == "" {
					continue
				}
				secs := 0
				var since time.Time
				if x.Since > 0 {
					secs = max(int(now.Unix()-x.Since), 0)
					since = time.Unix(x.Since, 0)
				}
				in.ServiceSessions = append(in.ServiceSessions, ServiceSession{ID: fmt.Sprintf("svc:%s:%d", x.Identity, x.Since), Label: label, Seconds: secs, Brief: brief(now, since)})
			}
			in.ServiceMore = p.More
		}
	} else if in.Phase == PhaseElsewhere {
		// macOS and Linux: the service (or a host in a terminal) is this
		// user's own and uses the same settings folder, so its status
		// file says who is connected.
		var id string
		now := a.cfg.Now()
		var list []ServiceSession // shared with the next look
		list, in.ServiceMore, id = a.elsewhereSessions(now)
		for _, s := range list {
			s.Brief = brief(now, s.since)
			in.ServiceSessions = append(in.ServiceSessions, s)
		}
		if in.OtherID == "" && id != "" {
			// That host had not registered when the app found it.
			in.OtherID = signal.FormatID(id)
		}
	}
	if h != nil {
		now := a.cfg.Now()
		hs := h.Status()
		in.Device = clean(hs.Name)
		in.Password = hs.Password
		if own != "" {
			in.Password = own
		}
		switch {
		case front:
			// The serving host has the ID (OtherID) and the network:
			// the phase stays PhaseElsewhere. The app's password
			// counts only while that host accepts it.
			fs := h.Front()
			in.Front = fs.Attached
			if fs.ID != "" {
				in.OtherID = signal.FormatID(fs.ID)
			}
			if !in.Front {
				in.Password = ""
			}
		case hs.ID != "":
			in.Phase, in.ID = PhaseReady, signal.FormatID(hs.ID)
		case server == "" || a.cfg.NoSignal:
			in.Phase = PhaseNoServer
		default:
			in.Phase = PhaseStarting
			in.Waited = int(now.Sub(started) / time.Second)
		}
		if !front {
			in.Online, in.Transport = hs.Online, hs.Transport
			if in.Phase == PhaseNoServer || !in.Online {
				in.Addresses = append(in.Addresses, hs.Direct...)
			}
		}
		for _, p := range h.Pending() {
			in.Requests = append(in.Requests, a.requestOf(p, now))
		}
		for _, s := range h.Sessions() {
			all, fs := s.Features()
			set := featureSet(fs)
			label := clean(s.Auth.ClientName)
			if label == "" {
				label = clean(s.Auth.TokenName)
			}
			if label == "" {
				label = auth.Fingerprint(s.Auth.ClientKey)
			}
			id := auth.Fingerprint(s.Auth.ClientKey)
			in.Sessions = append(in.Sessions, Session{ID: s.ID(), Label: label, Device: clean(s.Auth.ClientName), Identity: id,
				From: addrOnly(s.Remote), Path: s.Path(), Seconds: int(now.Sub(s.Started) / time.Second),
				Control: all || set[perm.Input], Files: all || set[perm.File], Trusted: trusted[id], Brief: brief(now, s.Started)})
		}
		sort.Slice(in.Sessions, func(i, j int) bool { return in.Sessions[i].ID < in.Sessions[j].ID })
	}
	st.Incoming = in
	st.Update = a.updateState()
	st.FFmpeg = a.ffmpeg.State()
	st.Chat = a.chatState()
	return st
}

// upgradeFFmpeg replaces RemoHop's copy of ffmpeg in the background when
// an earlier version downloaded another build (ffmpeg.Installer.Upgrade).
// Not the service's copy: that needs an administrator, and is replaced at
// the next administrator step the user takes (serviceFFmpeg).
func (a *App) upgradeFFmpeg() {
	m, ok := a.ffmpeg.Upgrade(a.ctx, func(err error) {
		if err != nil {
			a.log.Warn("ffmpeg could not be replaced with this version's build; screen sharing keeps the one it has", "err", err)
			return
		}
		a.log.Info("ffmpeg replaced with this version's build")
		a.wake()
	})
	if ok {
		a.log.Info("replacing ffmpeg with this version's build in the background", "installed", m.Version+" from "+m.Source)
	}
}

// InstallFFmpeg downloads and installs the ffmpeg that screen sharing
// needs, in the background; State.FFmpeg follows it. Sessions that start
// after it has finished can share the screen.
func (a *App) InstallFFmpeg() error {
	if err := a.ffmpeg.Start(a.ctx); err != nil {
		return Errorf("ffmpeg", err.Error())
	}
	a.log.Info("installing ffmpeg for screen sharing")
	a.serviceFFmpegToo()
	return nil
}

func featureSet(fs []perm.Feature) map[perm.Feature]bool {
	m := map[perm.Feature]bool{}
	for _, f := range fs {
		m[f] = true
	}
	return m
}

// wakeEvery is how often watchWake looks for a sleep or a network change.
var wakeEvery = 5 * time.Second

// watchWake calls check when the machine wakes from sleep (the wall clock
// jumped past the monotonic one, or a tick came very late) or its
// addresses change. The gateway's sessions would otherwise notice a dead
// path only at QUIC's idle timeout, 20 to 30 seconds later; phones already
// do this from the app's lifecycle events.
func watchWake(ctx context.Context, check func()) {
	t := time.NewTicker(wakeEvery)
	defer t.Stop()
	prev, prevNet := time.Now(), addrPrint()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		wall, mono := now.Round(0).Sub(prev.Round(0)), now.Sub(prev)
		prev = now
		netNow := addrPrint()
		if wall-mono > 3*time.Second || mono > wakeEvery+3*time.Second || netNow != prevNet {
			prevNet = netNow
			check()
		}
	}
}

// addrPrint summarises the machine's unicast addresses, sorted.
func addrPrint() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	var keys []string
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && !p.Addr().IsLoopback() && !p.Addr().IsLinkLocalUnicast() {
			keys = append(keys, p.Addr().String())
		}
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}
