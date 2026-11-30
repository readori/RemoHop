package sysproxy

import (
	"net/url"
	"os"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// TestWindowsE2E sets a proxy in the current user's Internet Options, as
// the Settings app or a group policy does, and checks that it is what
// RemoHop would use; then it puts everything back. It changes the
// machine's settings, so it runs only with REMOHOP_SYSPROXY_E2E=1 (CI's
// Windows runner).
func TestWindowsE2E(t *testing.T) {
	if os.Getenv("REMOHOP_SYSPROXY_E2E") != "1" {
		t.Skip("changes this user's proxy settings; set REMOHOP_SYSPROXY_E2E=1 to run it")
	}
	noEnv(t)
	k, err := registry.OpenKey(registry.CURRENT_USER, internetSettings, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	// What is there now, to put back (and only then close the key: a
	// deferred Close would run before the clean-up).
	oldEnable, _, enableErr := k.GetIntegerValue("ProxyEnable")
	oldServer, _, serverErr := k.GetStringValue("ProxyServer")
	oldOverride, _, overrideErr := k.GetStringValue("ProxyOverride")
	oldPAC, _, pacErr := k.GetStringValue("AutoConfigURL")
	restore := func(name string, had error, put func() error) {
		if had != nil {
			k.DeleteValue(name)
		} else if err := put(); err != nil {
			t.Errorf("restoring %s: %v", name, err)
		}
	}
	t.Cleanup(func() {
		restore("ProxyEnable", enableErr, func() error { return k.SetDWordValue("ProxyEnable", uint32(oldEnable)) })
		restore("ProxyServer", serverErr, func() error { return k.SetStringValue("ProxyServer", oldServer) })
		restore("ProxyOverride", overrideErr, func() error { return k.SetStringValue("ProxyOverride", oldOverride) })
		restore("AutoConfigURL", pacErr, func() error { return k.SetStringValue("AutoConfigURL", oldPAC) })
		k.Close()
	})

	set := func(enable uint32, server, override string) {
		t.Helper()
		for _, err := range []error{k.SetDWordValue("ProxyEnable", enable), k.SetStringValue("ProxyServer", server), k.SetStringValue("ProxyOverride", override)} {
			if err != nil {
				t.Fatal(err)
			}
		}
		sysMu.Lock()
		sysAt = sysAt.AddDate(-1, 0, 0) // read again
		sysMu.Unlock()
	}
	outside, _ := url.Parse("https://signal.example.net")
	inside, _ := url.Parse("https://wiki.corp.example")

	set(1, "http=web.corp.example:80;https=proxy.corp.example:3128", "*.corp.example;<local>")
	if p, err := ForURL(outside); err != nil || p == nil || p.String() != "http://proxy.corp.example:3128" {
		t.Fatalf("proxy for %s = %v, %v; want http://proxy.corp.example:3128", outside, p, err)
	}
	if p, _ := ForURL(inside); p != nil {
		t.Fatalf("a host on the bypass list got the proxy %v", p)
	}
	if in := Describe(outside); in.Source != FromSystem {
		t.Fatalf("Describe: %+v", in)
	}
	set(1, "proxy.corp.example:8080", "")
	if p, _ := ForURL(outside); p == nil || p.Host != "proxy.corp.example:8080" {
		t.Fatalf("one proxy for all protocols: %v", p)
	}
	set(0, "proxy.corp.example:8080", "")
	if p, _ := ForURL(outside); p != nil {
		t.Fatalf("a proxy that is switched off is used: %v", p)
	}
	if err := k.SetStringValue("AutoConfigURL", "http://wpad.corp.example/proxy.pac"); err != nil {
		t.Fatal(err)
	}
	sysMu.Lock()
	sysAt = sysAt.AddDate(-1, 0, 0)
	sysMu.Unlock()
	if in := Describe(outside); in.PAC != "http://wpad.corp.example/proxy.pac" || in.Proxy != "" {
		t.Fatalf("a PAC script: %+v", in)
	}
}
