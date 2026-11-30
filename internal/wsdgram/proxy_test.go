package wsdgram

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/md4" //nolint:staticcheck // NTLM is defined in terms of MD4
)

// authProxy is an HTTP CONNECT proxy that asks for authentication the way
// the proxies of office networks do. It checks NTLMv2 itself, with code
// that shares nothing with the client's.
type authProxy struct {
	ln     net.Listener
	offers []string // Proxy-Authenticate values, e.g. "NTLM", "Negotiate", `Basic realm="x"`
	// kerberosOnly: a Negotiate token that is NTLM is not taken up.
	kerberosOnly       bool
	user, pass, domain string

	mu       sync.Mutex
	requests []string // the Proxy-Authorization scheme of each CONNECT ("" for none)
	tunnels  int
}

func newAuthProxy(t *testing.T, offers ...string) *authProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &authProxy{ln: ln, offers: offers, user: "alice", pass: "s3cret", domain: "LAB"}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

func (p *authProxy) url(userinfo string) *url.URL {
	if userinfo != "" {
		userinfo += "@"
	}
	u, err := url.Parse("http://" + userinfo + p.ln.Addr().String())
	if err != nil {
		panic(err)
	}
	return u
}

func (p *authProxy) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.requests...)
}

func (p *authProxy) deny(c net.Conn, close bool) {
	var b strings.Builder
	b.WriteString("HTTP/1.1 407 Proxy Authentication Required\r\n")
	for _, o := range p.offers {
		b.WriteString("Proxy-Authenticate: " + o + "\r\n")
	}
	if close {
		b.WriteString("Connection: close\r\n")
	}
	body := "<html>authenticate</html>"
	b.WriteString("Content-Type: text/html\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body)
	io.WriteString(c, b.String())
}

func (p *authProxy) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	var nonce []byte // the NTLM challenge of this connection
	for {
		req, err := http.ReadRequest(br)
		if err != nil || req.Method != http.MethodConnect {
			return
		}
		scheme, token, _ := strings.Cut(req.Header.Get("Proxy-Authorization"), " ")
		p.mu.Lock()
		p.requests = append(p.requests, scheme)
		p.mu.Unlock()
		raw, _ := base64.StdEncoding.DecodeString(token)
		ok := false
		switch strings.ToLower(scheme) {
		case "basic":
			if !p.takes("basic") || string(raw) != p.user+":"+p.pass {
				p.deny(c, true)
				return
			}
			ok = true
		case "ntlm", "negotiate":
			if !p.takes(strings.ToLower(scheme)) || !bytes.HasPrefix(raw, []byte("NTLMSSP\x00")) || len(raw) < 12 ||
				(p.kerberosOnly && strings.EqualFold(scheme, "negotiate")) {
				p.deny(c, true)
				return
			}
			switch binary.LittleEndian.Uint32(raw[8:]) {
			case 1:
				nonce = make([]byte, 8)
				rand.Read(nonce)
				io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: "+scheme+" "+
					base64.StdEncoding.EncodeToString(ntlmTestChallenge(nonce))+"\r\nContent-Length: 0\r\n\r\n")
				continue
			case 3:
				if nonce == nil || !p.ntlmOK(raw, nonce) {
					p.deny(c, true)
					return
				}
				ok = true
			}
		default:
			// Nothing sent: say what is wanted, and keep the connection.
			p.deny(c, false)
			continue
		}
		if !ok {
			return
		}
		up, err := net.Dial("tcp", req.Host)
		if err != nil {
			io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
			return
		}
		defer up.Close()
		p.mu.Lock()
		p.tunnels++
		p.mu.Unlock()
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() {
			if br.Buffered() > 0 {
				b, _ := br.Peek(br.Buffered())
				up.Write(bytes.Clone(b))
			}
			io.Copy(up, c)
		}()
		io.Copy(c, up)
		return
	}
}

func (p *authProxy) takes(scheme string) bool {
	for _, o := range p.offers {
		if strings.HasPrefix(strings.ToLower(o), scheme) {
			return true
		}
	}
	return false
}

func le16(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, v := range u {
		binary.LittleEndian.PutUint16(b[2*i:], v)
	}
	return b
}

// ntlmTestChallenge is a CHALLENGE_MESSAGE with a timestamp in its target
// information, as current servers send.
func ntlmTestChallenge(nonce []byte) []byte {
	var ts [8]byte
	binary.LittleEndian.PutUint64(ts[:], uint64(time.Now().UnixNano()/100+116444736000000000))
	info := append([]byte{7, 0, 8, 0}, ts[:]...)
	info = append(info, 0, 0, 0, 0)
	const head = 56
	m := make([]byte, head, head+len(info))
	copy(m, "NTLMSSP\x00")
	binary.LittleEndian.PutUint32(m[8:], 2)
	binary.LittleEndian.PutUint32(m[16:], head)
	binary.LittleEndian.PutUint32(m[20:], 0x00000001|0x00000200|0x00800000)
	copy(m[24:], nonce)
	binary.LittleEndian.PutUint16(m[40:], uint16(len(info)))
	binary.LittleEndian.PutUint16(m[42:], uint16(len(info)))
	binary.LittleEndian.PutUint32(m[44:], head)
	return append(m, info...)
}

func (p *authProxy) ntlmOK(m, nonce []byte) bool {
	get := func(at int) []byte {
		if len(m) < at+8 {
			return nil
		}
		n, off := int(binary.LittleEndian.Uint16(m[at:])), int(binary.LittleEndian.Uint32(m[at+4:]))
		if off+n > len(m) {
			return nil
		}
		return m[off : off+n]
	}
	nt, dom, usr := get(20), get(28), get(36)
	if len(nt) < 16+28 || !bytes.Equal(usr, le16(p.user)) || !bytes.Equal(dom, le16(p.domain)) {
		return false
	}
	h := md4.New()
	h.Write(le16(p.pass))
	k := hmac.New(md5.New, h.Sum(nil))
	k.Write(le16(strings.ToUpper(p.user) + p.domain))
	proof := hmac.New(md5.New, k.Sum(nil))
	proof.Write(nonce)
	proof.Write(nt[16:])
	return hmac.Equal(proof.Sum(nil), nt[:16])
}

// through connects a bridge to a TLS websocket server through proxy.
func through(t *testing.T, proxy *url.URL) error {
	t.Helper()
	e := newEchoServer()
	ts := httptest.NewTLSServer(e.handler())
	t.Cleanup(ts.Close)
	c, err := New(Options{
		URL:       "wss" + strings.TrimPrefix(ts.URL, "https") + "/remohop/v1/udp",
		TLSConfig: ts.Client().Transport.(*http.Transport).TLSClientConfig,
		Proxy:     func(*url.URL) (*url.URL, error) { return proxy, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		return err
	}
	roundTrip(t, c, 4000, "through the proxy")
	return nil
}

func TestProxyAuthentication(t *testing.T) {
	const ntUser = `LAB%5Calice:s3cret`
	t.Run("Basic, only after the proxy asked", func(t *testing.T) {
		p := newAuthProxy(t, `Basic realm="office"`)
		if err := through(t, p.url("alice:s3cret")); err != nil {
			t.Fatal(err)
		}
		if got := p.seen(); len(got) != 2 || got[0] != "" || got[1] != "Basic" {
			t.Fatalf("requests %q, want an unauthenticated one and then Basic", got)
		}
	})
	t.Run("NTLM", func(t *testing.T) {
		p := newAuthProxy(t, "NTLM")
		if err := through(t, p.url(ntUser)); err != nil {
			t.Fatal(err)
		}
		if got := p.seen(); len(got) != 3 || got[1] != "NTLM" || got[2] != "NTLM" {
			t.Fatalf("requests %q, want none, NTLM, NTLM", got)
		}
	})
	t.Run("Negotiate with NTLM inside", func(t *testing.T) {
		p := newAuthProxy(t, "Negotiate")
		if err := through(t, p.url(ntUser)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the strongest scheme offered, not Basic", func(t *testing.T) {
		p := newAuthProxy(t, `Basic realm="office"`, "NTLM", "Negotiate")
		if err := through(t, p.url(ntUser)); err != nil {
			t.Fatal(err)
		}
		for _, s := range p.seen() {
			if s == "Basic" {
				t.Fatalf("the password went out in Basic although the proxy takes a challenge: %q", p.seen())
			}
		}
	})
	t.Run("challenges in one header", func(t *testing.T) {
		p := newAuthProxy(t, `Negotiate, NTLM, Basic realm="a, b"`)
		if err := through(t, p.url(ntUser)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("Kerberos only, then Basic", func(t *testing.T) {
		p := newAuthProxy(t, "Negotiate", `Basic realm="office"`)
		p.kerberosOnly, p.user = true, `LAB\alice`
		if err := through(t, p.url(ntUser)); err != nil {
			t.Fatal(err)
		}
		if got := p.seen(); got[len(got)-1] != "Basic" {
			t.Fatalf("requests %q, want Basic last", got)
		}
	})
	t.Run("Kerberos only", func(t *testing.T) {
		p := newAuthProxy(t, "Negotiate")
		p.kerberosOnly = true
		err := through(t, p.url(ntUser))
		if err == nil || !strings.Contains(err.Error(), "Kerberos") || !strings.Contains(err.Error(), "407") {
			t.Fatalf("err = %v, want a refusal that names Kerberos", err)
		}
	})
	t.Run("a wrong password is refused once and not repeated in another scheme", func(t *testing.T) {
		p := newAuthProxy(t, "NTLM", `Basic realm="office"`)
		err := through(t, p.url(`LAB%5Calice:not-the-password`))
		if err == nil || !strings.Contains(err.Error(), "did not accept") || strings.Contains(err.Error(), "not-the-password") || strings.Contains(err.Error(), "alice") {
			t.Fatalf("err = %v, want a refusal without the credentials in it", err)
		}
		for _, s := range p.seen() {
			if s == "Basic" {
				t.Fatalf("the refused password was sent again in Basic: %q", p.seen())
			}
		}
	})
	t.Run("no credentials", func(t *testing.T) {
		p := newAuthProxy(t, "Negotiate", "NTLM")
		err := through(t, p.url(""))
		if err == nil || !strings.Contains(err.Error(), "Negotiate, NTLM") || !strings.Contains(err.Error(), "HTTPS_PROXY") || !strings.Contains(err.Error(), "DOMAIN%5CUSER") {
			t.Fatalf("err = %v, want the schemes and how to configure credentials", err)
		}
		if got := p.seen(); len(got) != 1 {
			t.Fatalf("requests %q, want one", got)
		}
	})
}

func TestParseChallenges(t *testing.T) {
	got := parseChallenges([]string{"Negotiate", "NTLM TlRMTVNTUAAC", `Basic realm="a, b", Digest realm="x", nonce="y"`})
	want := []challenge{{"negotiate", ""}, {"ntlm", "TlRMTVNTUAAC"}, {"basic", `realm="a`}, {"digest", `realm="x"`}}
	if len(got) != len(want) {
		t.Fatalf("parseChallenges = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("challenge %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if n := offerNames(got); n != "Negotiate, NTLM, Basic, Digest" {
		t.Errorf("offerNames = %q", n)
	}
}
