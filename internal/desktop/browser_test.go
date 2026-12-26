package desktop

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/ffmpeg"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/lan"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/signal"
	"github.com/readori/RemoHop/internal/svc/chat"
	"github.com/readori/RemoHop/internal/update"
)

// testSignal runs a rendezvous server on loopback.
func testSignal(t *testing.T) string {
	t.Helper()
	srv, err := signal.NewServer(signal.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	main, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	alt, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, main, alt) }()
	t.Cleanup(func() { cancel(); <-done; srv.Close() })
	return main.LocalAddr().String()
}

// startApp runs an App and its UI server on a fresh configuration.
func startApp(t *testing.T, sig string, opts ...func(*Config)) (*App, *Server) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("REMOHOP_CONFIG_DIR", dir)
	cfg := Config{Signal: sig, AskTimeout: 20 * time.Second, NoUpdateCheck: true}
	for _, o := range opts {
		o(&cfg)
	}
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(app, nil)
	if err != nil {
		t.Fatal(err)
	}
	app.cfg.UIOrigin = srv.Origin()
	go srv.Serve()
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Stop(); srv.Close() })
	return app, srv
}

// TestPageInBrowser runs testdata/page_test.mjs: the real page in headless
// Chrome, against a real App with its own rendezvous server and a helper
// that dials in: the first-run wizard, incoming connections, the approval
// dialog (new device, scam warning, view only by default, deny, allow with
// control), changing a live session's access, the address book, a host in a
// tab (the embedded console logs in and is approved), closing it, Settings,
// dark theme, Chinese and a small window. Needs node and Chrome:
// REMOHOP_BROWSER_TEST=1; REMOHOP_SHOTS=/dir keeps screenshots.
func TestPageInBrowser(t *testing.T) {
	if os.Getenv("REMOHOP_BROWSER_TEST") != "1" {
		t.Skip("set REMOHOP_BROWSER_TEST=1 (needs node and google-chrome)")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node")
	}
	sig := testSignal(t)
	// A section another package adds to Settings, as RemoHop Teams does.
	var secMu sync.Mutex
	joined := ""
	RegisterSection(Section{ID: "test-team", Title: Text{En: "Team", Zh: "团队"},
		State: func(context.Context, string) SectionState {
			secMu.Lock()
			defer secMu.Unlock()
			if joined == "" {
				return SectionState{Lines: []SectionLine{{Label: Text{En: "Not in a team", Zh: "未加入团队"}}},
					Actions: []SectionAction{{ID: "join", Label: Text{En: "Join a team", Zh: "加入团队"}, Fields: []SectionField{
						{Name: "code", Kind: "text", Label: Text{En: "Invitation"}, Placeholder: "https://"},
						{Name: "list", Kind: "check", Label: Text{En: "List the team's computers"}, Default: "true", Help: &Text{En: "Under the team's name."}},
					}}}}
			}
			return SectionState{Lines: []SectionLine{{Label: Text{En: "Team", Zh: "团队"}, Value: joined},
				{Label: Text{En: "This device's key"}, Value: "ed25519 AAAA", Copy: "ed25519 AAAA-the-whole-key"}},
				Actions: []SectionAction{{ID: "leave", Label: Text{En: "Leave", Zh: "退出"}, Danger: true, Confirm: &Text{En: "Leave the team?"}}}}
		},
		Run: func(_ context.Context, _, action string, v map[string]string) (SectionResult, error) {
			secMu.Lock()
			defer secMu.Unlock()
			switch action {
			case "join":
				if v["code"] == "" {
					return SectionResult{}, errors.New("give the invitation")
				}
				joined = v["code"] + " list=" + v["list"]
				return SectionResult{Message: &Text{En: "Joined."}}, nil
			case "leave":
				joined = ""
				return SectionResult{}, nil
			}
			return SectionResult{}, errors.New("unknown action")
		}})
	// ffmpeg as the page sees it: found until /ffmpeg/missing, then
	// installed by a fake download that waits for /ffmpeg/finish.
	var ffMu sync.Mutex
	ffHave, ffFinish := true, make(chan struct{})
	fakeFFmpeg := &ffmpeg.Installer{
		Find: func() (ffmpeg.Found, error) {
			ffMu.Lock()
			defer ffMu.Unlock()
			if ffHave {
				return ffmpeg.Found{Path: "ffmpeg", Kind: ffmpeg.KindSystem}, nil
			}
			return ffmpeg.Found{}, ffmpeg.ErrNotFound
		},
		Pinned: func() (ffmpeg.Build, bool) {
			return ffmpeg.Build{Version: "9.0.2", Source: "BtbN/FFmpeg-Builds (autobuild-2026-10-31-12-59)", Size: 195110184}, true
		},
		Install: func(ctx context.Context, progress ffmpeg.Progress) (string, error) {
			progress("downloading", 50, 100)
			select {
			case <-ffFinish:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			ffMu.Lock()
			ffHave = true
			ffMu.Unlock()
			return "ffmpeg", nil
		},
	}
	// What the local network answers (lan.go): a computer saved here, one
	// that claims a saved ID with another key and has a hostile name, and
	// this computer itself, which is not listed.
	var lanLooks atomic.Int32
	var lanNone atomic.Bool // nothing answers
	var started atomic.Bool
	// Updates: a program file this copy could replace, a key, and a
	// release address that refuses at once (the automatic download fails,
	// which Settings shows).
	updPub, _, _ := ed25519.GenerateKey(nil)
	updPlan := update.Plan{Asset: "remohop-app_linux_amd64.tar.gz", Member: "remohop-app", Target: filepath.Join(t.TempDir(), "remohop-app")}
	os.WriteFile(updPlan.Target, []byte("v1.0.2"), 0o755)
	app, srv := startApp(t, "", func(c *Config) {
		c.UpdateKeys = []ed25519.PublicKey{updPub}
		c.UpdateBase = "http://127.0.0.1:1/%s"
		c.FFmpeg = fakeFFmpeg
		// The host's first start is slow, as on a computer that makes its
		// key and has the firewall ask: the wizard must not wait for it.
		c.Host = func(*hostd.Config) {
			if !started.Swap(true) {
				time.Sleep(3 * time.Second)
			}
		}
		c.LANBrowse = func(context.Context, string) ([]dial.LANHost, error) {
			lanLooks.Add(1)
			if lanNone.Load() {
				return nil, nil
			}
			return []dial.LANHost{
				{Host: lan.Host{Name: "studio", Addr: netip.MustParseAddrPort("192.0.2.10:21118"), ID: "418203775", Fingerprint: "9b2e:771c:0aa4:d3f1:1234"},
					Saved: []dial.LANSaved{{Target: "418203775", Alias: "studio", Paired: true}}},
				{Host: lan.Host{Name: "<img src=x onerror=window.__y=1>", Addr: netip.MustParseAddrPort("192.0.2.11:4000"), ID: "500600700", Fingerprint: "aaaa:aaaa:aaaa:aaaa:aaaa"},
					Conflict: "500600700"},
				{Host: lan.Host{Name: "me", Addr: netip.MustParseAddrPort("192.0.2.2:1"), Fingerprint: "bbbb:bbbb:bbbb:bbbb:bbbb"}, Self: true},
			}, nil
		}
	})

	var mu sync.Mutex
	result := ""
	var helper *peer.Conn
	var stopService func() // the host of /front/on, while it runs
	defer func() {
		mu.Lock()
		stop := stopService
		mu.Unlock()
		if stop != nil {
			stop()
		}
	}()
	var helperChat *chat.Client
	dirs := map[string]string{} // a device keeps its identity
	ctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dial":
			st := app.State().Incoming
			id, pw := strings.ReplaceAll(st.ID, " ", ""), st.Password
			name := r.URL.Query().Get("name")
			config.Set(hostd.SettingName, name)
			mu.Lock()
			result = "waiting"
			if dirs[name] == "" {
				dirs[name] = t.TempDir()
			}
			dir := dirs[name]
			mu.Unlock()
			go func() {
				c, err := dial.Dial(context.Background(), id, dial.Options{Dir: dir, Password: pw, Signal: sig})
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					result = "denied: " + err.Error()
					return
				}
				helper, result = c, "connected"
			}()
		case "/chat/open":
			// The helper opens chat and writes; the page should show it.
			mu.Lock()
			c := helper
			mu.Unlock()
			if c == nil {
				http.Error(w, "no helper", 500)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			defer cancel()
			cl, err := chat.Open(ctx, c)
			if err == nil {
				err = cl.Send(ctx, r.URL.Query().Get("text"))
			}
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			mu.Lock()
			helperChat = cl
			mu.Unlock()
			fmt.Fprint(w, "ok")
		case "/chat/recv":
			// What the person at the computer answered, as the helper got it.
			mu.Lock()
			cl := helperChat
			mu.Unlock()
			if cl == nil {
				http.Error(w, "no chat", 500)
				return
			}
			select {
			case m := <-cl.Messages():
				fmt.Fprint(w, m.Text)
			case <-time.After(10 * time.Second):
				fmt.Fprint(w, "timeout")
			}
		case "/ffmpeg/missing":
			ffMu.Lock()
			ffHave = false
			ffMu.Unlock()
			fakeFFmpeg.Refresh()
			app.wake()
		case "/ffmpeg/have":
			ffMu.Lock()
			ffHave = true
			ffMu.Unlock()
			fakeFFmpeg.Refresh()
			app.wake()
		case "/unattended/fake":
			// The page as with unattended access on (on=1), its
			// service still an older version (outdated=v1.0.5), on
			// Windows with Ctrl+Alt+Del allowed or not (cad=1, cad=0), as
			// on a system that has it, switched off (on=off), beside a
			// service on other settings (on=other&dir=/path), or as it
			// is.
			u := &unattended
			u.mu.Lock()
			switch r.URL.Query().Get("on") {
			case "1":
				u.st = UnattendedState{Available: true, Installed: true, Running: true, ID: "123 456 789",
					Outdated: r.URL.Query().Get("outdated"), Admin: r.URL.Query().Has("cad"),
					CtrlAltDel: r.URL.Query().Get("cad") == "1"}
				u.at = time.Now().Add(time.Hour)
			case "off":
				u.st = UnattendedState{Available: true}
				u.at = time.Now().Add(time.Hour)
			case "other":
				u.st = UnattendedState{Other: r.URL.Query().Get("dir")}
				u.at = time.Now().Add(time.Hour)
			default:
				u.at = time.Time{}
			}
			u.mu.Unlock()
			app.wake()
		case "/front/on":
			// As with unattended access on: another host serves this
			// computer from the app's settings folder, as the service
			// does on macOS and Linux, and the app is switched on
			// beside it. old=1: a service from before the front
			// channel, which cannot take the app's password. Answers
			// the ID the app shows.
			front := r.URL.Query().Get("old") != "1"
			if err := app.SetIncoming(false); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			addr, opts, err := signal.Resolve(sig)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			svc, release, err := hostd.StartExclusive(hostd.Config{Dir: os.Getenv("REMOHOP_CONFIG_DIR"), Listen: "127.0.0.1:0",
				Signal: addr, SignalOptions: opts, Password: "the-unattended-password", Control: true, Front: front,
				NoLANDiscovery: true, NoPortMap: true})
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer release()
				svc.Run(ctx)
			}()
			mu.Lock()
			stopService = func() { cancel(); <-done }
			mu.Unlock()
			select {
			case <-svc.Registered():
			case <-time.After(15 * time.Second):
				http.Error(w, "the service did not register", 500)
				return
			}
			// It says so a moment before its ID is in the status file. The
			// app reads that file again later, but not that of a host in
			// its own process, which this one is: wait for the ID.
			for i := 0; i < 150; i++ {
				if hs, _ := hostd.ReadStatus(os.Getenv("REMOHOP_CONFIG_DIR")); hs != nil && hs.ID != "" {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if err := app.SetIncoming(true); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			for i := 0; i < 150; i++ {
				if in := app.State().Incoming; in.Phase == PhaseElsewhere && in.Front == front && in.OtherID != "" {
					fmt.Fprint(w, in.OtherID)
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
			http.Error(w, fmt.Sprintf("the app beside the service: %+v", app.State().Incoming.Phase), 500)
		case "/front/off":
			// The service is gone: the app serves the computer again.
			mu.Lock()
			stop := stopService
			stopService = nil
			mu.Unlock()
			if stop != nil {
				stop()
			}
			for i := 0; i < 150; i++ {
				app.recheckService()
				if in := app.State().Incoming; in.Phase == PhaseReady && in.ID != "" {
					fmt.Fprint(w, in.ID)
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
			http.Error(w, "the app does not serve the computer again", 500)
		case "/lan/none":
			lanNone.Store(r.URL.Query().Get("on") == "1")
		case "/ffmpeg/finish":
			close(ffFinish)
		case "/result":
			for i := 0; i < 100; i++ {
				mu.Lock()
				r := result
				mu.Unlock()
				if r != "waiting" {
					fmt.Fprint(w, r)
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
			fmt.Fprint(w, "timeout")
		case "/features":
			h, err := app.running()
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			for _, s := range h.Sessions() {
				all, fs := s.Features()
				fmt.Fprintln(w, all, fs)
			}
		case "/update/scoop": // a copy Scoop installed
			app.mu.Lock()
			app.upd.method, app.upd.planOK = update.Method{Kind: update.KindScoop, Command: "scoop update remohop"}, false
			app.mu.Unlock()
			app.wake()
		case "/update/newer": // a copy that can replace itself, and a newer release
			app.mu.Lock()
			app.upd.method, app.upd.plan, app.upd.planOK = update.Method{Kind: update.KindDownload}, updPlan, true
			app.upd.current, app.upd.latest, app.upd.checked = "v1.0.2", "v1.0.3", time.Now()
			app.mu.Unlock()
			app.wake()
		case "/update/updated": // this copy was just put in place
			app.update(func(s *Settings) { s.UpdatedTo = "v1.0.2" })
		case "/update/told":
			fmt.Fprint(w, app.Settings().UpdatedTo == "")
		case "/update/none":
			app.mu.Lock()
			app.upd.latest = ""
			app.mu.Unlock()
			app.update(func(s *Settings) { s.AutoInstall = false })
		case "/lanlooks":
			fmt.Fprint(w, lanLooks.Load())
		case "/savepeer":
			id := strings.ReplaceAll(app.State().Incoming.ID, " ", "")
			st, err := dial.OpenStore("")
			if err == nil {
				err = st.Update(id, func(*dial.Peer) error { return nil })
			}
			if err == nil {
				err = st.SetAlias(id, "Office-PC")
			}
			if err != nil {
				http.Error(w, err.Error(), 500)
			}
			app.invalidatePeers()
		case "/grouppeer":
			// As RemoHop Teams saves a team's device.
			st, err := dial.OpenStore("")
			if err == nil {
				err = st.Update("123456789", func(p *dial.Peer) error {
					p.Group, p.Note = "Acme", "Alice · desktop, shell; an admin approves"
					return nil
				})
			}
			if err == nil {
				err = st.SetAlias("123456789", "build-server")
			}
			if err != nil {
				http.Error(w, err.Error(), 500)
			}
			app.invalidatePeers()
		default:
			http.NotFound(w, r)
		}
	}))
	defer ctl.Close()
	defer func() {
		mu.Lock()
		if helper != nil {
			helper.Close()
		}
		mu.Unlock()
	}()
	script, _ := filepath.Abs(filepath.Join("testdata", "page_test.mjs"))
	cmd := exec.Command(node, script)
	cmd.Env = append(os.Environ(), "REMOHOP_APP_URL="+srv.URL(), "REMOHOP_CONTROL_URL="+ctl.URL, "REMOHOP_SIGNAL_ADDR="+sig)
	out, err := cmd.CombinedOutput()
	t.Logf("\n%s", out)
	if err != nil {
		t.Fatalf("page_test.mjs: %v", err)
	}
}
