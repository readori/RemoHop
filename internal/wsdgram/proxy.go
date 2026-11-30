package wsdgram

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/ntlm"
)

// # Proxy authentication
//
// A proxy that wants to know who is asking answers CONNECT with 407 and
// the schemes it takes. The tunnel is then asked for again with a proof,
// in the strongest scheme both sides have:
//
//   - Negotiate and NTLM as the user logged on to this machine, where the
//     system can do that (Windows: sso, nil elsewhere). Nothing has to be
//     configured, which is how browsers get through such a proxy;
//   - Negotiate and NTLM with the user and password of the proxy URL
//     (http://DOMAIN%5CUSER:PASSWORD@proxy:port): NTLMv2, which under
//     Negotiate is what a client without a Kerberos ticket sends. A proxy
//     that takes Kerberos only refuses it, and the next scheme it offered
//     is tried;
//   - Basic with the same user and password.
//
// Nothing is sent before the proxy has asked, so a password is never put
// on the wire in the clear (Basic, to an http:// proxy) for a proxy that
// would have taken a challenge and response. NTLM authenticates a
// connection, not a request, so its messages stay on one connection, the
// one that becomes the tunnel. Credentials and tokens appear in no error.

// ssoSession answers a proxy's challenges as the logged-on user.
type ssoSession interface {
	// step returns the next token to send: first with a nil challenge,
	// then with each token the proxy answered.
	step(challenge []byte) ([]byte, error)
	close()
}

// sso starts single sign-on for scheme ("Negotiate" or "NTLM") towards
// the proxy on host. It is nil where the platform offers none.
var sso func(scheme, host string) (ssoSession, error)

// challenge is one scheme a proxy offered in Proxy-Authenticate, with the
// token that came with it, if any.
type challenge struct {
	scheme string // lower case
	token  string
}

// parseChallenges reads Proxy-Authenticate headers: one challenge per
// header, or several in one, separated by commas.
func parseChallenges(values []string) []challenge {
	var out []challenge
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			scheme, rest, _ := strings.Cut(part, " ")
			switch s := strings.ToLower(scheme); s {
			case "negotiate", "ntlm", "basic", "digest", "kerberos", "bearer":
				out = append(out, challenge{scheme: s, token: strings.TrimSpace(rest)})
			}
			// Anything else is a parameter of the challenge before it.
		}
	}
	return out
}

func offered(cs []challenge, scheme string) (challenge, bool) {
	for _, c := range cs {
		if c.scheme == scheme {
			return c, true
		}
	}
	return challenge{}, false
}

func offerNames(cs []challenge) string {
	var names []string
	for _, c := range cs {
		n := strings.ToUpper(c.scheme[:1]) + c.scheme[1:]
		if c.scheme == "ntlm" {
			n = "NTLM"
		}
		if !strings.Contains(strings.Join(names, ","), n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return "no scheme"
	}
	return strings.Join(names, ", ")
}

// proxyAttempt is one way of answering the proxy: a scheme, and who
// speaks for the user in it.
type proxyAttempt struct {
	scheme string // "negotiate", "ntlm", "basic"
	sso    bool
}

func (a proxyAttempt) header() string {
	switch a.scheme {
	case "negotiate":
		return "Negotiate"
	case "ntlm":
		return "NTLM"
	}
	return "Basic"
}

// proxyTunnel is the state of one dialProxy.
type proxyTunnel struct {
	ctx    context.Context
	dial   func(context.Context, string, string) (net.Conn, error)
	p      *url.URL
	addr   string
	target string

	mu sync.Mutex // guards nc against the cancellation of ctx
	nc net.Conn
	br *bufio.Reader
}

func (t *proxyTunnel) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.nc != nil {
		t.nc.Close()
		t.nc, t.br = nil, nil
	}
}

// connect opens the connection to the proxy, if there is none.
func (t *proxyTunnel) connect() error {
	if t.nc != nil {
		return nil
	}
	nc, err := t.dial(t.ctx, "tcp", t.addr)
	if err != nil {
		return fmt.Errorf("proxy %s: %w", t.addr, err)
	}
	if d, has := t.ctx.Deadline(); has {
		nc.SetDeadline(d)
	}
	if t.p.Scheme == "https" {
		tc := tls.Client(nc, &tls.Config{ServerName: t.p.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(t.ctx); err != nil {
			nc.Close()
			return fmt.Errorf("proxy %s: TLS: %w", t.addr, err)
		}
		nc = tc
	}
	t.mu.Lock()
	t.nc, t.br = nc, bufio.NewReader(nc)
	t.mu.Unlock()
	if t.ctx.Err() != nil {
		nc.SetDeadline(time.Unix(1, 0))
	}
	return nil
}

// ask sends one CONNECT, with authorization if not empty, and reads the
// answer. After anything but a 200 the body has been read, and the
// connection closed if the proxy will not take another request on it.
func (t *proxyTunnel) ask(authorization string) (*http.Response, error) {
	if err := t.connect(); err != nil {
		return nil, err
	}
	var req strings.Builder
	fmt.Fprintf(&req, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: remohop-wsdgram/1\r\nProxy-Connection: Keep-Alive\r\n", t.target, t.target)
	if authorization != "" {
		fmt.Fprintf(&req, "Proxy-Authorization: %s\r\n", authorization)
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(t.nc, req.String()); err != nil {
		t.close()
		return nil, fmt.Errorf("proxy %s: %w", t.addr, err)
	}
	resp, err := http.ReadResponse(t.br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.close()
		return nil, fmt.Errorf("proxy %s: %w", t.addr, err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	// The error page: read past it to use the connection again, or give
	// the connection up if that cannot be done.
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 256<<10))
	more, _ := resp.Body.Read(make([]byte, 1))
	resp.Body.Close()
	if err != nil || more > 0 || resp.Close || strings.EqualFold(resp.Header.Get("Proxy-Connection"), "close") ||
		(resp.ContentLength < 0 && len(resp.TransferEncoding) == 0) {
		t.close()
	}
	return resp, nil
}

// dialProxy opens a tunnel to target through an HTTP(S) proxy with
// CONNECT, authenticating to the proxy if it asks (see above).
func dialProxy(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), p *url.URL, target string) (net.Conn, error) {
	var port string
	switch p.Scheme {
	case "http", "":
		port = "80"
	case "https":
		port = "443"
	default:
		return nil, fmt.Errorf("proxy %s: only http:// and https:// proxies are supported", p.Scheme+"://"+p.Host)
	}
	t := &proxyTunnel{ctx: ctx, dial: dial, p: p, addr: p.Host, target: target}
	if p.Port() == "" {
		t.addr = net.JoinHostPort(p.Hostname(), port)
	}
	stop := context.AfterFunc(ctx, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.nc != nil {
			t.nc.SetDeadline(time.Unix(1, 0))
		}
	})
	defer stop()
	nc, err := t.authenticate()
	if err != nil {
		t.close()
		return nil, err
	}
	stop()
	nc.SetDeadline(time.Time{})
	return nc, nil
}

// tunnel is the connection once the proxy has said 200, with whatever the
// proxy sent right behind its answer.
func (t *proxyTunnel) tunnel() net.Conn {
	t.mu.Lock()
	nc, br := t.nc, t.br
	t.nc, t.br = nil, nil
	t.mu.Unlock()
	if br.Buffered() > 0 {
		head, _ := br.Peek(br.Buffered())
		return &prefixConn{Conn: nc, r: io.MultiReader(bytes.NewReader(bytes.Clone(head)), nc)}
	}
	return nc
}

func (t *proxyTunnel) refused(resp *http.Response, hint string) error {
	if hint != "" {
		hint = " (" + hint + ")"
	}
	return fmt.Errorf("proxy %s refused to connect to %s: %s%s", t.addr, t.target, resp.Status, hint)
}

const credentialsHint = "put the proxy's user and password in HTTPS_PROXY: http://USER:PASSWORD@proxy:port, with DOMAIN%5CUSER for a Windows domain user"

func (t *proxyTunnel) authenticate() (net.Conn, error) {
	resp, err := t.ask("")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return t.tunnel(), nil
	}
	if resp.StatusCode != http.StatusProxyAuthRequired {
		return nil, t.refused(resp, "")
	}
	offers := parseChallenges(resp.Header.Values("Proxy-Authenticate"))
	var creds *ntlm.Credentials
	if t.p.User != nil && t.p.User.Username() != "" {
		pass, _ := t.p.User.Password()
		user, domain := ntlm.ParseUser(t.p.User.Username())
		creds = &ntlm.Credentials{User: user, Domain: domain, Password: pass}
	}

	// What can be tried, strongest first.
	var attempts []proxyAttempt
	for _, scheme := range []string{"negotiate", "ntlm"} {
		if _, ok := offered(offers, scheme); !ok {
			continue
		}
		if sso != nil {
			attempts = append(attempts, proxyAttempt{scheme: scheme, sso: true})
		}
		if creds != nil {
			attempts = append(attempts, proxyAttempt{scheme: scheme})
		}
	}
	if _, ok := offered(offers, "basic"); ok && creds != nil {
		attempts = append(attempts, proxyAttempt{scheme: "basic"})
	}
	if len(attempts) == 0 {
		hint := "it asks for authentication (" + offerNames(offers) + ") and none is configured: " + credentialsHint
		switch {
		case len(offers) == 0:
			hint = "it asks for authentication without saying how"
		case creds != nil:
			hint = "it asks for authentication by " + offerNames(offers) + ", which RemoHop cannot do with a user name and password"
		}
		return nil, t.refused(resp, hint)
	}

	var lastErr error
	for _, a := range attempts {
		nc, final, err := t.attempt(a, creds)
		if err == nil {
			return nc, nil
		}
		lastErr = err
		if final || t.ctx.Err() != nil {
			// The proxy took the scheme and refused the proof: another
			// scheme would only repeat the wrong password to it.
			break
		}
	}
	return nil, lastErr
}

// attempt authenticates one way. final reports that a failure settles the
// matter: the proxy saw the proof and refused it.
func (t *proxyTunnel) attempt(a proxyAttempt, creds *ntlm.Credentials) (_ net.Conn, final bool, err error) {
	if a.scheme == "basic" {
		raw := t.p.User.Username() + ":" + creds.Password
		resp, err := t.ask("Basic " + base64.StdEncoding.EncodeToString([]byte(raw)))
		if err != nil {
			return nil, false, err
		}
		if resp.StatusCode == http.StatusOK {
			return t.tunnel(), true, nil
		}
		hint := ""
		if resp.StatusCode == http.StatusProxyAuthRequired {
			hint = "it did not accept the user name and password given in HTTPS_PROXY"
		}
		return nil, true, t.refused(resp, hint)
	}

	// Negotiate and NTLM: a token each way until the proxy is satisfied,
	// all on one connection.
	var next func(challenge []byte) ([]byte, error)
	who := "the user name and password given in HTTPS_PROXY"
	if a.sso {
		s, err := sso(a.header(), t.p.Hostname())
		if err != nil {
			return nil, false, fmt.Errorf("proxy %s: signing on as this machine's user: %w", t.addr, err)
		}
		defer s.close()
		next, who = s.step, "this machine's logged-on user"
	} else {
		next = func(challenge []byte) ([]byte, error) {
			if challenge == nil {
				return ntlm.Negotiate(), nil
			}
			if !ntlm.IsMessage(challenge) {
				return nil, errors.New("the proxy answered with something other than an NTLM challenge")
			}
			return ntlm.Authenticate(challenge, *creds)
		}
	}
	// A fresh connection: the first message must travel on the connection
	// the last one will.
	t.close()
	var in []byte
	for leg := 0; leg < 4; leg++ {
		out, err := next(in)
		if err != nil {
			return nil, false, fmt.Errorf("proxy %s: %s authentication: %w", t.addr, a.header(), err)
		}
		resp, err := t.ask(a.header() + " " + base64.StdEncoding.EncodeToString(out))
		if err != nil {
			return nil, false, err
		}
		if resp.StatusCode == http.StatusOK {
			return t.tunnel(), true, nil
		}
		if resp.StatusCode != http.StatusProxyAuthRequired {
			return nil, true, t.refused(resp, "")
		}
		c, _ := offered(parseChallenges(resp.Header.Values("Proxy-Authenticate")), a.scheme)
		if c.token == "" {
			// No challenge to go on with.
			if leg == 0 {
				hint := "it did not take up " + a.header() + " authentication as " + who
				if a.scheme == "negotiate" && !a.sso {
					hint = "it offers Negotiate but did not take NTLM inside it: it wants a Kerberos ticket, which RemoHop can present only on Windows, as the logged-on user"
				}
				return nil, false, t.refused(resp, hint)
			}
			return nil, true, t.refused(resp, "it did not accept "+who)
		}
		if in, err = base64.StdEncoding.DecodeString(c.token); err != nil {
			return nil, false, fmt.Errorf("proxy %s: malformed %s challenge", t.addr, a.header())
		}
		if t.nc == nil {
			return nil, false, fmt.Errorf("proxy %s closed the connection in the middle of %s authentication", t.addr, a.header())
		}
	}
	return nil, false, fmt.Errorf("proxy %s: %s authentication did not finish", t.addr, a.header())
}

type prefixConn struct {
	net.Conn
	r io.Reader
}

func (p *prefixConn) Read(b []byte) (int, error) { return p.r.Read(b) }
