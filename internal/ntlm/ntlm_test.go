package ntlm

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The NTLMv2 example of the protocol specification (MS-NLMP 4.2.4): user
// "User" of domain "Domain" with password "Password".
func TestSpecificationVectors(t *testing.T) {
	c := Credentials{User: "User", Domain: "Domain", Password: "Password"}
	if got, want := ntowfv2(c), unhex(t, "0c868a403bfd7a93a3001ef22ef02e3f"); !bytes.Equal(got, want) {
		t.Fatalf("NTOWFv2 = %x, want %x", got, want)
	}
	info := unhex(t, "02000c0044006f006d00610069006e00"+"01000c00530065007200760065007200"+"00000000")
	ch := &challenge{targetInfo: info}
	copy(ch.nonce[:], unhex(t, "0123456789abcdef"))
	clientNonce := unhex(t, "aaaaaaaaaaaaaaaa")
	nt, lm := responses(c, ch, clientNonce, make([]byte, 8))
	if got, want := nt[:16], unhex(t, "68cd0ab851e51c96aabc927bebef6a1c"); !bytes.Equal(got, want) {
		t.Errorf("NTProofStr = %x, want %x", got, want)
	}
	if want := unhex(t, "86c35097ac9cec102554764a57cccc19aaaaaaaaaaaaaaaa"); !bytes.Equal(lm, want) {
		t.Errorf("LMv2 response = %x, want %x", lm, want)
	}
	// The blob after the proof: version, time, our nonce, the target
	// information, each followed by what the specification puts there.
	wantBlob := append(unhex(t, "0101000000000000"+"0000000000000000"+"aaaaaaaaaaaaaaaa"+"00000000"), info...)
	wantBlob = append(wantBlob, 0, 0, 0, 0)
	if !bytes.Equal(nt[16:], wantBlob) {
		t.Errorf("blob = %x, want %x", nt[16:], wantBlob)
	}
}

// testChallenge builds a CHALLENGE_MESSAGE as a server would.
func testChallenge(nonce []byte, info []byte) []byte {
	const head = 56
	m := make([]byte, head, head+len(info))
	copy(m, signature)
	binary.LittleEndian.PutUint32(m[8:], 2)
	binary.LittleEndian.PutUint32(m[16:], head) // empty target name
	flags := uint32(flagUnicode | flagNTLM)
	if info != nil {
		flags |= flagTargetInfo
	}
	binary.LittleEndian.PutUint32(m[20:], flags)
	copy(m[24:], nonce)
	binary.LittleEndian.PutUint16(m[40:], uint16(len(info)))
	binary.LittleEndian.PutUint16(m[42:], uint16(len(info)))
	binary.LittleEndian.PutUint32(m[44:], head)
	return append(m, info...)
}

func TestMessages(t *testing.T) {
	neg := Negotiate()
	if !IsMessage(neg) || binary.LittleEndian.Uint32(neg[8:]) != 1 || len(neg) != 32 {
		t.Fatalf("Negotiate = %x", neg)
	}
	if IsMessage([]byte("`\x82\x01\x00 a Kerberos token")) || IsMessage(nil) {
		t.Fatal("IsMessage accepts what is not NTLM")
	}

	// A challenge with a timestamp: it is echoed, and no LMv2 response.
	ts := unhex(t, "0011223344556677")
	info := append(unhex(t, "0700"+"0800"), ts...)
	info = append(info, 0, 0, 0, 0)
	c := Credentials{User: "alice", Domain: "LAB", Password: "s3cret"}
	auth, err := Authenticate(testChallenge(unhex(t, "0123456789abcdef"), info), c)
	if err != nil {
		t.Fatal(err)
	}
	get := func(at int) []byte {
		t.Helper()
		v, err := field(auth, at)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if binary.LittleEndian.Uint32(auth[8:]) != 3 {
		t.Fatalf("message type %d", binary.LittleEndian.Uint32(auth[8:]))
	}
	if !bytes.Equal(get(28), utf16le("LAB")) || !bytes.Equal(get(36), utf16le("alice")) {
		t.Errorf("domain %x, user %x", get(28), get(36))
	}
	if lm := get(12); !bytes.Equal(lm, make([]byte, 24)) {
		t.Errorf("LM response with a server timestamp = %x, want zeros", lm)
	}
	nt := get(20)
	if len(nt) < 16+28 || !bytes.Equal(nt[16+8:16+16], ts) {
		t.Fatalf("NT response does not carry the server's timestamp: %x", nt)
	}
	// The proof is what a server computes from the same secret.
	if want := hmacMD5(ntowfv2(c), unhex(t, "0123456789abcdef"), nt[16:]); !bytes.Equal(nt[:16], want) {
		t.Errorf("proof %x, want %x", nt[:16], want)
	}
	// Another password gives another proof.
	other, _ := Authenticate(testChallenge(unhex(t, "0123456789abcdef"), info), Credentials{User: "alice", Domain: "LAB", Password: "wrong"})
	if v, _ := field(other, 20); bytes.Equal(hmacMD5(ntowfv2(c), unhex(t, "0123456789abcdef"), v[16:]), v[:16]) {
		t.Error("a wrong password proved itself")
	}

	for _, bad := range [][]byte{nil, []byte("NTLMSSP\x00"), neg, testChallenge(make([]byte, 8), nil)[:30]} {
		if _, err := Authenticate(bad, c); err == nil {
			t.Errorf("Authenticate accepted a malformed challenge %x", bad)
		}
	}
	// Target information that points outside the message is refused.
	evil := testChallenge(make([]byte, 8), []byte{0, 0, 0, 0})
	binary.LittleEndian.PutUint32(evil[44:], 1<<30)
	if _, err := Authenticate(evil, c); err == nil {
		t.Error("target information out of bounds was accepted")
	}
}

func TestParseUser(t *testing.T) {
	for in, want := range map[string][2]string{
		`LAB\alice`:         {"alice", "LAB"},
		"alice":             {"alice", ""},
		"alice@lab.example": {"alice@lab.example", ""},
		`\alice`:            {"alice", ""},
	} {
		if u, d := ParseUser(in); u != want[0] || d != want[1] {
			t.Errorf("ParseUser(%q) = %q, %q; want %q, %q", in, u, d, want[0], want[1])
		}
	}
}
