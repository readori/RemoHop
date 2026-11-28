package signal

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/cfaccess/cfaccesstest"
)

// TestPanelInBrowser runs testdata/panel_test.mjs: the panel's page in
// headless Chrome, on every page, in both themes and languages, at 1280,
// 900 and 390 px, against two real panels: a busy one (the relay with a
// budget, the websocket bridge, a day and a week of history, long log
// records, signed in through Cloudflare Access with a long email) and a
// fresh one with nothing on. It checks the layout: no sideways scrolling,
// nothing leaking out of its card or overlapping its neighbour, charts of
// a row level with each other, no half-empty grid rows, focus rings that
// are not clipped, and no fine print (explanations open from an ⓘ).
// Needs node and Chrome: REMOHOP_BROWSER_TEST=1; REMOHOP_SHOTS=/dir keeps
// screenshots.
func TestPanelInBrowser(t *testing.T) {
	if os.Getenv("REMOHOP_BROWSER_TEST") != "1" {
		t.Skip("set REMOHOP_BROWSER_TEST=1 (needs node and google-chrome)")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node")
	}

	// The busy server.
	logs := newLogRing()
	logger := slog.New(logs.handler(slog.NewTextHandler(io.Discard, nil)))
	srv, err := NewServer(Config{DataDir: t.TempDir(), Logger: logger, Relay: &RelayConfig{PerSource: 2, MonthlyBytes: 50e9}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	srv.WSHandler(WSConfig{})
	ks := cfaccesstest.New(t)
	busy, err := newPanel(srv, PanelConfig{Listen: "127.0.0.1:8810", CFTeam: panelTeam, CFAUD: panelAUD, CFCertsURL: ks.Server(t),
		UDP: "0.0.0.0:21116", WS: "127.0.0.1:8080", RelayPorts: "40000-40099"}, logs)
	if err != nil {
		t.Fatal(err)
	}
	// A week of history, a minute at a time, with a gap.
	now := time.Now()
	for m := 7 * 24 * 60; m > 0; m-- {
		if m > 600 && m < 680 {
			continue
		}
		at := now.Add(-time.Duration(m) * time.Minute)
		load := 1 + (at.Hour()+m%7)%12
		busy.hist.add(sample{T: at.Unix(), Hosts: 300 * load, Conns: 500 * load, WS: 20 * load, Relays: 3 * load, C: map[string]int64{
			"registrations": int64(5 * load), "new_ids": int64(load / 3), "lookups": int64(9 * load), "introductions": int64(6 * load),
			"relay_sessions": int64(load % 4), "relay_bytes": int64(load) * 40e6, "rate_connect": int64(m % 5), "busy": int64(m % 3),
			"relay_full": int64(m % 2), "ext_limited": int64(m % 4), "per_source": int64(m % 6)}})
	}
	// Today's counters, large.
	for k, n := range map[statKey]int64{stLookups: 12345678, stIntroductions: 9876543, stRegistrations: 8765432, stRelaySessions: 123456,
		stRelayBytes: 98e9, stRateConnect: 4321, stRelayBudget: 765} {
		srv.stats.addN(k, n)
	}
	logger.Warn("relay session refused because the monthly budget is used up and the deny list could not be read from /var/lib/remohop/signal/relay-deny.txt",
		"err", "open /var/lib/remohop/signal/a-very-long-path-name-that-keeps-going-and-going/without/any/spaces/at/all.json: no such file or directory")
	logger.Error("short one", "n", 42)
	logger.Info("host online", "hosts", 12)
	busyURL := httptest.NewServer(busy)
	defer busyURL.Close()

	// The fresh one: nothing on, nothing recorded.
	fresh := newTestPanel(t, PanelConfig{})
	freshURL := httptest.NewServer(fresh)
	defer freshURL.Close()

	email := "operations.on-call.rotation-primary+signal-panel@infrastructure.example-company-with-a-long-name.com"
	tok := ks.Sign(t, "k1", accessClaims(func(c map[string]any) {
		c["email"] = email
		c["exp"] = time.Now().Add(time.Hour).Unix()
	}))

	script, _ := filepath.Abs(filepath.Join("testdata", "panel_test.mjs"))
	cmd := exec.Command(node, script)
	// The token goes through the environment, not argv.
	cmd.Env = append(os.Environ(), "REMOHOP_PANEL_BUSY="+busyURL.URL+"/", "REMOHOP_PANEL_FRESH="+freshURL.URL+"/",
		"REMOHOP_PANEL_TOKEN="+tok, "REMOHOP_PANEL_EMAIL="+email)
	done := make(chan struct{})
	var out []byte
	go func() { out, err = cmd.CombinedOutput(); close(done) }()
	select {
	case <-done:
	case <-time.After(8 * time.Minute):
		cmd.Process.Kill()
		<-done
		t.Fatalf("panel_test.mjs timed out:\n%s", out)
	}
	t.Logf("\n%s", strings.ReplaceAll(string(out), tok, "<token>"))
	if err != nil {
		t.Fatalf("panel_test.mjs: %v", err)
	}
}
