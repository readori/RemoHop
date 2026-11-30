// Package sysproxy finds the HTTP proxy a connection has to go through,
// for the one thing RemoHop sends over HTTP: the websocket bridge to the
// rendezvous server (internal/wsdgram), which is the way out of a network
// that allows nothing else.
//
// In the order they are asked:
//
//   - the environment: HTTPS_PROXY, HTTP_PROXY and NO_PROXY, in either
//     case, as every command-line tool reads them. If any of them is set,
//     the environment decides, including "no proxy";
//   - the `proxy` setting: a proxy URL, or off. It is for machines whose
//     programs are not started from a shell (the desktop app, a service),
//     and for the proxy's user and password where it wants them;
//   - the system's own settings, where the people who run an office
//     network put the proxy: on Windows the Internet Options of the
//     current user, on macOS the network service's proxies.
//
// A proxy auto-config script (PAC) in the system's settings is reported,
// not evaluated: Describe names it, so that doctor can say that the proxy
// it would pick has to be set by hand.
package sysproxy

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/config"
)

// SettingProxy is the config key of the proxy setting.
const SettingProxy = "proxy"

func init() {
	config.RegisterSetting(config.Setting{
		Key: SettingProxy,
		Help: "HTTP proxy for the rendezvous server's websocket bridge, http://[USER:PASSWORD@]HOST:PORT (DOMAIN%5CUSER for a Windows domain user), " +
			"or off for none; unset: the system's proxy settings. HTTPS_PROXY and NO_PROXY in the environment come first",
		Validate: func(v string) error {
			_, _, err := parseSetting(v)
			return err
		},
	})
}

// parseSetting reads the proxy setting: a URL, or off.
func parseSetting(v string) (u *url.URL, off bool, err error) {
	v = strings.TrimSpace(v)
	switch strings.ToLower(v) {
	case "":
		return nil, false, nil
	case "off", "none", "direct", "no":
		return nil, true, nil
	}
	if !strings.Contains(v, "://") {
		v = "http://" + v
	}
	u, err = url.Parse(v)
	if err != nil {
		// url.Parse repeats its input, which may hold a password.
		return nil, false, errors.New("proxy: not a URL (http://[USER:PASSWORD@]HOST:PORT, or off)")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, false, errors.New("proxy: only http://HOST:PORT and https://HOST:PORT proxies are supported")
	}
	return u, false, nil
}

// System is what the operating system's proxy settings say.
type System struct {
	// HTTPS is the proxy for HTTPS requests, HOST:PORT or a URL; empty
	// for none.
	HTTPS string
	// Bypass lists hosts that are reached directly: names, patterns with
	// * (*.corp.example), and <local> for names without a dot.
	Bypass []string
	// PAC is the URL of a proxy auto-config script, AutoDetect whether
	// the system is set to look for one (WPAD). Neither is followed.
	PAC        string
	AutoDetect bool
}

// readSystem reads the operating system's settings; nil where there are
// none to read (see the per-system files).
var readSystem func() (System, error)

var (
	sysMu   sync.Mutex
	sysAt   time.Time
	sysLast System
	sysErr  error
)

// system returns the system's settings, read at most every 30 seconds.
func system() (System, error) {
	if readSystem == nil {
		return System{}, nil
	}
	sysMu.Lock()
	defer sysMu.Unlock()
	if sysAt.IsZero() || time.Since(sysAt) > 30*time.Second {
		sysLast, sysErr = readSystem()
		sysAt = time.Now()
	}
	return sysLast, sysErr
}

// envSet reports whether the environment says anything about proxies.
func envSet() bool {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// Where a proxy comes from (Info.Source).
const (
	FromEnvironment = "environment"
	FromSetting     = "setting"
	FromSystem      = "system"
)

// ForURL returns the proxy to reach u through, or nil for none.
func ForURL(u *url.URL) (*url.URL, error) {
	p, _, err := lookup(u)
	return p, err
}

func lookup(u *url.URL) (proxy *url.URL, source string, err error) {
	if envSet() {
		p, err := http.ProxyFromEnvironment(&http.Request{URL: u})
		return p, FromEnvironment, err
	}
	if values, err := config.All(); err == nil && values[SettingProxy] != "" {
		p, off, err := parseSetting(values[SettingProxy])
		if err != nil {
			return nil, FromSetting, err
		}
		if off || p != nil {
			return p, FromSetting, nil
		}
	}
	s, err := system()
	if err != nil || s.HTTPS == "" || s.bypasses(u.Hostname()) {
		return nil, FromSystem, nil // unreadable system settings are no proxy
	}
	v := s.HTTPS
	if !strings.Contains(v, "://") {
		v = "http://" + v
	}
	p, perr := url.Parse(v)
	if perr != nil || p.Hostname() == "" {
		return nil, FromSystem, nil
	}
	return p, FromSystem, nil
}

// bypasses reports whether host is on the system's list of hosts to reach
// directly.
func (s System) bypasses(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" || net.ParseIP(host).IsLoopback() {
		return true
	}
	for _, b := range s.Bypass {
		b = strings.ToLower(strings.TrimSpace(b))
		switch {
		case b == "":
		case b == "<local>":
			if !strings.Contains(host, ".") {
				return true
			}
		case strings.HasPrefix(b, "*.") && host == b[2:]:
			return true // *.example.com also means example.com itself on macOS
		default:
			// Entries may carry a scheme or a port; hosts are compared.
			if i := strings.Index(b, "://"); i >= 0 {
				b = b[i+3:]
			}
			if h, _, err := net.SplitHostPort(b); err == nil {
				b = h
			}
			if ok, _ := path.Match(b, host); ok {
				return true
			}
			if _, cidr, err := net.ParseCIDR(b); err == nil {
				if ip := net.ParseIP(host); ip != nil && cidr.Contains(ip) {
					return true
				}
			}
		}
	}
	return false
}

// Info describes how u would be reached, for diagnosis.
type Info struct {
	// Proxy is the proxy, without credentials; empty for a direct
	// connection. HasCredentials says a user name came with it.
	Proxy          string
	HasCredentials bool
	// Source is where the answer comes from: FromEnvironment, FromSetting
	// or FromSystem.
	Source string
	// PAC is the system's proxy auto-config script and AutoDetect its
	// "detect settings automatically", when the system's settings were
	// what was asked and they name no proxy for u: the script might, and
	// it is not evaluated.
	PAC        string
	AutoDetect bool
	// Error is why the proxy could not be determined.
	Error string
}

// Describe reports how u would be reached.
func Describe(u *url.URL) Info {
	p, source, err := lookup(u)
	in := Info{Source: source}
	if err != nil {
		in.Error = err.Error()
	}
	if p != nil {
		in.HasCredentials = p.User != nil
		q := *p
		q.User = nil
		in.Proxy = q.String()
	} else if source == FromSystem {
		if s, err := system(); err == nil {
			in.PAC, in.AutoDetect = s.PAC, s.AutoDetect
		}
	}
	return in
}

// String is Info in a line.
func (in Info) String() string {
	from := map[string]string{FromEnvironment: "from the environment", FromSetting: "from the proxy setting", FromSystem: "from this system's settings"}[in.Source]
	switch {
	case in.Error != "":
		return "cannot be determined: " + in.Error
	case in.Proxy != "":
		cred := "no credentials"
		if in.HasCredentials {
			cred = "with a user name"
		}
		return fmt.Sprintf("%s (%s, %s)", in.Proxy, from, cred)
	case in.PAC != "":
		return "none set; the system uses a proxy auto-config script (" + in.PAC + "), which RemoHop does not evaluate"
	case in.AutoDetect:
		return "none set; the system is set to detect a proxy automatically (WPAD), which RemoHop does not do"
	case in.Source == FromSystem:
		return "none"
	}
	return "none (" + from + ")"
}

// parseWindows reads the Internet Settings values of Windows: ProxyServer
// is HOST:PORT for every protocol, or a list like
// "http=a:80;https=b:443;ftp=c:21"; ProxyOverride lists the hosts to reach
// directly, separated by semicolons.
func parseWindows(enabled bool, server, override, pac string, autoDetect bool) System {
	s := System{PAC: strings.TrimSpace(pac), AutoDetect: autoDetect}
	if enabled {
		server = strings.TrimSpace(server)
		if !strings.Contains(server, "=") {
			s.HTTPS = server
		} else {
			for _, part := range strings.FieldsFunc(server, func(r rune) bool { return r == ';' || r == ' ' }) {
				if k, v, ok := strings.Cut(part, "="); ok && strings.EqualFold(strings.TrimSpace(k), "https") {
					s.HTTPS = strings.TrimSpace(v)
				}
			}
		}
	}
	for _, b := range strings.FieldsFunc(override, func(r rune) bool { return r == ';' || r == ',' }) {
		if b = strings.TrimSpace(b); b != "" {
			s.Bypass = append(s.Bypass, b)
		}
	}
	return s
}

// parseScutil reads the output of `scutil --proxy` on macOS.
func parseScutil(out string) System {
	kv := map[string]string{}
	var s System
	inExceptions := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, " : ")
		if !ok {
			if line == "}" {
				inExceptions = false
			}
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch {
		case k == "ExceptionsList":
			inExceptions = true
		case inExceptions:
			s.Bypass = append(s.Bypass, v)
		default:
			kv[k] = v
		}
	}
	if kv["HTTPSEnable"] == "1" && kv["HTTPSProxy"] != "" {
		s.HTTPS = kv["HTTPSProxy"]
		if port := kv["HTTPSPort"]; port != "" && port != "0" {
			s.HTTPS = net.JoinHostPort(s.HTTPS, port)
		}
	}
	if kv["ProxyAutoConfigEnable"] == "1" {
		s.PAC = kv["ProxyAutoConfigURLString"]
	}
	s.AutoDetect = kv["ProxyAutoDiscoveryEnable"] == "1"
	return s
}
