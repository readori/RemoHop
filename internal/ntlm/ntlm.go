// Package ntlm is the client side of NTLMv2 authentication (MS-NLMP), as
// far as an HTTP proxy asks for it: the two messages a client sends, built
// from a user name, a password and the proxy's challenge.
//
// It exists because the HTTP proxies of Windows-centred office networks
// commonly accept nothing else (or Negotiate, which a client without a
// Kerberos ticket answers with these same messages), and a machine behind
// such a proxy has no other way out. NTLM is old cryptography (MD4 and
// HMAC-MD5): the package does what the protocol requires and nothing with
// it protects a session. The password proves the user to the proxy, as the
// network's operator set it up; RemoHop's own encryption runs inside the
// tunnel the proxy then opens.
//
// Only NTLMv2 is produced. No message is signed or sealed (a proxy does not
// ask for it), and no session key is derived.
package ntlm

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/md4" //nolint:staticcheck // NTLM is defined in terms of MD4
)

const signature = "NTLMSSP\x00"

// Negotiate flags (MS-NLMP 2.2.2.5).
const (
	flagUnicode       = 0x00000001
	flagOEM           = 0x00000002
	flagRequestTarget = 0x00000004
	flagNTLM          = 0x00000200
	flagAlwaysSign    = 0x00008000
	flagExtendedSec   = 0x00080000
	flagTargetInfo    = 0x00800000
	flag128           = 0x20000000
	flag56            = 0x80000000
)

// AV pair IDs in a challenge's target information (MS-NLMP 2.2.2.1).
const (
	avEOL       = 0
	avTimestamp = 7
)

// Credentials identify a user to the proxy.
type Credentials struct {
	User     string
	Domain   string
	Password string
}

// ParseUser splits a user name as people write it: DOMAIN\user gives the
// domain and the user; user@domain.example (a user principal name) and a
// bare name are passed on whole, with no domain, which is how a server
// expects them.
func ParseUser(s string) (user, domain string) {
	if d, u, ok := strings.Cut(s, `\`); ok {
		return u, d
	}
	return s, ""
}

// Negotiate returns the first message (NEGOTIATE_MESSAGE): it names no
// domain or workstation and asks for NTLMv2 over Unicode.
func Negotiate() []byte {
	m := make([]byte, 32)
	copy(m, signature)
	binary.LittleEndian.PutUint32(m[8:], 1)
	binary.LittleEndian.PutUint32(m[12:], flagUnicode|flagOEM|flagRequestTarget|flagNTLM|flagAlwaysSign|flagExtendedSec|flag128|flag56)
	// Empty domain and workstation fields, both at the end of the message.
	binary.LittleEndian.PutUint32(m[20:], 32)
	binary.LittleEndian.PutUint32(m[28:], 32)
	return m
}

// IsMessage reports whether b is an NTLM message, as opposed to, say, a
// Kerberos token inside Negotiate.
func IsMessage(b []byte) bool {
	return len(b) >= 12 && string(b[:8]) == signature
}

type challenge struct {
	flags      uint32
	nonce      [8]byte
	targetInfo []byte
	timestamp  []byte // from the target information, if the server sent one
}

func field(m []byte, at int) ([]byte, error) {
	if len(m) < at+8 {
		return nil, errors.New("ntlm: truncated message")
	}
	n, off := int(binary.LittleEndian.Uint16(m[at:])), int(binary.LittleEndian.Uint32(m[at+4:]))
	if n == 0 {
		return nil, nil
	}
	if off < 0 || off > len(m) || n > len(m)-off {
		return nil, errors.New("ntlm: field out of bounds")
	}
	return m[off : off+n], nil
}

func parseChallenge(m []byte) (*challenge, error) {
	if !IsMessage(m) || binary.LittleEndian.Uint32(m[8:]) != 2 || len(m) < 32 {
		return nil, errors.New("ntlm: not a challenge message")
	}
	c := &challenge{flags: binary.LittleEndian.Uint32(m[20:])}
	copy(c.nonce[:], m[24:32])
	if c.flags&flagTargetInfo != 0 && len(m) >= 48 {
		info, err := field(m, 40)
		if err != nil {
			return nil, err
		}
		c.targetInfo = info
		for p := info; len(p) >= 4; {
			id, n := binary.LittleEndian.Uint16(p), int(binary.LittleEndian.Uint16(p[2:]))
			if id == avEOL || n > len(p)-4 {
				break
			}
			if id == avTimestamp && n == 8 {
				c.timestamp = p[4:12]
			}
			p = p[4+n:]
		}
	}
	return c, nil
}

func utf16le(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, v := range u {
		binary.LittleEndian.PutUint16(b[2*i:], v)
	}
	return b
}

func hmacMD5(key []byte, parts ...[]byte) []byte {
	h := hmac.New(md5.New, key)
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// ntowfv2 is the key NTLMv2 responses are made with (MS-NLMP 3.3.2).
func ntowfv2(c Credentials) []byte {
	h := md4.New()
	h.Write(utf16le(c.Password))
	return hmacMD5(h.Sum(nil), utf16le(strings.ToUpper(c.User)+c.Domain))
}

// filetime is t as Windows counts time: 100 ns steps since 1601.
func filetime(t time.Time) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, uint64(t.UnixNano()/100)+116444736000000000)
	return b
}

// responses computes the NTLMv2 and LMv2 responses to a challenge.
func responses(c Credentials, ch *challenge, clientNonce, timestamp []byte) (nt, lm []byte) {
	key := ntowfv2(c)
	// The "temp" of MS-NLMP 3.3.2: version, time, our nonce, and the
	// server's target information echoed back.
	blob := make([]byte, 0, 32+len(ch.targetInfo))
	blob = append(blob, 1, 1, 0, 0, 0, 0, 0, 0)
	blob = append(blob, timestamp...)
	blob = append(blob, clientNonce...)
	blob = append(blob, 0, 0, 0, 0)
	blob = append(blob, ch.targetInfo...)
	blob = append(blob, 0, 0, 0, 0)
	nt = append(hmacMD5(key, ch.nonce[:], blob), blob...)
	if ch.timestamp != nil {
		// A server that sent a timestamp gets no LMv2 response.
		lm = make([]byte, 24)
	} else {
		lm = append(hmacMD5(key, ch.nonce[:], clientNonce), clientNonce...)
	}
	return nt, lm
}

// Authenticate answers the server's challenge (CHALLENGE_MESSAGE) with the
// third message (AUTHENTICATE_MESSAGE) for the given credentials.
func Authenticate(challengeMsg []byte, c Credentials) ([]byte, error) {
	ch, err := parseChallenge(challengeMsg)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ts := ch.timestamp
	if ts == nil {
		ts = filetime(time.Now())
	}
	nt, lm := responses(c, ch, nonce, ts)
	domain, user := utf16le(c.Domain), utf16le(c.User)

	const head = 64
	m := make([]byte, head, head+len(domain)+len(user)+len(lm)+len(nt))
	copy(m, signature)
	binary.LittleEndian.PutUint32(m[8:], 3)
	put := func(at int, v []byte) {
		binary.LittleEndian.PutUint16(m[at:], uint16(len(v)))
		binary.LittleEndian.PutUint16(m[at+2:], uint16(len(v)))
		binary.LittleEndian.PutUint32(m[at+4:], uint32(len(m)))
		m = append(m, v...)
	}
	put(28, domain)
	put(36, user)
	put(44, nil) // workstation
	put(12, lm)
	put(20, nt)
	put(52, nil) // session key
	binary.LittleEndian.PutUint32(m[60:], flagUnicode|flagRequestTarget|flagNTLM|flagAlwaysSign|flagExtendedSec|flagTargetInfo|flag128|flag56)
	return m, nil
}
