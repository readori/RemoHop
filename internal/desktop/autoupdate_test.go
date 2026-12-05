package desktop

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/update"
)

func TestWantDownload(t *testing.T) {
	base := autoIn{On: true, Latest: "v1.0.3", Current: "v1.0.2"}
	for _, c := range []struct {
		name string
		edit func(*autoIn)
		want bool
	}{
		{"a newer release", func(*autoIn) {}, true},
		{"the setting is off", func(i *autoIn) { i.On = false }, false},
		{"managed", func(i *autoIn) { i.Block = "managed" }, false},
		{"a package manager's copy", func(i *autoIn) { i.Block = "package" }, false},
		{"a read-only folder", func(i *autoIn) { i.Block = "readonly" }, false},
		{"no update keys", func(i *autoIn) { i.Block = "keys" }, false},
		{"skipped", func(i *autoIn) { i.Skip = "v1.0.3" }, false},
		{"another version skipped", func(i *autoIn) { i.Skip = "v1.0.1" }, true},
		{"already downloaded", func(i *autoIn) { i.Staged = "v1.0.3" }, false},
		{"an older one downloaded", func(i *autoIn) { i.Staged = "v1.0.2" }, true},
		{"a download under way", func(i *autoIn) { i.Busy = true }, false},
		{"up to date", func(i *autoIn) { i.Latest = "v1.0.2" }, false},
		{"a development build", func(i *autoIn) { i.Current = "dev" }, false},
		{"nothing known yet", func(i *autoIn) { i.Latest = "" }, false},
	} {
		in := base
		c.edit(&in)
		if got := wantDownload(in); got != c.want {
			t.Errorf("%s: wantDownload = %v", c.name, got)
		}
	}
}

func TestActivityWhy(t *testing.T) {
	for _, c := range []struct {
		x    activity
		want string
	}{
		{activity{}, ""},
		{activity{Incoming: 1}, "incoming"},
		{activity{Requests: 1}, "request"},
		{activity{Outgoing: 2}, "outgoing"},
		{activity{Connecting: 1}, "outgoing"},
		{activity{Tabs: 1}, "outgoing"},
		{activity{Busy: "ffmpeg"}, "ffmpeg"},
		{activity{Busy: "unattended"}, "unattended"},
		{activity{Incoming: 1, Tabs: 3, Busy: "ffmpeg"}, "incoming"},
	} {
		if got := c.x.why(); got != c.want {
			t.Errorf("%+v: why = %q, want %q", c.x, got, c.want)
		}
	}
}

func TestRestartArgs(t *testing.T) {
	for _, c := range []struct {
		args   []string
		hidden bool
		want   []string
	}{
		{nil, false, []string{}},
		{nil, true, []string{"app", "--hidden"}},
		{[]string{"app", "--hidden"}, true, []string{"app", "--hidden"}},
		{[]string{"app", "--hidden"}, false, []string{"app"}},
		{[]string{"--app"}, true, []string{"--app", "--hidden"}},
		{[]string{"--signal", "x:1", "app", "--lang", "zh"}, true, []string{"--signal", "x:1", "app", "--lang", "zh", "--hidden"}},
	} {
		if got := restartArgs(c.args, c.hidden); !slices.Equal(got, c.want) {
			t.Errorf("restartArgs(%q, %v) = %q, want %q", c.args, c.hidden, got, c.want)
		}
	}
}

// What `remohop version` prints, as the app reads it from the service's
// copy of the program: the version as printed, release or not (whether it
// is older is serviceBehind's to say).
func TestParseVersionOutput(t *testing.T) {
	for in, want := range map[string]string{
		"remohop v1.0.8\n":                "v1.0.8",
		"remohop v1.0.8-4-gabc1234":       "v1.0.8-4-gabc1234",
		"remohop 1.0.10-test+4f68ddd\r\n": "1.0.10-test+4f68ddd",
		"remohop dev":                     "dev",
		"remohop\n":                       "",
		"something else v1.0.8":           "",
		"":                                "",
	} {
		if got := parseVersionOutput(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// A copy that cannot replace itself has the switch disabled, with the
// reason; so does a managed installation.
func TestAutoBlock(t *testing.T) {
	t.Setenv(NoUpdateCheckEnv, "")
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	pub, _, _ := ed25519.GenerateKey(nil)
	plan := update.Plan{Asset: "remohop-app_linux_amd64.tar.gz", Member: "remohop-app", Target: filepath.Join(t.TempDir(), "remohop-app")}
	a, err := NewApp(Config{NoUpdateCheck: true, UpdatePlan: &plan, UpdateKeys: []ed25519.PublicKey{pub}})
	if err != nil {
		t.Fatal(err)
	}
	block := func() string { return a.State().Update.AutoBlock }
	if b := block(); b != "" {
		t.Fatalf("a download in a writable folder: %q", b)
	}
	if err := a.SetAutoInstall(true); err != nil {
		t.Fatal(err)
	}
	if !a.State().Update.AutoInstall {
		t.Fatal("the switch did not turn on")
	}
	// The setting persists.
	b, _ := NewApp(Config{NoUpdateCheck: true, UpdatePlan: &plan, UpdateKeys: []ed25519.PublicKey{pub}})
	if !b.Settings().AutoInstall || !b.State().Update.AutoInstall {
		t.Fatal("install updates automatically did not persist")
	}

	for _, m := range []update.Method{
		{Kind: update.KindScoop, Command: "scoop update remohop"},
		{Kind: update.KindWinget, Command: "winget upgrade RemoHop.RemoHop"},
		{Kind: update.KindHomebrew, Command: "brew upgrade --cask remohop-quick"},
		{Kind: update.KindSnap, Command: "sudo snap refresh remohop"},
		{Kind: update.KindPackage},
		{Kind: update.KindNix},
	} {
		a.mu.Lock()
		a.upd.method = m
		a.mu.Unlock()
		if u := a.State().Update; u.AutoBlock != "package" || u.AutoInstall {
			t.Errorf("%s: %+v", m.Kind, u)
		}
		if err := a.SetAutoInstall(true); err == nil {
			t.Errorf("%s: the switch turned on", m.Kind)
		}
	}
	a.mu.Lock()
	a.upd.method = update.Method{Kind: update.KindDownload}
	a.upd.planOK, a.upd.planWhy = false, "readonly"
	a.mu.Unlock()
	if b := block(); b != "readonly" {
		t.Fatalf("a folder the user cannot write: %q", b)
	}
	a.mu.Lock()
	a.upd.planWhy = "unsupported"
	a.mu.Unlock()
	if b := block(); b != "unsupported" {
		t.Fatalf("quick support: %q", b)
	}
	a.mu.Lock()
	a.upd.planOK = true
	a.mu.Unlock()
	a.cfg.UpdateKeys = []ed25519.PublicKey{}
	if b := block(); b != "keys" {
		t.Fatalf("no keys: %q", b)
	}
	a.cfg.UpdateKeys = []ed25519.PublicKey{pub}
	t.Setenv(NoUpdateCheckEnv, "1")
	if b := block(); b != "managed" {
		t.Fatalf("managed: %q", b)
	}
	if err := a.SetAutoInstall(true); err == nil {
		t.Fatal("the switch turned on in a managed installation")
	}
}

// release serves signed releases of a program file at /TAG/... and the
// version file at /version.json.
type release struct {
	t      *testing.T
	priv   ed25519.PrivateKey
	Pub    ed25519.PublicKey
	srv    *httptest.Server
	mu     sync.Mutex
	files  map[string][]byte
	latest string
}

func newRelease(t *testing.T) *release {
	pub, priv, _ := ed25519.GenerateKey(nil)
	r := &release{t: t, priv: priv, Pub: pub, files: map[string][]byte{}}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if q.URL.Path == "/version.json" {
			w.Write([]byte(`{"version":"` + r.latest + `"}`))
			return
		}
		b, ok := r.files[q.URL.Path]
		if !ok {
			http.NotFound(w, q)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// publish makes tag the latest release, its program's content the tag.
func (r *release) publish(tag string) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "remohop-app", Mode: 0o755, Size: int64(len(tag)), Typeflag: tar.TypeReg})
	tw.Write([]byte(tag))
	tw.Close()
	gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	sums := hex.EncodeToString(sum[:]) + "  remohop-app_linux_amd64.tar.gz\n"
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files["/"+tag+"/SHA256SUMS"] = []byte(sums)
	r.files["/"+tag+"/SHA256SUMS.ed25519"] = update.Sign(r.priv, tag, []byte(sums))
	r.files["/"+tag+"/remohop-app_linux_amd64.tar.gz"] = buf.Bytes()
	r.latest = tag
}

// badSignature signs tag's sums for another tag.
func (r *release) badSignature(tag string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files["/"+tag+"/SHA256SUMS.ed25519"] = update.Sign(r.priv, "v9.9.9", r.files["/"+tag+"/SHA256SUMS"])
}

// autoApp is an App on version current that installs updates from r into
// a program file of its own, with what goes on set by busy.
type autoApp struct {
	*App
	exe       string
	busy      atomic.Value // activity
	restarted chan update.Plan
	quit      chan struct{}
}

func newAutoApp(t *testing.T, r *release, current string) *autoApp {
	t.Helper()
	t.Setenv(NoUpdateCheckEnv, "")
	exe := filepath.Join(t.TempDir(), "remohop-app")
	os.WriteFile(exe, []byte(current), 0o755)
	plan := update.Plan{Asset: "remohop-app_linux_amd64.tar.gz", Member: "remohop-app", Target: exe}
	x := &autoApp{exe: exe, restarted: make(chan update.Plan, 4), quit: make(chan struct{}, 4)}
	x.busy.Store(activity{})
	a, err := NewApp(Config{UpdateURL: r.srv.URL + "/version.json", UpdateClient: r.srv.Client(), UpdateBase: r.srv.URL + "/%s",
		UpdateKeys: []ed25519.PublicKey{r.Pub}, UpdatePlan: &plan, NoUpdateCheck: true,
		UpdateIdle: -1, UpdateIdlePoll: 20 * time.Millisecond,
		UpdateRestart: func(p update.Plan) error { x.restarted <- p; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	a.upd.current = current
	a.testActivity = func() activity { return x.busy.Load().(activity) }
	a.quit = func() { x.quit <- struct{}{} }
	x.App = a
	go a.autoLoop()
	t.Cleanup(a.Stop)
	return x
}

func (x *autoApp) program(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(x.exe)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The lifecycle: a check finds a newer release, it is downloaded and
// verified at once, waits while anything goes on, then goes in place and
// the app restarts; the new version says it was updated.
func TestAutoInstall(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	r := newRelease(t)
	r.publish("v1.0.3")
	x := newAutoApp(t, r, "v1.0.2")
	x.busy.Store(activity{Incoming: 1})

	// Off (the default): a check only tells.
	x.CheckUpdate(context.Background())
	time.Sleep(100 * time.Millisecond)
	if u := x.State().Update; u.AutoInstall || u.Ready != "" || u.Stage != "" || !u.CanInstall {
		t.Fatalf("with the switch off: %+v", u)
	}
	if _, err := os.Stat(x.exe + ".new"); err == nil {
		t.Fatal("downloaded with the switch off")
	}

	// On: the known release is downloaded at once and waits.
	if err := x.SetAutoInstall(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the download", func() bool { return x.State().Update.Ready == "v1.0.3" })
	if u := x.State().Update; u.Waiting != "incoming" || u.Stage != "" {
		t.Fatalf("while someone is connected: %+v", u)
	}
	for _, c := range []struct {
		x    activity
		want string
	}{{activity{Requests: 1}, "request"}, {activity{Tabs: 1}, "outgoing"}, {activity{Outgoing: 1}, "outgoing"}, {activity{Busy: "ffmpeg"}, "ffmpeg"}} {
		x.busy.Store(c.x)
		x.wake()
		waitFor(t, "waiting for "+c.want, func() bool { return x.State().Update.Waiting == c.want })
	}
	if p := x.program(t); p != "v1.0.2" {
		t.Fatalf("the program changed while the app was in use: %q", p)
	}
	select {
	case <-x.restarted:
		t.Fatal("restarted while the app was in use")
	default:
	}

	// Nothing goes on: in place, restarted, quit.
	x.busy.Store(activity{})
	select {
	case <-x.restarted:
	case <-time.After(10 * time.Second):
		t.Fatalf("not restarted when idle: %+v", x.State().Update)
	}
	<-x.quit
	if p := x.program(t); p != "v1.0.3" {
		t.Fatalf("the program after the update: %q", p)
	}
	if s := x.Settings(); s.UpdatedTo != "v1.0.3" || s.UpdatedAt.IsZero() {
		t.Fatalf("the update was not recorded: %+v", s)
	}
	if u := x.State().Update; u.Stage != "restarting" || u.Ready != "" {
		t.Fatalf("after the swap: %+v", u)
	}

	// The new version tells the user once.
	y, err := NewApp(Config{NoUpdateCheck: true})
	if err != nil {
		t.Fatal(err)
	}
	y.upd.current = "v1.0.3"
	if u := y.State().Update; u.Updated != "v1.0.3" {
		t.Fatalf("after the restart: %+v", u)
	}
	if err := y.UpdateSeen(); err != nil {
		t.Fatal(err)
	}
	if u := y.State().Update; u.Updated != "" {
		t.Fatalf("told twice: %+v", u)
	}
	// Another version than the one put in place says nothing.
	z, _ := NewApp(Config{NoUpdateCheck: true})
	z.update(func(s *Settings) { s.UpdatedTo = "v1.0.3" })
	z.upd.current = "v1.0.2"
	if u := z.State().Update; u.Updated != "" {
		t.Fatalf("an older copy: %+v", u)
	}
}

// A release that never finds the app idle goes in place when it quits;
// the program waiting on disk is checked again first.
func TestAutoInstallAtQuit(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	r := newRelease(t)
	r.publish("v1.0.3")
	x := newAutoApp(t, r, "v1.0.2")
	x.busy.Store(activity{Outgoing: 1})
	x.SetAutoInstall(true)
	x.CheckUpdate(context.Background())
	waitFor(t, "the download", func() bool { return x.State().Update.Ready == "v1.0.3" })

	// Changed on disk after it was verified: refused.
	os.WriteFile(x.exe+".new", []byte("tampered"), 0o755)
	x.applyOnQuit()
	if p := x.program(t); p != "v1.0.2" {
		t.Fatalf("a changed download went in place: %q", p)
	}
	if u := x.State().Update; u.AutoError == "" || u.InstallError != "" || u.Ready != "" {
		t.Fatalf("after the refusal: %+v", u)
	}

	// Downloaded again at the next check, then put in place at quit,
	// without a restart.
	x.CheckUpdate(context.Background())
	waitFor(t, "the second download", func() bool { return x.State().Update.Ready == "v1.0.3" })
	if u := x.State().Update; u.AutoError != "" {
		t.Fatalf("the old error stays: %+v", u)
	}
	x.applyOnQuit()
	if p := x.program(t); p != "v1.0.3" {
		t.Fatalf("not put in place at quit: %q", p)
	}
	select {
	case <-x.restarted:
		t.Fatal("restarted while quitting")
	default:
	}
	if s := x.Settings(); s.UpdatedTo != "v1.0.3" {
		t.Fatalf("not recorded: %+v", s)
	}
	if _, err := os.Stat(x.exe + ".old"); err != nil {
		t.Fatalf("the old program was not kept for the next start's cleanup: %v", err)
	}
}

// A download that fails verification changes nothing, shows in Settings
// (not as a failed upgrade in the bar) and is tried again at the next
// check only.
func TestAutoInstallBadRelease(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	r := newRelease(t)
	r.publish("v1.0.3")
	r.badSignature("v1.0.3")
	x := newAutoApp(t, r, "v1.0.2")
	x.SetAutoInstall(true)
	x.CheckUpdate(context.Background())
	waitFor(t, "the refusal", func() bool { return x.State().Update.AutoError != "" })
	u := x.State().Update
	if u.Ready != "" || u.InstallError != "" || u.Stage != "" {
		t.Fatalf("after a bad signature: %+v", u)
	}
	time.Sleep(100 * time.Millisecond)
	if p := x.program(t); p != "v1.0.2" {
		t.Fatalf("an unverified release went in place: %q", p)
	}
	if _, err := os.Stat(x.exe + ".new"); err == nil {
		t.Fatal("an unverified release stayed on disk")
	}
	r.publish("v1.0.3")
	x.CheckUpdate(context.Background())
	select {
	case <-x.restarted:
	case <-time.After(10 * time.Second):
		t.Fatalf("the next check did not install: %+v", x.State().Update)
	}
	if p := x.program(t); p != "v1.0.3" {
		t.Fatalf("program %q", p)
	}
}

// Skipping the release, or switching the setting off, removes what was
// downloaded; a skipped release is not downloaded again, and a managed
// installation downloads nothing.
func TestAutoInstallSkipOffManaged(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	r := newRelease(t)
	r.publish("v1.0.3")
	x := newAutoApp(t, r, "v1.0.2")
	x.busy.Store(activity{Incoming: 1})
	x.SetAutoInstall(true)
	x.CheckUpdate(context.Background())
	waitFor(t, "the download", func() bool { return x.State().Update.Ready == "v1.0.3" })
	if err := x.SkipUpdate("v1.0.3"); err != nil {
		t.Fatal(err)
	}
	if u := x.State().Update; u.Ready != "" {
		t.Fatalf("a skipped release stays: %+v", u)
	}
	if _, err := os.Stat(x.exe + ".new"); err == nil {
		t.Fatal("a skipped release stays on disk")
	}
	x.CheckUpdate(context.Background())
	time.Sleep(100 * time.Millisecond)
	if u := x.State().Update; u.Ready != "" || u.Stage != "" {
		t.Fatalf("a skipped release was downloaded again: %+v", u)
	}

	// A newer one is, and switching off removes it.
	r.publish("v1.0.4")
	x.CheckUpdate(context.Background())
	waitFor(t, "the next release", func() bool { return x.State().Update.Ready == "v1.0.4" })
	if err := x.SetAutoInstall(false); err != nil {
		t.Fatal(err)
	}
	if u := x.State().Update; u.Ready != "" || u.AutoInstall {
		t.Fatalf("switched off: %+v", u)
	}
	x.busy.Store(activity{})
	x.wake()
	time.Sleep(100 * time.Millisecond)
	if p := x.program(t); p != "v1.0.2" {
		t.Fatalf("installed with the switch off: %q", p)
	}

	// Managed: nothing is downloaded, whatever the setting says.
	x.update(func(s *Settings) { s.AutoInstall = true })
	t.Setenv(NoUpdateCheckEnv, "1")
	x.CheckUpdate(context.Background())
	time.Sleep(100 * time.Millisecond)
	if u := x.State().Update; u.Ready != "" || u.Stage != "" || u.AutoInstall || u.AutoBlock != "managed" {
		t.Fatalf("managed: %+v", u)
	}
}

// "Upgrade now" uses a release the automatic update already downloaded,
// even while a computer is open in a tab.
func TestUpgradeNowUsesStaged(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	r := newRelease(t)
	r.publish("v1.0.3")
	x := newAutoApp(t, r, "v1.0.2")
	x.busy.Store(activity{Tabs: 1})
	x.SetAutoInstall(true)
	x.CheckUpdate(context.Background())
	waitFor(t, "the download", func() bool { return x.State().Update.Ready == "v1.0.3" })
	r.badSignature("v1.0.3") // a second download would fail
	if err := x.InstallUpdate(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-x.restarted:
	case <-time.After(10 * time.Second):
		t.Fatalf("not restarted: %+v", x.State().Update)
	}
	if p := x.program(t); p != "v1.0.3" {
		t.Fatalf("program %q", p)
	}
}
