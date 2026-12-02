package mobile

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/signal"
)

type deskRec struct {
	mu       sync.Mutex
	lang     []string
	urls     []string
	settings int
}

func (r *deskRec) DeskLanguage(l string) { r.mu.Lock(); r.lang = append(r.lang, l); r.mu.Unlock() }
func (r *deskRec) DeskOpenURL(u string)  { r.mu.Lock(); r.urls = append(r.urls, u); r.mu.Unlock() }
func (r *deskRec) DeskOpenSettings()     { r.mu.Lock(); r.settings++; r.mu.Unlock() }

// deskClient talks to the desk page's API the way its script does.
type deskClient struct {
	t      *testing.T
	base   string
	origin string
	csrf   string
}

func newDeskClient(t *testing.T) (*deskClient, map[string]any) {
	t.Helper()
	u, err := DeskURL()
	if err != nil {
		t.Fatal(err)
	}
	pu, _ := url.Parse(u)
	c := &deskClient{t: t, base: u, origin: pu.Scheme + "://" + pu.Host}
	var hello struct {
		CSRF  string         `json:"csrf"`
		State map[string]any `json:"state"`
	}
	c.post("hello", nil, &hello)
	if hello.CSRF == "" {
		t.Fatal("hello gave no CSRF token")
	}
	c.csrf = hello.CSRF
	return c, hello.State
}

func (c *deskClient) post(path string, body any, out any) int {
	c.t.Helper()
	b, _ := json.Marshal(body)
	if body == nil {
		b = []byte("{}")
	}
	req, _ := http.NewRequest(http.MethodPost, c.base+"api/"+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", c.origin)
	if c.csrf != "" {
		req.Header.Set("X-RemoHop-CSRF", c.csrf)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, out); err != nil {
			c.t.Fatalf("%s: %v", path, err)
		}
	}
	return resp.StatusCode
}

func TestDeskState(t *testing.T) {
	codesInit(t)
	c, st := newDeskClient(t)
	if st["viewer"] != true || st["setup"] != true {
		t.Fatalf("the page must be in viewer mode, set up: %v", st)
	}
	if srv, _ := st["server"].(map[string]any); srv["mode"] != "none" {
		t.Fatalf("no server configured, got %v", srv)
	}
	// The page reads these without checking for them.
	for _, k := range []string{"incoming", "trusted", "ui", "autostart", "unattended", "ffmpeg"} {
		if _, ok := st[k]; !ok {
			t.Errorf("state has no %q", k)
		}
	}
	if code := c.post("incoming", map[string]any{"on": true}, nil); code != http.StatusNotFound {
		t.Fatalf("a host call must not exist here, got %d", code)
	}
	// Without the CSRF token nothing is changed.
	c2 := *c
	c2.csrf = ""
	if code := c2.post("theme", map[string]any{"theme": "dark"}, nil); code != http.StatusForbidden {
		t.Fatalf("no CSRF token: got %d", code)
	}
}

func TestDeskServerChoice(t *testing.T) {
	codesInit(t)
	c, _ := newDeskClient(t)
	if code := c.post("server", map[string]any{"mode": "official"}, nil); code != http.StatusOK {
		t.Fatalf("official: %d", code)
	}
	if v, _ := config.Get(signal.SettingAddr); v != signal.OfficialAddr {
		t.Fatalf("signal = %q", v)
	}
	if got := deskServerChoice(); got.Mode != "official" || !got.Chosen {
		t.Fatalf("choice = %+v", got)
	}
	if code := c.post("server", map[string]any{"mode": "custom", "addr": "bad addr/x"}, nil); code == http.StatusOK {
		t.Fatal("a bad address was taken")
	}
	if code := c.post("server", map[string]any{"mode": "custom", "addr": "signal.example.com:9000"}, nil); code != http.StatusOK {
		t.Fatalf("custom: %d", code)
	}
	if got := deskServerChoice(); got.Mode != "custom" || got.Addr != "signal.example.com:9000" {
		t.Fatalf("choice = %+v", got)
	}
	if code := c.post("server", map[string]any{"mode": "none"}, nil); code != http.StatusOK {
		t.Fatalf("none: %d", code)
	}
	if got := deskServerChoice(); got.Mode != "none" || !got.Chosen {
		t.Fatalf("choice = %+v", got)
	}
}

func TestDeskLangThemeAndPages(t *testing.T) {
	codesInit(t)
	rec := &deskRec{}
	SetDeskListener(rec)
	t.Cleanup(func() { SetDeskListener(nil) })
	SetDeskLanguage("zh")
	c, st := newDeskClient(t)
	if st["lang"] != "zh" {
		t.Fatalf("lang = %v", st["lang"])
	}
	c.post("lang", map[string]any{"lang": "en"}, nil)
	c.post("theme", map[string]any{"theme": "dark"}, nil)
	c.post("open-page", map[string]any{"target": "privacy", "lang": "zh"}, nil)
	if code := c.post("open-page", map[string]any{"target": "https://example.com/"}, nil); code == http.StatusOK {
		t.Fatal("the page may only open RemoHop's own pages")
	}
	c.post("native/settings", nil, nil)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.lang) != 1 || rec.lang[0] != "en" {
		t.Errorf("languages told to the app: %v", rec.lang)
	}
	if len(rec.urls) != 1 || rec.urls[0] != "https://remohop.com/privacy/" {
		t.Errorf("pages opened: %v", rec.urls)
	}
	if rec.settings != 1 {
		t.Errorf("settings opened %d times", rec.settings)
	}
	if s := desk.state(); s.Theme != "dark" || s.Lang != "en" {
		t.Errorf("state: theme %q lang %q", s.Theme, s.Lang)
	}
	c.post("theme", map[string]any{"theme": ""}, nil)
}

// A computer's tab is the gateway's page in a frame of the desk page: the
// gateway must allow that origin to frame it, and the page must allow the
// gateway's origin as a frame.
func TestDeskConsole(t *testing.T) {
	codesInit(t)
	// A gateway that was running before the desk page is started again
	// with the frame ancestor.
	if _, err := StartGateway(); err != nil {
		t.Fatal(err)
	}
	c, _ := newDeskClient(t)
	// The page allows the gateway as a frame from its first load.
	first, err := http.Get(c.base)
	if err != nil {
		t.Fatal(err)
	}
	first.Body.Close()
	if gu, err := EnsureGateway(); err != nil || !strings.Contains(first.Header.Get("Content-Security-Policy"), "frame-src "+originOf(gu)) {
		t.Fatalf("the desk page does not allow the gateway as a frame from the start: %q (%v)", first.Header.Get("Content-Security-Policy"), err)
	}
	var out struct {
		URL string `json:"url"`
	}
	if code := c.post("console", map[string]any{"target": "123 456 789"}, &out); code != http.StatusOK {
		t.Fatalf("console: %d", code)
	}
	u, err := url.Parse(out.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("connect") != "123456789" || q.Get("embed") != "1" || q.Get("parent") != c.origin || q.Get("app") != "desktop" {
		t.Fatalf("console query: %v", q)
	}
	resp, err := http.Get(out.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors "+c.origin) {
		t.Fatalf("the gateway does not let the desk page frame it: %q", csp)
	}
	page, err := http.Get(c.base)
	if err != nil {
		t.Fatal(err)
	}
	page.Body.Close()
	if csp := page.Header.Get("Content-Security-Policy"); !strings.Contains(csp, u.Scheme+"://"+u.Host) {
		t.Fatalf("the desk page does not allow the gateway as a frame: %q", csp)
	}
	if code := c.post("console", map[string]any{"target": "not a target"}, nil); code == http.StatusOK {
		t.Fatal("a bad target was taken")
	}
	var peers struct {
		Peers []any  `json:"peers"`
		Error string `json:"error"`
	}
	if code := c.post("peers", map[string]any{}, &peers); code != http.StatusOK || peers.Peers == nil {
		t.Fatalf("peers: %d %+v", code, peers)
	}
}
