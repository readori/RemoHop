package hostd_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/quic-go"
)

// The two-step check end to end (docs/design/host-totp.md): set up with
// `remohop config totp on`, asked of password logins only, wrong and reused
// codes refused, off again with `totp off`; and neither the secret nor a
// code ever reaches a log.
func TestTOTPLogins(t *testing.T) {
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h, dir := ownedHost(t, hostd.Config{Logger: logger})
	pw := h.Password()
	secret := bytes.Repeat([]byte{0x5a, 0x17, 0xc3, 0x88}, 5)
	now := func() time.Time { return time.Now() }
	code := func(d time.Duration) string { return auth.TOTPCode(secret, now().Add(d)) }
	var used []string // codes that were typed, for the log scan
	var output strings.Builder

	// Off by default: a password is enough.
	if h.Status().TOTP {
		t.Fatal("two-step check on by default")
	}
	if c, err := dialHost(t, h, pw); err != nil {
		t.Fatalf("password login with the check off: %v", err)
	} else {
		c.Close()
	}

	// Setting it up needs a terminal.
	if c, out, errs := runCmd("config", "", "totp", "on"); c == 0 || !strings.Contains(errs, "terminal") {
		t.Fatalf("totp on without a terminal: %d %q %q", c, out, errs)
	}
	// Nor does it print the secret into a file or a pipe, unless asked.
	restore := hostd.SetTOTPSetupHooks(secret, false)
	if c, out, errs := runCmd("config", code(0)+"\n", "totp", "on"); c == 0 || !strings.Contains(errs, "--print-secret") || strings.Contains(out, "otpauth") {
		t.Fatalf("totp on into a pipe: %d %q %q", c, out, errs)
	}
	restore()
	restore = hostd.SetTOTPSetupHooks(secret, true)
	defer restore()
	// Three wrong codes leave it off.
	if c, out, errs := runCmd("config", "000001\n000002\n000003\n", "totp", "on"); c == 0 || !strings.Contains(errs, "stays off") {
		t.Fatalf("setup with wrong codes: %d %q %q", c, out, errs)
	}
	if h.Status().TOTP {
		t.Fatal("on after a failed setup")
	}
	c, out, errs := runCmd("config", code(0)+"\n", "totp", "on")
	if c != 0 || !strings.Contains(out, "otpauth://totp/RemoHop:") || !strings.Contains(out, "totp: on") {
		t.Fatalf("setup: %d %q %q", c, out, errs)
	}
	// The text first, the QR code last before the prompt (so that they are
	// on screen together): nothing but the code between the first QR line
	// and the end of what was printed before the code was typed.
	q, u := strings.Index(out, "\x1b[30;107m"), strings.Index(out, "otpauth://")
	if q < 0 || u > q {
		t.Fatalf("the QR code is not after the text: %q", out)
	}
	before, _, _ := strings.Cut(out[q:], "totp: on")
	for _, line := range strings.Split(strings.TrimSuffix(before, "\n"), "\n") {
		if !strings.HasPrefix(line, "\x1b[30;107m") || !strings.HasSuffix(line, "\x1b[0m") {
			t.Fatalf("text between the QR code and the prompt: %q", line)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, auth.TOTPFile)); err != nil || (fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Fatalf("secret file: %v %v", fi, err)
	}
	if !h.Status().TOTP {
		t.Fatal("status says off after setup")
	}
	// Status and a second `on` never show the secret again.
	for _, args := range [][]string{{"totp", "status"}, {"totp", "on"}} {
		c, out, errs := runCmd("config", "", args...)
		output.WriteString(out + errs)
		if c != 0 || !strings.Contains(out, "on") {
			t.Fatalf("%v: %d %q %q", args, c, out, errs)
		}
	}

	opts := func() dial.Options {
		return dial.Options{Dir: t.TempDir(), Password: pw, Locals: noLocals, Logger: logger}
	}
	try := func(ctx context.Context, o dial.Options) (*peer.Conn, error) {
		return dial.Dial(ctx, h.Addr().String(), o)
	}

	// A code that is not one is refused before anything is dialled.
	o0 := opts()
	o0.TOTPCode = "12345"
	if _, err := try(testCtx(t), o0); !errors.Is(err, dial.ErrBadTOTPCode) || !strings.Contains(err.Error(), "--totp") {
		t.Fatalf("malformed --totp: %v", err)
	}
	// Three typos at the prompt end with the same clear error, and no code
	// reaches the host.
	o0 = opts()
	typos := 0
	o0.TOTP = func(context.Context, dial.TOTPRequest) (string, error) { typos++; return "12a456", nil }
	if _, err := try(testCtx(t), o0); !errors.Is(err, dial.ErrBadTOTPCode) || typos != 3 {
		t.Fatalf("three typos: %v (asked %d times)", err, typos)
	}
	// Nobody to ask: refused, and the error says what to do.
	if _, err := try(testCtx(t), opts()); auth.CodeOf(err) != auth.CodeTOTPRequired || !strings.Contains(err.Error(), "--totp") {
		t.Fatalf("no code: %v", err)
	}
	// A wrong code given up front.
	o := opts()
	o.TOTPCode = "000000"
	if o.TOTPCode == code(0) || o.TOTPCode == code(-30*time.Second) || o.TOTPCode == code(30*time.Second) {
		o.TOTPCode = "999999"
	}
	used = append(used, o.TOTPCode)
	if _, err := try(testCtx(t), o); auth.CodeOf(err) != auth.CodeTOTPFailed {
		t.Fatalf("wrong code: %v", err)
	}
	// A prompt is asked again after a wrong code, and the same password
	// goes in with the next.
	var asked []dial.TOTPRequest
	o = opts()
	o.TOTP = func(_ context.Context, req dial.TOTPRequest) (string, error) {
		asked = append(asked, req)
		if len(asked) == 1 {
			return "12 34 5", nil // not even a code
		}
		used = append(used, code(0))
		return code(0), nil
	}
	conn, err := try(testCtx(t), o)
	if err != nil || len(asked) != 2 || asked[1].Reason == "" {
		t.Fatalf("prompted login: %v, asked %+v", err, asked)
	}
	// Pair on that session: the pairing logs in without a code.
	pairing, err := hostd.Pair(testCtx(t), conn, hostd.PairRequest{Name: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	clientDir := o.Dir // the identity the pairing was issued to
	if err := dial.SavePairing(dial.InfoOf(conn), pairing, "", clientDir); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	po := dial.Options{Dir: clientDir, Locals: noLocals, Logger: logger,
		TOTP: func(context.Context, dial.TOTPRequest) (string, error) {
			t.Error("pairing asked for a code")
			return "", nil
		}}
	if conn, err := try(testCtx(t), po); err != nil {
		t.Fatalf("paired login: %v", err)
	} else if dial.InfoOf(conn).Auth != auth.KindToken {
		t.Fatalf("paired login used %s", dial.InfoOf(conn).Auth)
	} else {
		conn.Close()
	}
	// The prompt on the dial's context (how the web console answers).
	var ctxAsked atomic.Int32
	next := code(30 * time.Second)
	used = append(used, next)
	ctx := dial.WithTOTPPrompt(testCtx(t), func(context.Context, dial.TOTPRequest) (string, error) {
		ctxAsked.Add(1)
		return next, nil
	})
	if conn, err := try(ctx, opts()); err != nil || ctxAsked.Load() != 1 {
		t.Fatalf("context prompt: %v (asked %d)", err, ctxAsked.Load())
	} else {
		conn.Close()
	}
	// The same code again is refused.
	o = opts()
	o.TOTPCode = next
	if _, err := try(testCtx(t), o); auth.CodeOf(err) != auth.CodeTOTPFailed {
		t.Fatalf("replayed code: %v", err)
	}

	// Off: the password alone works again, and nothing is left.
	if c, out, errs := runCmd("config", "", "totp", "off"); c != 0 || !strings.Contains(out, "off") {
		t.Fatalf("totp off: %d %q %q", c, out, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, auth.TOTPFile)); !os.IsNotExist(err) {
		t.Fatalf("secret file after off: %v", err)
	}
	if c, err := dialHost(t, h, pw); err != nil {
		t.Fatalf("password login after off: %v", err)
	} else {
		c.Close()
	}

	// Nothing logged the secret or a code: not the host's log, not the
	// client's, not the audit log, not what status printed.
	audit, _ := os.ReadFile(filepath.Join(dir, hostd.AuditFile))
	refused, _ := os.ReadFile(filepath.Join(dir, hostd.AuditRefusedFile))
	all := logs.String() + string(audit) + string(refused) + output.String()
	// The audit says a code was given, and that wrong ones were refused.
	if !strings.Contains(string(audit), `"totp":"yes"`) {
		t.Fatalf("no login with a code in the audit log:\n%s", audit)
	}
	if !strings.Contains(string(refused), "totp_failed") {
		t.Fatalf("no refused code in the audit log:\n%s", refused)
	}
	if !strings.Contains(logs.String(), "totp_") {
		t.Fatalf("the refusals were not logged at all:\n%s", logs.String())
	}
	b32 := auth.EncodeTOTPSecret(secret)
	for _, s := range []string{b32, strings.ToLower(b32), b32[:16], string(secret)} {
		if strings.Contains(all, s) {
			t.Fatalf("the secret is in the logs:\n%s", all)
		}
	}
	for _, c := range used {
		if regexp.MustCompile(`(^|[^0-9])` + c + `([^0-9]|$)`).MatchString(all) {
			t.Fatalf("code %s is in the logs:\n%s", c, all)
		}
	}
}

// A client from before the two-step check learns why it cannot log in.
func TestTOTPOldClientRefusedClearly(t *testing.T) {
	h, dir := ownedHost(t, hostd.Config{})
	secret, _ := auth.NewTOTPSecret()
	if err := auth.OpenTOTPStore(dir).Enable(secret); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := rawOldLogin(t, h, h.Password())
	if auth.CodeOf(err) != auth.CodeBadVersion || !strings.Contains(err.Error(), "update RemoHop") {
		t.Fatalf("old client: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the refusal took %v", d)
	}
}

// rawOldLogin speaks the hello of a client from before the two-step check
// (no totp field) and returns the refusal as such a client reports it.
func rawOldLogin(t *testing.T, h *hostd.Host, pw string) (*quic.Conn, error) {
	t.Helper()
	id, err := auth.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	conf, _ := id.ClientTLS(peer.ALPN, nil)
	q, err := quic.DialAddr(testCtx(t), h.Addr().String(), conf, peer.QUICConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.CloseWithError(0, "") })
	st, err := q.OpenStreamSync(testCtx(t))
	if err != nil {
		return q, err
	}
	st.SetDeadline(time.Now().Add(10 * time.Second))
	// The host refuses before it looks at msg_a.
	body, _ := json.Marshal(map[string]any{"v": auth.Version, "cred": "password", "msg_a": make([]byte, 32)})
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	if _, err := st.Write(append(frame, body...)); err != nil {
		return q, err
	}
	var hdr [4]byte
	if _, err := io.ReadFull(st, hdr[:]); err != nil {
		return q, err
	}
	rep := make([]byte, binary.BigEndian.Uint32(hdr[:]))
	if _, err := io.ReadFull(st, rep); err != nil {
		return q, err
	}
	var r struct {
		OK     bool      `json:"ok"`
		Code   auth.Code `json:"code"`
		Detail string    `json:"detail"`
	}
	if err := json.Unmarshal(rep, &r); err != nil || r.OK {
		t.Fatalf("reply %s: %v", rep, err)
	}
	return q, &auth.Error{Code: r.Code, Detail: r.Detail}
}

// Connections refused for not knowing the two-step check wait a moment for
// their client to read why, but neither hold login slots while they wait
// nor wait in unbounded numbers: a flood of them (they cost nothing to
// send) from one address does not keep real logins out.
func TestTOTPOldClientsDoNotHoldSlots(t *testing.T) {
	h, dir := ownedHost(t, hostd.Config{})
	secret, _ := auth.NewTOTPSecret()
	if err := auth.OpenTOTPStore(dir).Enable(secret); err != nil {
		t.Fatal(err)
	}
	// More than a source's share of active password logins (32), all
	// refused and none hanging up.
	const n = 40
	errs := make(chan error, n)
	for range n {
		go func() {
			_, err := rawOldLogin(t, h, h.Password())
			errs <- err
		}()
	}
	refused := 0
	for range n {
		if err := <-errs; auth.CodeOf(err) == auth.CodeBadVersion {
			refused++
		}
	}
	if refused == 0 {
		t.Fatal("no old client was refused for its version")
	}
	// The real login gets in at once.
	o := dial.Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals, TOTPCode: auth.TOTPCode(secret, time.Now())}
	c, err := dial.Dial(testCtx(t), h.Addr().String(), o)
	if err != nil {
		t.Fatalf("a real login while old clients linger: %v", err)
	}
	c.Close()
}

// Ctrl+C (which cancels the command's context) at the setup's code prompt
// ends it at once, with the check still off and no secret left behind;
// Ctrl+D (end of input) does too.
func TestTOTPSetupInterrupted(t *testing.T) {
	_, dir := ownedHost(t, hostd.Config{})
	secret := bytes.Repeat([]byte{0x42}, 20)
	defer hostd.SetTOTPSetupHooks(secret, true)()
	pr, pw := io.Pipe() // a terminal nobody types into
	defer pw.Close()
	ctx, cancel := context.WithCancel(context.Background())
	var out, errb syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- cli.Lookup("config").Run(ctx, &cli.Env{Stdin: pr, Stdout: &out, Stderr: &errb}, []string{"totp", "on"})
	}()
	for end := time.Now().Add(5 * time.Second); !strings.Contains(errb.String(), "Code from the app"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no prompt: %q", errb.String())
		}
	}
	cancel()
	select {
	case code := <-done:
		if code == 0 || !strings.Contains(errb.String(), "canceled; the check stays off") {
			t.Fatalf("interrupted setup: %d %q", code, errb.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the prompt ignored the interrupt")
	}
	if _, err := os.Stat(filepath.Join(dir, auth.TOTPFile)); !os.IsNotExist(err) {
		t.Fatalf("a secret was left behind: %v", err)
	}
	// End of input.
	if c, _, errs := runCmd("config", "", "totp", "on"); c == 0 || !strings.Contains(errs, "no code given") {
		t.Fatalf("setup at end of input: %d %q", c, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, auth.TOTPFile)); !os.IsNotExist(err) {
		t.Fatalf("a secret was left behind: %v", err)
	}
}
