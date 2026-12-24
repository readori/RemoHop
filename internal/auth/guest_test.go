package auth

import (
	"io"
	"testing"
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

	// A guest's password that is the host's own is the host's.
	guest = &GuestPassword{Password: "fixedpassword", Gen: 6}
	if res, err := try("fixedpassword", ""); err != nil || res.Guest != 0 {
		t.Fatalf("one password for both: %+v %v", res, err)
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
