package sysproxy

import (
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseWindows(t *testing.T) {
	for _, c := range []struct {
		enabled          bool
		server, override string
		want             System
	}{
		{true, "proxy.corp.example:8080", "*.corp.example;10.*;<local>", System{HTTPS: "proxy.corp.example:8080", Bypass: []string{"*.corp.example", "10.*", "<local>"}}},
		{true, "http=a.example:80;https=b.example:3128;ftp=c.example:21", "", System{HTTPS: "b.example:3128"}},
		{true, "http=a.example:80", "", System{}}, // nothing for HTTPS
		{true, "https=https://secure.example:443", "", System{HTTPS: "https://secure.example:443"}},
		{false, "proxy.corp.example:8080", "<local>", System{Bypass: []string{"<local>"}}}, // switched off
	} {
		if got := parseWindows(c.enabled, c.server, c.override, "", false); !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseWindows(%v, %q, %q) = %+v, want %+v", c.enabled, c.server, c.override, got, c.want)
		}
	}
	if got := parseWindows(false, "", "", " http://wpad.corp.example/proxy.pac ", true); got.PAC != "http://wpad.corp.example/proxy.pac" || !got.AutoDetect {
		t.Errorf("PAC: %+v", got)
	}
}

func TestParseScutil(t *testing.T) {
	out := `<dictionary> {
  ExceptionsList : <array> {
    0 : *.local
    1 : 169.254/16
    2 : intranet.corp.example
  }
  FTPPassive : 1
  HTTPEnable : 1
  HTTPPort : 8080
  HTTPProxy : proxy.corp.example
  HTTPSEnable : 1
  HTTPSPort : 3128
  HTTPSProxy : secure.corp.example
  ProxyAutoConfigEnable : 1
  ProxyAutoConfigURLString : http://wpad.corp.example/proxy.pac
}
`
	want := System{HTTPS: "secure.corp.example:3128", Bypass: []string{"*.local", "169.254/16", "intranet.corp.example"}, PAC: "http://wpad.corp.example/proxy.pac"}
	if got := parseScutil(out); !reflect.DeepEqual(got, want) {
		t.Errorf("parseScutil = %+v, want %+v", got, want)
	}
	if got := parseScutil("<dictionary> {\n  HTTPSEnable : 0\n  HTTPSProxy : x\n}\n"); got.HTTPS != "" {
		t.Errorf("a proxy that is switched off: %+v", got)
	}
	if got := parseScutil(""); !reflect.DeepEqual(got, System{}) {
		t.Errorf("empty output: %+v", got)
	}
}

func TestBypass(t *testing.T) {
	s := System{Bypass: []string{"*.corp.example", "10.*", "<local>", "192.168.0.0/16", "https://exact.example:8443"}}
	for host, want := range map[string]bool{
		"signal.corp.example": true,
		"corp.example":        true,
		"example.com":         false,
		"10.1.2.3":            true,
		"110.1.2.3":           false,
		"printer":             true,
		"192.168.7.7":         true,
		"exact.example":       true,
		"localhost":           true,
		"127.0.0.1":           true,
		"Signal.Corp.Example": true,
	} {
		if got := s.bypasses(host); got != want {
			t.Errorf("bypasses(%q) = %v, want %v", host, got, want)
		}
	}
}

// noEnv clears the proxy environment and gives the test its own settings.
func noEnv(t *testing.T) string {
	t.Helper()
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	t.Setenv("REMOHOP_CONFIG_DIR", dir)
	return dir
}

func fakeSystem(t *testing.T, s System) {
	t.Helper()
	old := readSystem
	readSystem = func() (System, error) { return s, nil }
	sysMu.Lock()
	sysAt = time.Time{}
	sysMu.Unlock()
	t.Cleanup(func() {
		readSystem = old
		sysMu.Lock()
		sysAt = time.Time{}
		sysMu.Unlock()
	})
}

func TestLookupOrder(t *testing.T) {
	dir := noEnv(t)
	target, _ := url.Parse("https://signal.example.net")
	inside, _ := url.Parse("https://wiki.corp.example")

	// Nothing anywhere: direct.
	fakeSystem(t, System{})
	if p, err := ForURL(target); p != nil || err != nil {
		t.Fatalf("no proxy anywhere: %v, %v", p, err)
	}

	// The system's settings, with their bypass list.
	fakeSystem(t, System{HTTPS: "proxy.corp.example:8080", Bypass: []string{"*.corp.example"}})
	if p, _ := ForURL(target); p == nil || p.String() != "http://proxy.corp.example:8080" {
		t.Fatalf("system proxy: %v", p)
	}
	if p, _ := ForURL(inside); p != nil {
		t.Fatalf("a bypassed host got the proxy %v", p)
	}
	if in := Describe(target); in.Source != FromSystem || in.Proxy != "http://proxy.corp.example:8080" || in.HasCredentials {
		t.Fatalf("Describe: %+v", in)
	}

	// The setting comes before the system, with its credentials kept out
	// of what is shown.
	set := func(v string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"proxy":"`+v+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	set(`http://LAB%5Calice:s3cret@other.example:3128`)
	p, _ := ForURL(target)
	if p == nil || p.Host != "other.example:3128" || p.User.Username() != `LAB\alice` {
		t.Fatalf("proxy setting: %v", p)
	}
	if in := Describe(target); in.Source != FromSetting || strings.Contains(in.String(), "s3cret") || strings.Contains(in.String(), "alice") || !in.HasCredentials {
		t.Fatalf("Describe shows credentials or the wrong source: %q", in.String())
	}
	set("off")
	if p, _ := ForURL(target); p != nil {
		t.Fatalf("proxy off still gives %v", p)
	}

	// A PAC script is named, not followed.
	set("")
	fakeSystem(t, System{PAC: "http://wpad.corp.example/proxy.pac"})
	if p, _ := ForURL(target); p != nil {
		t.Fatalf("a PAC script was turned into the proxy %v", p)
	}
	if in := Describe(target); in.PAC == "" || !strings.Contains(in.String(), "does not evaluate") {
		t.Fatalf("Describe with a PAC script: %q", in.String())
	}

	// The environment decides alone once it says anything.
	fakeSystem(t, System{HTTPS: "proxy.corp.example:8080"})
	t.Setenv("NO_PROXY", "*")
	if _, source, _ := lookup(target); source != FromEnvironment {
		t.Fatalf("with NO_PROXY set the answer comes from %q", source)
	}
}

func TestParseSetting(t *testing.T) {
	for v, ok := range map[string]bool{
		"": true, "off": true, "none": true, "proxy.example:8080": true, "http://proxy.example:8080": true,
		"https://u:p@proxy.example": true, "socks5://proxy.example:1080": false, "http://": false, "http://bad host:1": false,
	} {
		_, _, err := parseSetting(v)
		if (err == nil) != ok {
			t.Errorf("parseSetting(%q): err = %v, want ok = %v", v, err, ok)
		}
		if err != nil && v != "" && strings.Contains(err.Error(), "bad host") {
			t.Errorf("the error repeats the setting: %v", err)
		}
	}
}

// The real settings of the machine the tests run on: reading them must
// work (or fail cleanly), whatever they are.
func TestReadSystemHere(t *testing.T) {
	if readSystem == nil {
		t.Skip("this system has no proxy settings to read")
	}
	s, err := readSystem()
	t.Logf("system proxy settings here: %+v (err %v)", s, err)
}
