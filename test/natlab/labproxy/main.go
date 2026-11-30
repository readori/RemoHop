// Command labproxy is the middlebox of the NAT lab (test/natlab/natlab.sh):
// the things an enterprise network puts between a machine and the
// Internet, small enough to read and strict enough to fail a client that
// gets them wrong.
//
//	labproxy gen DIR NAME...
//	    writes a CA (ca.pem, ca-key.pem) and one certificate per NAME
//	    (NAME.pem, NAME-key.pem; a NAME that parses as an IP address gets
//	    an IP subject alternative name).
//
//	labproxy connect -listen ADDR [-auth none|basic|ntlm|negotiate|kerberos]
//	        [-user U -pass P -domain D] [-ports 443,...]
//	        [-bump DIR [-roots FILE] [-no-websocket]]
//	    an HTTP CONNECT proxy. -auth asks for Basic, NTLM (NTLMv2 only,
//	    verified), Negotiate (accepts an NTLM token, as a proxy does for a
//	    machine without a Kerberos ticket) or Kerberos (Negotiate, and
//	    refuses NTLM). -ports lists the only ports it tunnels to. -bump
//	    makes it a TLS-inspecting proxy: it answers the client's TLS itself
//	    with a certificate for the target signed by the CA in DIR, and
//	    speaks TLS to the target (checked against -roots); -no-websocket
//	    makes the inspection refuse WebSocket upgrades.
//
//	labproxy captive -listen ADDR [-tls DIR]
//	    a captive portal: every HTTP request is redirected to its login
//	    page; with -tls it answers TLS with a certificate of its own CA.
//
// Every tunnel, refusal and interception is logged on stdout, one line
// each, for the lab to grep.
package main

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/md4" //nolint:staticcheck // NTLM is defined in terms of MD4
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "gen":
		err = gen(os.Args[2:])
	case "connect":
		err = connect(os.Args[2:])
	case "captive":
		err = captive(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "labproxy:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: labproxy gen DIR NAME... | connect -listen ADDR [options] | captive -listen ADDR [options]")
	os.Exit(2)
}

var logMu sync.Mutex

func logf(format string, args ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	fmt.Printf(format+"\n", args...)
}

// ---- certificates --------------------------------------------------------

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey

	mu     sync.Mutex
	leaves map[string]*tls.Certificate
}

func newSerial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 100))
	return n
}

func writePEM(path, typ string, der []byte, mode os.FileMode) error {
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), mode)
}

func newAuthority(name string) (*authority, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          newSerial(),
		Subject:               pkix.Name{CommonName: name, Organization: []string{"RemoHop NAT lab"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	return &authority{cert: cert, key: key, leaves: map[string]*tls.Certificate{}}, der, nil
}

func loadAuthority(dir string) (*authority, error) {
	cp, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err != nil {
		return nil, err
	}
	kp, err := os.ReadFile(filepath.Join(dir, "ca-key.pem"))
	if err != nil {
		return nil, err
	}
	cb, _ := pem.Decode(cp)
	kb, _ := pem.Decode(kp)
	if cb == nil || kb == nil {
		return nil, errors.New("malformed CA in " + dir)
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, err
	}
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		return nil, err
	}
	return &authority{cert: cert, key: key, leaves: map[string]*tls.Certificate{}}, nil
}

// issue returns a certificate for name (a DNS name or an IP address) with
// its DER encoding and key.
func (a *authority) issue(name string) (*tls.Certificate, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c := a.leaves[name]; c != nil {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: newSerial(),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(name); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{name}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &key.PublicKey, a.key)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der, a.cert.Raw}, PrivateKey: key}
	a.leaves[name] = c
	return c, nil
}

func gen(args []string) error {
	if len(args) < 1 {
		usage()
	}
	dir := args[0]
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	a, der, err := newAuthority("RemoHop NAT lab CA " + filepath.Base(dir))
	if err != nil {
		return err
	}
	kder, err := x509.MarshalECPrivateKey(a.key)
	if err != nil {
		return err
	}
	if err := writePEM(filepath.Join(dir, "ca.pem"), "CERTIFICATE", der, 0o644); err != nil {
		return err
	}
	if err := writePEM(filepath.Join(dir, "ca-key.pem"), "EC PRIVATE KEY", kder, 0o600); err != nil {
		return err
	}
	for _, name := range args[1:] {
		c, err := a.issue(name)
		if err != nil {
			return err
		}
		kder, err := x509.MarshalECPrivateKey(c.PrivateKey.(*ecdsa.PrivateKey))
		if err != nil {
			return err
		}
		if err := writePEM(filepath.Join(dir, name+".pem"), "CERTIFICATE", c.Certificate[0], 0o644); err != nil {
			return err
		}
		if err := writePEM(filepath.Join(dir, name+"-key.pem"), "EC PRIVATE KEY", kder, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// ---- CONNECT proxy -------------------------------------------------------

type proxy struct {
	auth, user, pass, domain string
	ports                    map[string]bool
	bump                     *authority
	roots                    *x509.CertPool
	noWebsocket              bool
}

func connect(args []string) error {
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	listen := fs.String("listen", "", "address to listen on")
	p := &proxy{}
	fs.StringVar(&p.auth, "auth", "none", "none, basic, ntlm, negotiate or kerberos")
	fs.StringVar(&p.user, "user", "", "user name")
	fs.StringVar(&p.pass, "pass", "", "password")
	fs.StringVar(&p.domain, "domain", "", "NTLM domain")
	ports := fs.String("ports", "", "comma-separated ports CONNECT is allowed to (default: all)")
	bump := fs.String("bump", "", "inspect TLS with the CA in this directory")
	roots := fs.String("roots", "", "roots the inspecting proxy checks the target against (PEM)")
	fs.BoolVar(&p.noWebsocket, "no-websocket", false, "the inspection refuses WebSocket upgrades")
	fs.Parse(args)
	switch p.auth {
	case "none", "basic", "ntlm", "negotiate", "kerberos":
	default:
		return errors.New("unknown -auth " + p.auth)
	}
	if *ports != "" {
		p.ports = map[string]bool{}
		for _, s := range strings.Split(*ports, ",") {
			p.ports[s] = true
		}
	}
	if *bump != "" {
		a, err := loadAuthority(*bump)
		if err != nil {
			return err
		}
		p.bump = a
		if *roots != "" {
			b, err := os.ReadFile(*roots)
			if err != nil {
				return err
			}
			p.roots = x509.NewCertPool()
			if !p.roots.AppendCertsFromPEM(b) {
				return errors.New("no certificates in " + *roots)
			}
		}
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go p.serve(c)
	}
}

func respond(c net.Conn, status string, headers ...string) {
	var b strings.Builder
	b.WriteString("HTTP/1.1 " + status + "\r\n")
	for _, h := range headers {
		b.WriteString(h + "\r\n")
	}
	b.WriteString("Content-Length: 0\r\n\r\n")
	io.WriteString(c, b.String())
}

// serve handles one client connection: requests until one is tunnelled.
// NTLM authenticates the connection, so its three legs share one.
func (p *proxy) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	var challenge []byte // the NTLM challenge sent on this connection
	for {
		c.SetReadDeadline(time.Now().Add(30 * time.Second))
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		io.Copy(io.Discard, req.Body)
		req.Body.Close()
		if req.Method != http.MethodConnect {
			logf("REFUSED %s %s: not CONNECT", req.Method, req.RequestURI)
			respond(c, "405 Method Not Allowed")
			return
		}
		target := req.RequestURI
		who, done := p.authenticate(c, req, &challenge)
		if !done {
			if who == "close" {
				return
			}
			continue
		}
		_, port, err := net.SplitHostPort(target)
		if err != nil || (p.ports != nil && !p.ports[port]) {
			logf("REFUSED CONNECT %s: port not allowed", target)
			respond(c, "403 Forbidden", "X-Lab-Reason: port not allowed")
			return
		}
		up, err := net.DialTimeout("tcp", target, 5*time.Second)
		if err != nil {
			logf("FAILED CONNECT %s: %v", target, err)
			respond(c, "502 Bad Gateway")
			return
		}
		defer up.Close()
		logf("CONNECT %s user=%s", target, who)
		c.SetReadDeadline(time.Time{})
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		client := net.Conn(&bufConn{Conn: c, r: br})
		if p.bump != nil {
			p.inspect(client, up, target)
			return
		}
		pipe(client, up)
		return
	}
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		io.Copy(dst, src)
		dst.Close()
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

// authenticate checks the request's proxy authorization. done reports that
// the request may go on, as who; otherwise a 407 (or a refusal) has been
// sent and who is "close" when the connection must end.
func (p *proxy) authenticate(c net.Conn, req *http.Request, challenge *[]byte) (who string, done bool) {
	if p.auth == "none" {
		return "-", true
	}
	scheme, token, _ := strings.Cut(req.Header.Get("Proxy-Authorization"), " ")
	scheme = strings.ToLower(scheme)
	switch p.auth {
	case "basic":
		if scheme == "basic" {
			raw, _ := base64.StdEncoding.DecodeString(token)
			if string(raw) == p.user+":"+p.pass {
				return p.user, true
			}
			logf("407 basic: wrong credentials")
		} else {
			logf("407 basic: no credentials")
		}
		respond(c, "407 Proxy Authentication Required", `Proxy-Authenticate: Basic realm="lab"`, "Connection: close")
		return "close", false
	}
	// NTLM, alone or inside Negotiate.
	offer := "NTLM"
	if p.auth != "ntlm" {
		offer = "Negotiate"
	}
	raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(token))
	if !strings.EqualFold(scheme, offer) || len(raw) == 0 {
		logf("407 %s: no credentials", p.auth)
		respond(c, "407 Proxy Authentication Required", "Proxy-Authenticate: "+offer, "Proxy-Connection: keep-alive")
		return "", false
	}
	if p.auth == "kerberos" || !bytes.HasPrefix(raw, []byte("NTLMSSP\x00")) || len(raw) < 12 {
		logf("407 %s: token refused (not a ticket this proxy takes)", p.auth)
		respond(c, "407 Proxy Authentication Required", "Proxy-Authenticate: "+offer, "Connection: close")
		return "close", false
	}
	switch binary.LittleEndian.Uint32(raw[8:]) {
	case 1:
		*challenge = make([]byte, 8)
		rand.Read(*challenge)
		logf("407 %s: challenge sent", p.auth)
		respond(c, "407 Proxy Authentication Required",
			"Proxy-Authenticate: "+offer+" "+base64.StdEncoding.EncodeToString(ntlmChallenge(*challenge)), "Proxy-Connection: keep-alive")
		return "", false
	case 3:
		user, err := ntlmVerify(raw, *challenge, p.user, p.pass, p.domain)
		if err != nil {
			logf("407 %s: %v", p.auth, err)
			respond(c, "407 Proxy Authentication Required", "Proxy-Authenticate: "+offer, "Connection: close")
			return "close", false
		}
		return user, true
	}
	respond(c, "400 Bad Request", "Connection: close")
	return "close", false
}

// ---- NTLMv2, the server's side -------------------------------------------

func utf16le(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, v := range u {
		binary.LittleEndian.PutUint16(b[2*i:], v)
	}
	return b
}

func fromUTF16le(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

const (
	ntlmUnicode    = 0x00000001
	ntlmRequestTgt = 0x00000004
	ntlmNTLM       = 0x00000200
	ntlmAlwaysSign = 0x00008000
	ntlmTargetDom  = 0x00010000
	ntlmESS        = 0x00080000
	ntlmTargetInfo = 0x00800000
	ntlm128        = 0x20000000
	ntlm56         = 0x80000000
)

// ntlmChallenge builds a CHALLENGE_MESSAGE (type 2) for domain LAB.
func ntlmChallenge(challenge []byte) []byte {
	name := utf16le("LAB")
	avPair := func(id uint16, v []byte) []byte {
		b := make([]byte, 4, 4+len(v))
		binary.LittleEndian.PutUint16(b, id)
		binary.LittleEndian.PutUint16(b[2:], uint16(len(v)))
		return append(b, v...)
	}
	var ts [8]byte
	binary.LittleEndian.PutUint64(ts[:], uint64(time.Now().UnixNano()/100+116444736000000000))
	info := avPair(2, name)                                // NetBIOS domain
	info = append(info, avPair(1, utf16le("PROXY"))...)    // NetBIOS computer
	info = append(info, avPair(4, utf16le("lab.test"))...) // DNS domain
	info = append(info, avPair(7, ts[:])...)               // timestamp
	info = append(info, avPair(0, nil)...)
	const head = 56
	m := make([]byte, head, head+len(name)+len(info))
	copy(m, "NTLMSSP\x00")
	binary.LittleEndian.PutUint32(m[8:], 2)
	binary.LittleEndian.PutUint16(m[12:], uint16(len(name)))
	binary.LittleEndian.PutUint16(m[14:], uint16(len(name)))
	binary.LittleEndian.PutUint32(m[16:], head)
	binary.LittleEndian.PutUint32(m[20:], ntlmUnicode|ntlmRequestTgt|ntlmNTLM|ntlmAlwaysSign|ntlmTargetDom|ntlmESS|ntlmTargetInfo|ntlm128|ntlm56)
	copy(m[24:], challenge)
	binary.LittleEndian.PutUint16(m[40:], uint16(len(info)))
	binary.LittleEndian.PutUint16(m[42:], uint16(len(info)))
	binary.LittleEndian.PutUint32(m[44:], uint32(head+len(name)))
	m = append(m, name...)
	return append(m, info...)
}

func ntlmField(m []byte, at int) ([]byte, error) {
	if len(m) < at+8 {
		return nil, errors.New("truncated message")
	}
	n, off := int(binary.LittleEndian.Uint16(m[at:])), int(binary.LittleEndian.Uint32(m[at+4:]))
	if off+n > len(m) {
		return nil, errors.New("field out of bounds")
	}
	return m[off : off+n], nil
}

// ntlmVerify checks an AUTHENTICATE_MESSAGE (type 3) against the challenge
// and the account. Only an NTLMv2 response passes.
func ntlmVerify(m, challenge []byte, user, pass, domain string) (string, error) {
	if challenge == nil {
		return "", errors.New("authenticate without a challenge on this connection")
	}
	nt, err := ntlmField(m, 20)
	if err != nil {
		return "", err
	}
	dom, err := ntlmField(m, 28)
	if err != nil {
		return "", err
	}
	usr, err := ntlmField(m, 36)
	if err != nil {
		return "", err
	}
	gotUser, gotDomain := fromUTF16le(usr), fromUTF16le(dom)
	if len(nt) < 16+28 {
		return "", errors.New("not an NTLMv2 response (NTLMv1 is refused)")
	}
	if !strings.EqualFold(gotUser, user) || !strings.EqualFold(gotDomain, domain) {
		return "", fmt.Errorf("unknown account %s\\%s", gotDomain, gotUser)
	}
	h4 := md4.New()
	h4.Write(utf16le(pass))
	k := hmac.New(md5.New, h4.Sum(nil))
	k.Write(utf16le(strings.ToUpper(gotUser) + gotDomain))
	proof := hmac.New(md5.New, k.Sum(nil))
	proof.Write(challenge)
	proof.Write(nt[16:])
	if !hmac.Equal(proof.Sum(nil), nt[:16]) {
		return "", errors.New("wrong password")
	}
	return gotDomain + `\` + gotUser, nil
}

// ---- TLS inspection ------------------------------------------------------

// inspect is what a TLS-inspecting proxy does with a tunnel: it is the
// server to the client, with a certificate of its own CA for the target,
// and a client to the target.
func (p *proxy) inspect(client, up net.Conn, target string) {
	host, _, _ := net.SplitHostPort(target)
	tc := tls.Server(client, &tls.Config{
		GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := h.ServerName
			if name == "" {
				name = host
			}
			return p.bump.issue(name)
		},
		NextProtos: []string{"http/1.1"},
	})
	tc.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tc.Handshake(); err != nil {
		logf("BUMP %s: the client refused the inspection certificate: %v", target, err)
		return
	}
	uc := tls.Client(up, &tls.Config{ServerName: host, RootCAs: p.roots, NextProtos: []string{"http/1.1"}})
	uc.SetDeadline(time.Now().Add(10 * time.Second))
	if err := uc.Handshake(); err != nil {
		logf("BUMP %s: upstream TLS failed: %v", target, err)
		return
	}
	tc.SetDeadline(time.Time{})
	uc.SetDeadline(time.Time{})
	logf("BUMP %s", target)
	if !p.noWebsocket {
		pipe(tc, uc)
		return
	}
	// An inspection that understands HTTP only: requests pass one at a
	// time, and one that asks to leave HTTP is refused.
	br, ur := bufio.NewReader(tc), bufio.NewReader(uc)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if req.Header.Get("Upgrade") != "" {
			logf("BUMP %s: refused Upgrade: %s", target, req.Header.Get("Upgrade"))
			body := "WebSocket connections are not allowed by the lab's policy.\n"
			fmt.Fprintf(tc, "HTTP/1.1 403 Forbidden\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
			return
		}
		if err := req.Write(uc); err != nil {
			return
		}
		resp, err := http.ReadResponse(ur, req)
		if err != nil {
			return
		}
		err = resp.Write(tc)
		resp.Body.Close()
		if err != nil {
			return
		}
	}
}

// ---- captive portal ------------------------------------------------------

func captive(args []string) error {
	fs := flag.NewFlagSet("captive", flag.ExitOnError)
	listen := fs.String("listen", "", "address to listen on")
	tlsDir := fs.String("tls", "", "answer TLS, with the CA in this directory")
	fs.Parse(args)
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	if *tlsDir != "" {
		a, err := loadAuthority(*tlsDir)
		if err != nil {
			return err
		}
		ln = tls.NewListener(ln, &tls.Config{GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := h.ServerName
			if name == "" {
				name = "portal.lab"
			}
			return a.issue(name)
		}})
	}
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          nil,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			logf("CAPTIVE %s %s%s", r.Method, r.Host, r.URL.Path)
			if r.URL.Path == "/login" && r.Host == "portal.lab" {
				w.Header().Set("Content-Type", "text/html")
				io.WriteString(w, "<html><title>Lab Wi-Fi</title><body>Sign in to use this network.</body></html>\n")
				return
			}
			http.Redirect(w, r, "http://portal.lab/login", http.StatusFound)
		}),
	}
	return srv.Serve(ln)
}
