package mobile

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestScenarioPage runs testdata/lifecycle_page.js: the gateway's real page
// in headless Chromium (Playwright), against the apps' in-process gateway,
// two in-process hosts that ask their owner about every login, and the
// phone's host mode, whose owner shares the screen only later. The
// script plays the user; the host's owner answers through a small control
// server here. It checks what the page shows at each step of the
// connection's life: waiting for approval, a denial, a timeout, Cancel,
// the picture, view only and Request control, control taken away, a drop
// and the session coming back, the host ending the session and Reconnect,
// the app going to the background and back, and switching hosts. Nothing
// may contradict itself on screen (a "connecting" message under a session
// that ended, a "reconnecting" banner over a live picture) or leave the
// user without a way out.
func TestScenarioPage(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if err := exec.Command("node", "-e", "require('playwright')").Run(); err != nil {
		t.Skip("the playwright module is not available to node (NODE_PATH)")
	}
	initDir(t)
	a, _ := startDeskHostSized(t, "", "", 0, 1280, 720)
	b, _ := startDeskHostSized(t, "", "", 2*time.Second, 800, 600)
	// The phone, whose owner has not shared the screen yet: its source
	// refuses as Android's does until the owner allows screen recording.
	ph := phoneKind{startPhoneScenario(t, 0)}
	gate := &gateScreen{fakeScreen: ph.scr}
	SetScreenSource(gate)
	SetHostScreenSharing(false)
	hosts := map[string]scenarioHost{"a": a, "b": b, "p": ph}
	u, err := EnsureGateway()
	if err != nil {
		t.Fatal(err)
	}
	ctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		h := hosts[q.Get("h")]
		n, _ := strconv.Atoi(q.Get("n"))
		var out any = map[string]bool{"ok": true}
		var err error
		switch r.URL.Path {
		case "/pending":
			p := h.pending()
			if p == nil {
				p = []int{}
			}
			out = p
		case "/sessions":
			m := map[string]bool{}
			for id, c := range h.sessions() {
				m[strconv.Itoa(id)] = c
			}
			out = m
		case "/answer":
			err = h.answer(n, q.Get("allow") == "1", q.Get("control") == "1")
		case "/control":
			err = h.setControl(n, q.Get("on") == "1")
		case "/end":
			err = h.end(n)
		case "/sharing":
			gate.on.Store(q.Get("on") == "1")
			SetHostScreenSharing(gate.on.Load())
		case "/drop":
			DropSessionsForTest()
		case "/pause":
			PauseGateway()
		case "/ensure":
			var u2 string
			if u2, err = EnsureGateway(); err == nil && u2 != u {
				err = errFmt("EnsureGateway moved the gateway")
			}
			CheckSessions()
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer ctl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	script, _ := filepath.Abs(filepath.Join("testdata", "lifecycle_page.js"))
	cmd := exec.CommandContext(ctx, "node", script)
	// The gateway's URL holds its token: in the environment, not argv.
	cmd.Env = append(os.Environ(), "GATEWAY_URL="+u, "CONTROL_URL="+ctl.URL,
		"HOST_A="+a.addr(), "HOST_B="+b.addr(), "HOST_PASSWORD="+hostPassword,
		"HOST_P="+ph.addr(), "PHONE_PASSWORD="+ph.password())
	out, err := cmd.CombinedOutput()
	// The script prints one line per check, never the gateway's URL.
	t.Logf("\n%s", out)
	if err != nil {
		t.Fatalf("lifecycle_page.js: %v", err)
	}
	if !strings.Contains(string(out), "all passed") {
		t.Fatal("the script did not finish")
	}
}

// gateScreen is the phone's screen, which refuses to start until its
// owner has allowed screen recording (on).
type gateScreen struct {
	*fakeScreen
	on atomic.Bool
}

func (g *gateScreen) StartScreen(maxSize, fps int, bitrate int64) error {
	if !g.on.Load() {
		return errFmt("the app " + notSharingYet + " (the owner has not allowed screen recording)")
	}
	return g.fakeScreen.StartScreen(maxSize, fps, bitrate)
}

type errFmt string

func (e errFmt) Error() string { return string(e) }
