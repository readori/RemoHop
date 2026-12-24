package auth

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"filippo.io/cpace"
)

// rfcSecret is the SHA-1 key of RFC 4226 appendix D and RFC 6238 appendix B.
var rfcSecret = []byte("12345678901234567890")

func TestHOTPVectors(t *testing.T) {
	// RFC 4226, appendix D.
	want := []string{"755224", "287082", "359152", "969429", "338314", "254676", "287922", "162583", "399871", "520489"}
	for i, w := range want {
		if got := hotp(rfcSecret, uint64(i), 6); got != w {
			t.Errorf("HOTP(%d) = %s, want %s", i, got, w)
		}
	}
}

func TestTOTPVectors(t *testing.T) {
	// RFC 6238, appendix B, SHA-1 rows (8 digits; the 6-digit code is
	// the same number modulo 10^6).
	for _, v := range []struct {
		unix int64
		code string
	}{
		{59, "94287082"},
		{1111111109, "07081804"},
		{1111111111, "14050471"},
		{1234567890, "89005924"},
		{2000000000, "69279037"},
		{20000000000, "65353130"},
	} {
		at := time.Unix(v.unix, 0)
		if got := hotp(rfcSecret, totpStep(at), 8); got != v.code {
			t.Errorf("TOTP8(%d) = %s, want %s", v.unix, got, v.code)
		}
		if got := TOTPCode(rfcSecret, at); got != v.code[2:] {
			t.Errorf("TOTP6(%d) = %s, want %s", v.unix, got, v.code[2:])
		}
	}
}

func TestTOTPSkewWindow(t *testing.T) {
	now := time.Unix(1_700_000_015, 0)
	for _, d := range []time.Duration{-TOTPPeriod, 0, TOTPPeriod} {
		code := TOTPCode(rfcSecret, now.Add(d))
		if _, ok := TOTPMatch(rfcSecret, code, now); !ok {
			t.Errorf("code from %v away refused", d)
		}
	}
	for _, d := range []time.Duration{-2 * TOTPPeriod, 2 * TOTPPeriod, 10 * TOTPPeriod} {
		code := TOTPCode(rfcSecret, now.Add(d))
		if _, ok := TOTPMatch(rfcSecret, code, now); ok && code != TOTPCode(rfcSecret, now) {
			t.Errorf("code from %v away accepted", d)
		}
	}
	// What people type around a code.
	code := TOTPCode(rfcSecret, now)
	for _, typed := range []string{code[:3] + " " + code[3:], code[:3] + "-" + code[3:], " " + code + "\n"} {
		if _, ok := TOTPMatch(rfcSecret, typed, now); !ok {
			t.Errorf("%q refused", typed)
		}
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef", code + "0"} {
		if _, ok := TOTPMatch(rfcSecret, bad, now); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestTOTPURI(t *testing.T) {
	uri := TOTPURI(rfcSecret, "Mike's PC: office")
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "otpauth" || u.Host != "totp" {
		t.Fatalf("uri %q", uri)
	}
	if u.Path != "/RemoHop:Mike's PC: office" {
		t.Errorf("label %q", u.Path)
	}
	// The label's own colon is escaped: only the first one separates.
	if raw := strings.TrimPrefix(uri, "otpauth://totp/"); !strings.HasPrefix(raw, "RemoHop:Mike%27s%20PC%3A%20office?") {
		t.Errorf("raw path %q", raw)
	}
	q := u.Query()
	if q.Get("issuer") != "RemoHop" || q.Get("algorithm") != "SHA1" || q.Get("digits") != "6" || q.Get("period") != "30" {
		t.Errorf("parameters %v", q)
	}
	if s, err := DecodeTOTPSecret(q.Get("secret")); err != nil || string(s) != string(rfcSecret) {
		t.Errorf("secret %q: %v", q.Get("secret"), err)
	}
}

func newTOTPStore(t *testing.T, clock *fakeClock) (*TOTPStore, []byte) {
	t.Helper()
	dir := t.TempDir()
	st := OpenTOTPStore(dir)
	st.Now = clock.now
	secret, err := NewTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Enable(secret); err != nil {
		t.Fatal(err)
	}
	return st, secret
}

func TestTOTPStoreOffByDefault(t *testing.T) {
	st := OpenTOTPStore(t.TempDir())
	if st.Required() {
		t.Fatal("a new config directory asks for codes")
	}
	if on, _, err := st.Status(); on || err != nil {
		t.Fatalf("status %v %v", on, err)
	}
	if st.Check("123456") {
		t.Fatal("a code was accepted with the check off")
	}
	var nilStore *TOTPStore
	if nilStore.Required() || nilStore.Check("123456") {
		t.Fatal("nil store")
	}
}

func TestTOTPStoreReplayAndPersistence(t *testing.T) {
	clock := newClock()
	st, secret := newTOTPStore(t, clock)
	if !st.Required() {
		t.Fatal("not required after Enable")
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(st.dir, TOTPFile))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("secret file mode %v %v", fi.Mode(), err)
		}
	}
	code := TOTPCode(secret, clock.now())
	if !st.Check(code) {
		t.Fatal("right code refused")
	}
	if st.Check(code) {
		t.Fatal("the same code was accepted twice")
	}
	// The previous step's code is within the window but older than the
	// one just used.
	if st.Check(TOTPCode(secret, clock.now().Add(-TOTPPeriod))) {
		t.Fatal("an older code was accepted after a newer one")
	}
	// A restarted host remembers.
	st2 := OpenTOTPStore(st.dir)
	st2.Now = clock.now
	if st2.Check(code) {
		t.Fatal("a restarted host accepted a used code")
	}
	// The next code works.
	clock.advance(TOTPPeriod)
	if !st2.Check(TOTPCode(secret, clock.now())) {
		t.Fatal("next code refused")
	}
	if st2.Check("000000") && TOTPCode(secret, clock.now()) != "000000" {
		t.Fatal("wrong code accepted")
	}
	// Off deletes the secret; off again is fine.
	if err := st2.Disable(); err != nil {
		t.Fatal(err)
	}
	if err := st2.Disable(); err != nil {
		t.Fatal(err)
	}
	if st2.Required() {
		t.Fatal("still required after Disable")
	}
}

func TestTOTPStoreCorruptFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, TOTPFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := OpenTOTPStore(dir)
	if !st.Required() {
		t.Fatal("a corrupt secret file switched the check off")
	}
	if on, _, err := st.Status(); !on || err == nil {
		t.Fatalf("status %v %v", on, err)
	}
	if st.Check("123456") {
		t.Fatal("a code was accepted with a corrupt file")
	}
}

// totpServer is a password server that asks for codes from st.
func totpServer(st *TOTPStore, clock *fakeClock) *Server {
	return &Server{
		Password: func() string { return "abcdefgh" },
		Limiter:  NewLimiter(LimiterConfig{Now: clock.now}),
		TOTP:     st,
	}
}

func TestHandshakeTOTP(t *testing.T) {
	clock := newClock()
	st, secret := newTOTPStore(t, clock)
	srv := totpServer(st, clock)
	cb, hb := testBinding(t)
	try := func(pw string, code func() (string, error)) (*Result, int, error, error) {
		asked := 0
		opts := ClientOptions{}
		if code != nil {
			opts.TOTP = func() (string, error) { asked++; return code() }
		}
		res, serr, cerr := exchange(t, srv, hb, testSrc, func(rw io.ReadWriter) error {
			return ClientHandshakeWith(rw, cb, PasswordCredential(pw), "", opts)
		})
		return res, asked, serr, cerr
	}
	right := func() (string, error) { return TOTPCode(secret, clock.now()), nil }

	res, asked, serr, cerr := try("abcdefgh", right)
	if serr != nil || cerr != nil || asked != 1 || !res.TOTP {
		t.Fatalf("right code: res=%+v asked=%d server=%v client=%v", res, asked, serr, cerr)
	}
	// Replay within the window.
	_, _, serr, cerr = try("abcdefgh", right)
	if CodeOf(cerr) != CodeTOTPFailed || CodeOf(serr) != CodeTOTPFailed {
		t.Fatalf("replayed code: server=%v client=%v", serr, cerr)
	}
	// A wrong password is never asked for a code.
	_, asked, _, cerr = try("wrongpass", right)
	if CodeOf(cerr) != CodeAuthFailed || asked != 0 {
		t.Fatalf("wrong password: asked=%d %v", asked, cerr)
	}
	// Nobody to ask: a clear refusal.
	_, _, serr, cerr = try("abcdefgh", nil)
	if CodeOf(cerr) != CodeTOTPRequired || CodeOf(serr) != CodeTOTPRequired {
		t.Fatalf("no prompt: server=%v client=%v", serr, cerr)
	}
	// A prompt that fails ends the login with its error.
	boom := errors.New("prompt closed")
	_, _, _, cerr = try("abcdefgh", func() (string, error) { return "", boom })
	if !errors.Is(cerr, boom) {
		t.Fatalf("prompt error: %v", cerr)
	}
}

// Wrong codes count as failed guesses in the host's limiter; a client that
// cannot ask counts as nothing.
func TestHandshakeTOTPWrongCodeLimits(t *testing.T) {
	clock := newClock()
	st, secret := newTOTPStore(t, clock)
	srv := totpServer(st, clock)
	cb, hb := testBinding(t)
	try := func(code string, prompt bool) error {
		opts := ClientOptions{}
		if prompt {
			opts.TOTP = func() (string, error) { return code, nil }
		}
		_, _, cerr := exchange(t, srv, hb, testSrc, func(rw io.ReadWriter) error {
			return ClientHandshakeWith(rw, cb, PasswordCredential("abcdefgh"), "", opts)
		})
		return cerr
	}
	wrong := "000000"
	if wrong == TOTPCode(secret, clock.now()) {
		wrong = "111111"
	}
	// Not counted: no lockout however often.
	for i := 0; i < 6; i++ {
		if err := try("", false); CodeOf(err) != CodeTOTPRequired {
			t.Fatalf("no prompt %d: %v", i, err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := try(wrong, true); CodeOf(err) != CodeTOTPFailed {
			t.Fatalf("wrong code %d: %v", i, err)
		}
	}
	// The third wrong code armed the lockout: even the right password
	// and code are refused, before anything is asked.
	if err := try(TOTPCode(secret, clock.now()), true); CodeOf(err) != CodeLockedOut {
		t.Fatalf("after three wrong codes: %v", err)
	}
	// A client with nobody to ask does not reset the count either.
	clock.advance(11 * time.Second)
	if err := try("", false); CodeOf(err) != CodeTOTPRequired {
		t.Fatalf("no prompt after lock: %v", err)
	}
	if err := try(wrong, true); CodeOf(err) != CodeTOTPFailed {
		t.Fatalf("fourth wrong code: %v", err)
	}
	if err := try(TOTPCode(secret, clock.now()), true); CodeOf(err) != CodeLockedOut {
		t.Fatalf("the lock was not extended: %v", err)
	}
	// Once it ends, the right code gets in and clears the history.
	clock.advance(21 * time.Second)
	if err := try(TOTPCode(secret, clock.now()), true); err != nil {
		t.Fatalf("after the lock: %v", err)
	}
}

// The owner is asked only about logins that gave a correct code.
func TestHandshakeTOTPBeforeApproval(t *testing.T) {
	clock := newClock()
	st, secret := newTOTPStore(t, clock)
	srv := totpServer(st, clock)
	cb, hb := testBinding(t)
	approvals := 0
	run := func(code string) error {
		cc, hc := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer hc.Close()
			h, err := srv.ReadHello(hc)
			if err != nil {
				return
			}
			srv.Complete(bg, hc, h, hb, testSrc, func(res *Result, announce func() error) error {
				approvals++
				if !res.TOTP {
					t.Error("approver called without a code")
				}
				return announce()
			})
		}()
		err := ClientHandshakeWith(cc, cb, PasswordCredential("abcdefgh"), "", ClientOptions{
			TOTP: func() (string, error) { return code, nil }})
		cc.Close()
		<-done
		return err
	}
	if err := run("99999x"); CodeOf(err) != CodeTOTPRequired && CodeOf(err) != CodeTOTPFailed {
		t.Fatalf("malformed code: %v", err)
	}
	wrong := "000000"
	if wrong == TOTPCode(secret, clock.now()) {
		wrong = "111111"
	}
	if err := run(wrong); CodeOf(err) != CodeTOTPFailed || approvals != 0 {
		t.Fatalf("wrong code: %v, %d approvals", err, approvals)
	}
	if err := run(TOTPCode(secret, clock.now())); err != nil || approvals != 1 {
		t.Fatalf("right code: %v, %d approvals", err, approvals)
	}
}

// Pairings and authorised keys never meet the code round.
func TestHandshakeTOTPTokensAndKeysUnaffected(t *testing.T) {
	clock := newClock()
	st, _ := newTOTPStore(t, clock)
	srv := totpServer(st, clock)
	srv.Tokens = OpenTokenStore(filepath.Join(t.TempDir(), TokensFile))
	cb, hb := testBinding(t)
	tok, err := srv.Tokens.Mint("laptop", cb.ClientKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tokens.Authorize("laptop key", cb.ClientKey); err != nil {
		t.Fatal(err)
	}
	asked := func() (string, error) { t.Error("asked for a code"); return "", nil }
	for _, cred := range []Credential{TokenCredential(tok.ID, tok.Secret), KeyCredential()} {
		res, serr, cerr := exchange(t, srv, hb, testSrc, func(rw io.ReadWriter) error {
			return ClientHandshakeWith(rw, cb, cred, "", ClientOptions{TOTP: asked})
		})
		if serr != nil || cerr != nil || res.TOTP {
			t.Fatalf("%s login: %+v %v %v", cred.Kind, res, serr, cerr)
		}
	}
}

// A client from before the two-step check is refused at once, with a
// refusal it can show, and no guess is counted.
func TestHandshakeTOTPOldClient(t *testing.T) {
	clock := newClock()
	st, _ := newTOTPStore(t, clock)
	srv := totpServer(st, clock)
	cb, hb := testBinding(t)
	oldClient := func(rw io.ReadWriter) error {
		// What a client of the previous release sends: no totp field.
		h := hello{V: Version, Kind: KindPassword}
		ci, _ := h.context(cb)
		msgA, _, err := cpace.Start(NormalizePassword("abcdefgh"), ci)
		if err != nil {
			return err
		}
		h.MsgA = msgA
		if err := writeMsg(rw, h); err != nil {
			return err
		}
		var rep reply
		if err := readMsg(rw, &rep); err != nil {
			return err
		}
		if rep.OK {
			return errWentOn
		}
		return rep.failure()
	}
	for i := 0; i < 5; i++ {
		_, serr, cerr := exchange(t, srv, hb, testSrc, oldClient)
		e, _ := cerr.(*Error)
		if e == nil || e.Code != CodeBadVersion || !strings.Contains(e.Error(), "authenticator app") || !strings.Contains(e.Error(), "update RemoHop") {
			t.Fatalf("old client: %v", cerr)
		}
		if CodeOf(serr) != CodeBadVersion {
			t.Fatalf("server: %v", serr)
		}
	}
	// No guess was counted.
	if _, _, cerr := exchange(t, srv, hb, testSrc, func(rw io.ReadWriter) error {
		return ClientHandshakeWith(rw, cb, PasswordCredential("abcdefgh"), "", ClientOptions{})
	}); CodeOf(cerr) != CodeTOTPRequired {
		t.Fatalf("new client after old ones: %v", cerr)
	}
	// With the check off, old clients log in as before.
	if err := st.Disable(); err != nil {
		t.Fatal(err)
	}
	if _, _, cerr := exchange(t, srv, hb, testSrc, oldClient); !errors.Is(cerr, errWentOn) {
		t.Fatalf("old client with the check off: %v", cerr)
	}
}

var errWentOn = errors.New("the host went on with the login")

// A host that does not know the two-step check ignores hello.totp: a new
// client still logs in there.
func TestHandshakeTOTPNewClientOldHost(t *testing.T) {
	cb, hb := testBinding(t)
	srv := passwordServer("abcdefgh") // no TOTP: what an old host does
	_, serr, cerr := exchange(t, srv, hb, testSrc, func(rw io.ReadWriter) error {
		return ClientHandshakeWith(rw, cb, PasswordCredential("abcdefgh"), "", ClientOptions{
			TOTP: func() (string, error) { t.Error("asked"); return "", nil }})
	})
	if serr != nil || cerr != nil {
		t.Fatalf("server=%v client=%v", serr, cerr)
	}
}

// A client that hangs up while asked for a code (the person cancelled)
// tried no code: that is not counted as a failed guess.
func TestHandshakeTOTPHangUpNotCounted(t *testing.T) {
	clock := newClock()
	st, secret := newTOTPStore(t, clock)
	srv := totpServer(st, clock)
	cb, hb := testBinding(t)
	errCancel := errors.New("cancelled")
	for i := 0; i < 6; i++ {
		cc, hc := net.Pipe()
		done := make(chan error, 1)
		go func() {
			_, err := srv.Handshake(bg, hc, hb, testSrc)
			hc.Close()
			done <- err
		}()
		err := ClientHandshakeWith(cc, cb, PasswordCredential("abcdefgh"), "", ClientOptions{TOTP: func() (string, error) {
			cc.Close() // what cancelling a dial does to its stream
			return "", errCancel
		}})
		if !errors.Is(err, errCancel) && err == nil {
			t.Fatalf("hang-up %d: %v", i, err)
		}
		if serr := <-done; CodeOf(serr) != CodeTOTPRequired {
			t.Fatalf("hang-up %d: host says %v", i, serr)
		}
	}
	_, _, cerr := exchange(t, srv, hb, testSrc, func(rw io.ReadWriter) error {
		return ClientHandshakeWith(rw, cb, PasswordCredential("abcdefgh"), "", ClientOptions{
			TOTP: func() (string, error) { return TOTPCode(secret, clock.now()), nil }})
	})
	if cerr != nil {
		t.Fatalf("login after hang-ups: %v", cerr)
	}
}

// TestNoCodeLeavesTheBudget: a login that proved the password and then
// gave no code costs the global budget nothing. Its charge used to stay
// spent: one address that had the password could use the budget up, and
// keep every address the host had not seen before locked out, without
// ever being locked out itself.
func TestNoCodeLeavesTheBudget(t *testing.T) {
	clock := newClock()
	st, secret := newTOTPStore(t, clock)
	srv := totpServer(st, clock)
	cb, hb := testBinding(t)
	login := func(src netip.Addr, opts ClientOptions) error {
		_, _, cerr := exchange(t, srv, hb, src, func(rw io.ReadWriter) error {
			return ClientHandshakeWith(rw, cb, PasswordCredential("abcdefgh"), "", opts)
		})
		return cerr
	}
	// More logins than the whole budget holds, with no time passing.
	for i := 0; i < 30; i++ {
		if err := login(testSrc, ClientOptions{}); CodeOf(err) != CodeTOTPRequired {
			t.Fatalf("login %d without a code: %v", i+1, err)
		}
	}
	// An address the host has never seen still gets its turn.
	code := TOTPCode(secret, clock.now())
	if err := login(netip.MustParseAddr("198.51.100.7"), ClientOptions{TOTP: func() (string, error) { return code, nil }}); err != nil {
		t.Fatalf("a first login from another address, after those: %v", err)
	}
}
