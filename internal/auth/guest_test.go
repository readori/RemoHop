package auth

import (
	"encoding/json"
	"io"
	"net/netip"
	"testing"
	"time"
)

// codeCheck is a two-step check with one right code.
type codeCheck struct {
	on    bool
	code  string
	asked int
}

func (c *codeCheck) Required() bool { return c.on }
func (c *codeCheck) Check(code string) bool {
	c.asked++
	return code == c.code
}

// firstReply shows the host's first answer of a login to seen.
type firstReply struct {
	io.ReadWriter
	seen func(reply)
}

func (f firstReply) Read(p []byte) (int, error) {
	n, err := f.ReadWriter.Read(p)
	// readMsg reads the length, then the whole message at once.
	if f.seen != nil && n > 4 {
		var rep reply
		if json.Unmarshal(p[:n], &rep) == nil && rep.MsgB != nil {
			f.seen(rep)
		}
	}
	return n, err
}

// A host accepts a guest's password next to its own, says in the result
// whose password a login proved, and asks for the two-step code of that
// password's owner.
func TestGuestPassword(t *testing.T) {
	cb, hb := testBinding(t)
	own, theirs := &codeCheck{code: "111111"}, &codeCheck{code: "222222"}
	guest := &GuestPassword{Password: "guestpassword", Gen: 5, TOTP: theirs}
	srv := &Server{
		PasswordGen: func() (string, uint64) { return "fixedpassword", 0 },
		Guest:       func() *GuestPassword { return guest },
		Limiter:     NewLimiter(LimiterConfig{Now: newClock().now}),
		TOTP:        own,
	}
	try := func(pw, code string) (*Result, error) {
		res, serr, cerr := exchange(t, srv, hb, testSrc, func(rw io.ReadWriter) error {
			return ClientHandshakeWith(rw, cb, PasswordCredential(pw), "", ClientOptions{TOTP: func() (string, error) { return code, nil }})
		})
		if (serr == nil) != (cerr == nil) {
			t.Fatalf("ends disagree: server %v, client %v", serr, cerr)
		}
		return res, cerr
	}
	if res, err := try("fixedpassword", ""); err != nil || res.Guest != 0 {
		t.Fatalf("the host's own password: %+v %v", res, err)
	}
	if res, err := try("guestpassword", ""); err != nil || res.Guest != 5 || res.PasswordGen != 0 {
		t.Fatalf("the guest's password: %+v %v", res, err)
	}

	// Each password has its owner's two-step check.
	own.on = true
	if res, err := try("guestpassword", ""); err != nil || res.Guest != 5 || res.TOTP {
		t.Fatalf("the guest's password while the host's own check is on: %+v %v", res, err)
	}
	if _, err := try("fixedpassword", "222222"); CodeOf(err) != CodeTOTPFailed {
		t.Fatalf("the host's password with the guest's code: %v", err)
	}
	own.on, theirs.on = false, true
	if res, err := try("fixedpassword", ""); err != nil || res.TOTP {
		t.Fatalf("the host's password while only the guest's check is on: %+v %v", res, err)
	}
	if _, err := try("guestpassword", "111111"); CodeOf(err) != CodeTOTPFailed {
		t.Fatalf("the guest's password with the host's code: %v", err)
	}
	if res, err := try("guestpassword", "222222"); err != nil || res.Guest != 5 || !res.TOTP {
		t.Fatalf("the guest's password with its code: %+v %v", res, err)
	}
	theirs.on = false

	// The host's second password comes first: there are two places.
	srv.AltPassword = func() string { return "secondpassword" }
	if _, err := try("guestpassword", ""); CodeOf(err) != CodeAuthFailed {
		t.Fatalf("the guest's password while the host uses both places: %v", err)
	}
	if res, err := try("secondpassword", ""); err != nil || res.Guest != 0 || !res.AltPassword {
		t.Fatalf("the host's second password: %+v %v", res, err)
	}
	srv.AltPassword = nil

	// A guest's password that is also the host's own is the guest's: who
	// offers it must not learn that it is the host's, from the outcome or
	// from the host's answer, which holds two passwords as with any other
	// guest's password.
	answer := func(pw string) (alt bool) {
		t.Helper()
		_, _, cerr := exchange(t, srv, hb, testSrc, func(rw io.ReadWriter) error {
			return ClientHandshakeWith(firstReply{rw, func(rep reply) { alt = rep.Alt != nil }}, cb, PasswordCredential(pw), "", ClientOptions{})
		})
		if cerr != nil {
			t.Fatalf("login with %q: %v", pw, cerr)
		}
		return alt
	}
	if !answer("guestpassword") {
		t.Fatal("the answer for a guest's password holds one password")
	}
	guest = &GuestPassword{Password: "fixedpassword", Gen: 6}
	if res, err := try("fixedpassword", ""); err != nil || res.Guest != 6 {
		t.Fatalf("one password for both: %+v %v", res, err)
	}
	if !answer("fixedpassword") {
		t.Fatal("the answer holds one password when the guest's is the host's own: whoever offers the guest's can tell")
	}
	// Nothing on offer.
	guest = nil
	if _, err := try("guestpassword", ""); CodeOf(err) != CodeAuthFailed {
		t.Fatalf("no guest: %v", err)
	}
	// A host with no password of its own still marks the guest's.
	srv.PasswordGen = func() (string, uint64) { return "", 0 }
	guest = &GuestPassword{Password: "guestpassword", Gen: 9}
	if res, err := try("guestpassword", ""); err != nil || res.Guest != 9 {
		t.Fatalf("the guest's password as the only one: %+v %v", res, err)
	}
}

// A login with the guest's password is none with the host's: it does not
// clear the failed guesses of its source, and it does not make the source one
// that the host knows (exempt from the budget of all sources). Otherwise
// whoever offers the guest's password could guess at the host's without end,
// with a login of its own between the guesses.
func TestGuestLoginIsNoCreditForTheHostsPassword(t *testing.T) {
	cb, hb := testBinding(t)
	clock := newClock()
	newServer := func(cfg LimiterConfig) *Server {
		cfg.Now = clock.now
		return &Server{
			PasswordGen: func() (string, uint64) { return "fixedpassword", 0 },
			Guest:       func() *GuestPassword { return &GuestPassword{Password: "guestpassword", Gen: 1} },
			Limiter:     NewLimiter(cfg),
		}
	}
	try := func(srv *Server, src netip.Addr, pw string) error {
		_, serr, cerr := exchange(t, srv, hb, src, func(rw io.ReadWriter) error {
			return ClientHandshakeWith(rw, cb, PasswordCredential(pw), "", ClientOptions{})
		})
		if serr == nil {
			return nil
		}
		if cerr == nil {
			t.Fatalf("ends disagree: server %v, client in", serr)
		}
		return serr
	}

	// The source's own failures: two are free, the third locks it out,
	// whatever it did with the guest's password in between.
	srv := newServer(LimiterConfig{})
	for range 2 {
		if err := try(srv, testSrc, "a-wrong-guess"); CodeOf(err) != CodeAuthFailed {
			t.Fatalf("a wrong guess: %v", err)
		}
		if err := try(srv, testSrc, "guestpassword"); err != nil {
			t.Fatalf("the guest's password: %v", err)
		}
	}
	if err := try(srv, testSrc, "a-wrong-guess"); CodeOf(err) != CodeAuthFailed {
		t.Fatalf("the third wrong guess: %v", err)
	}
	if err := try(srv, testSrc, "a-wrong-guess"); CodeOf(err) != CodeLockedOut {
		t.Fatalf("after three wrong guesses with the guest's password in between: %v, want a lockout", err)
	}
	// The host's own password does clear them, as before.
	clock.advance(time.Hour)
	srv = newServer(LimiterConfig{})
	for range 3 {
		for range 2 {
			if err := try(srv, testSrc, "a-wrong-guess"); CodeOf(err) != CodeAuthFailed {
				t.Fatalf("a wrong guess: %v", err)
			}
		}
		if err := try(srv, testSrc, "fixedpassword"); err != nil {
			t.Fatalf("the host's password: %v", err)
		}
	}

	// The budget of all sources: spent by others, it holds a source that
	// logged in with the guest's password like any stranger.
	srv = newServer(LimiterConfig{GlobalBurst: 2, GlobalRefill: time.Hour, FreeFailures: 100})
	guestSrc := netip.MustParseAddr("192.0.2.77")
	if err := try(srv, guestSrc, "guestpassword"); err != nil {
		t.Fatalf("the guest's password: %v", err)
	}
	for i := range 2 {
		if err := try(srv, netip.AddrFrom4([4]byte{198, 51, 100, byte(i + 1)}), "a-wrong-guess"); CodeOf(err) != CodeAuthFailed {
			t.Fatalf("a stranger's wrong guess: %v", err)
		}
	}
	if err := try(srv, guestSrc, "a-wrong-guess"); CodeOf(err) != CodeLockedOut {
		t.Fatalf("a guess from the guest's source with the budget spent: %v, want it held like a stranger", err)
	}
	// A source that logged in with the host's password is exempt, as before.
	srv = newServer(LimiterConfig{GlobalBurst: 2, GlobalRefill: time.Hour, FreeFailures: 100})
	if err := try(srv, guestSrc, "fixedpassword"); err != nil {
		t.Fatalf("the host's password: %v", err)
	}
	for i := range 2 {
		if err := try(srv, netip.AddrFrom4([4]byte{198, 51, 100, byte(i + 1)}), "a-wrong-guess"); CodeOf(err) != CodeAuthFailed {
			t.Fatalf("a stranger's wrong guess: %v", err)
		}
	}
	if err := try(srv, guestSrc, "a-wrong-guess"); CodeOf(err) != CodeAuthFailed {
		t.Fatalf("a guess from a source the host knows, with the budget spent: %v", err)
	}
}
