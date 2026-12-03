package hostd_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
)

// fakeRestarter stands in for the system's restart in every test: no test
// may ever restart the machine it runs on.
type fakeRestarter struct {
	check      error
	force      bool  // Check plans a forced restart (a locked Windows session)
	fail       error // what Restart returns
	unattended bool
	calls      atomic.Int32
	forced     atomic.Bool   // the plan Restart was given
	done       chan struct{} // closed by the first Restart
}

func newFakeRestarter() *fakeRestarter { return &fakeRestarter{done: make(chan struct{})} }

func (f *fakeRestarter) Check(context.Context) (hostd.RestartPlan, error) {
	return hostd.RestartPlan{Force: f.force}, f.check
}
func (f *fakeRestarter) Unattended() bool { return f.unattended }
func (f *fakeRestarter) Restart(_ context.Context, plan hostd.RestartPlan) error {
	f.forced.Store(plan.Force)
	if f.calls.Add(1) == 1 {
		close(f.done)
	}
	return f.fail
}

// runHost starts a host with its own lifetime: stop ends Run and returns
// once it has returned.
func runHost(t *testing.T, cfg hostd.Config) (h *hostd.Host, stop func()) {
	h, stop, _ = runHostDir(t, cfg)
	return h, stop
}

// runHostDir is runHost, also returning the host's directory.
func runHostDir(t *testing.T, cfg hostd.Config) (h *hostd.Host, stop func(), dir string) {
	t.Helper()
	cfg.Dir, cfg.Listen, cfg.Locals = t.TempDir(), "127.0.0.1:0", noLocals
	h, err := hostd.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	var stopped atomic.Bool
	stop = func() {
		if stopped.Swap(true) {
			return
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("host: %v", err)
		}
	}
	t.Cleanup(stop)
	return h, stop, cfg.Dir
}

func restartCode(err error) string {
	if e, ok := errors.AsType[*hostd.RestartError](err); ok {
		return e.Code
	}
	return ""
}

func TestRestartNeedsInput(t *testing.T) {
	fake := newFakeRestarter()
	h, dir := ownedHost(t, hostd.Config{Restarter: fake, RestartDelay: time.Millisecond})
	conn, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	set(t, hostd.FeatureSetting(perm.Input), "off")
	if _, err := hostd.QueryRestart(testCtx(t), conn); restartCode(err) != hostd.RestartNoControl {
		t.Fatalf("query with input off: %v, want %s", err, hostd.RestartNoControl)
	}
	if _, err := hostd.Restart(testCtx(t), conn, false); restartCode(err) != hostd.RestartNoControl {
		t.Fatalf("restart with input off: %v, want %s", err, hostd.RestartNoControl)
	}
	time.Sleep(50 * time.Millisecond) // well past the delay
	if n := fake.calls.Load(); n != 0 {
		t.Fatalf("restarted %d times with input off", n)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, hostd.AuditFile))
	if bytes.Contains(raw, []byte(`"restart"`)) {
		t.Fatalf("a refused restart was audited as a restart:\n%s", raw)
	}

	// The owner switches input back on: the same session may restart.
	set(t, hostd.FeatureSetting(perm.Input), "on")
	if in, err := hostd.QueryRestart(testCtx(t), conn); err != nil || !in.Supported {
		t.Fatalf("query with input on: %+v, %v", in, err)
	}
}

func TestRestartLimitedSessionRefused(t *testing.T) {
	// A session the owner admitted to view only (screen, no input).
	asked := make(chan hostd.Approval, 1)
	fake := newFakeRestarter()
	h, _ := ownedHost(t, hostd.Config{Restarter: fake, RestartDelay: time.Millisecond,
		OnApproval: func(a hostd.Approval) { asked <- a }})
	set(t, hostd.SettingAsk, "on")
	go func() { h.DecideWith((<-asked).N, true, []perm.Feature{perm.Screen}) }()
	conn, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := hostd.Restart(testCtx(t), conn, false); restartCode(err) != hostd.RestartNoControl {
		t.Fatalf("restart from a view-only session: %v, want %s", err, hostd.RestartNoControl)
	}
	if _, refused := errors.AsType[*peer.RemoteError](err); refused {
		t.Fatal("the refusal was not turned into a RestartError")
	}
	time.Sleep(50 * time.Millisecond)
	if fake.calls.Load() != 0 {
		t.Fatal("a view-only session restarted the computer")
	}
}

func TestRestartAnswersFirst(t *testing.T) {
	const delay = 1500 * time.Millisecond
	fake := newFakeRestarter()
	notices := make(chan hostd.RestartNotice, 2)
	h, _ := runHost(t, hostd.Config{Restarter: fake, RestartDelay: delay, OnRestart: func(n hostd.RestartNotice) { notices <- n }})
	conn, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	in, err := hostd.QueryRestart(testCtx(t), conn)
	if err != nil || !in.Supported || in.Unattended {
		t.Fatalf("query: %+v, %v", in, err)
	}
	asked := time.Now()
	in, err = hostd.Restart(testCtx(t), conn, false)
	answered := time.Now()
	if err != nil || !in.OK || in.DelayMS != int(delay/time.Millisecond) {
		t.Fatalf("restart: %+v, %v", in, err)
	}
	if n := fake.calls.Load(); n != 0 {
		t.Fatalf("the computer restarted before the answer arrived (%d calls, answer after %v)", n, answered.Sub(asked))
	}
	select {
	case n := <-notices:
		if n.Who == "" || n.At.Before(asked) {
			t.Fatalf("notice %+v", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no notice")
	}
	// A second request while the first is pending is busy.
	if _, err := hostd.Restart(testCtx(t), conn, false); restartCode(err) != hostd.RestartBusy {
		t.Fatalf("second restart: %v, want %s", err, hostd.RestartBusy)
	}
	select {
	case <-fake.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the restart never ran")
	}
	if since := time.Since(asked); since < delay {
		t.Fatalf("restarted %v after the request, before the %v delay", since, delay)
	}
	if n := fake.calls.Load(); n != 1 {
		t.Fatalf("restarted %d times, want 1", n)
	}
}

func TestRestartDroppedWhenHostStops(t *testing.T) {
	fake := newFakeRestarter()
	h, stop, dir := runHostDir(t, hostd.Config{Restarter: fake, RestartDelay: time.Hour})
	conn, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := hostd.Restart(testCtx(t), conn, false); err != nil {
		t.Fatal(err)
	}
	// Run returns promptly although the restart is an hour away: the
	// pending restart goes with the host, it does not outlive it.
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the host did not stop while a restart was pending")
	}
	if fake.calls.Load() != 0 {
		t.Fatal("a host that stopped restarted the computer anyway")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, hostd.AuditFile))
	if !bytes.Contains(raw, []byte(`"restart-canceled"`)) {
		t.Fatalf("the dropped restart is not in the audit log:\n%s", raw)
	}
}

func TestRestartNotPermitted(t *testing.T) {
	fake := newFakeRestarter()
	fake.unattended = true
	fake.check = &hostd.RestartError{Code: hostd.RestartNotPermitted, Message: "no shutdown privilege"}
	h, dir := ownedHost(t, hostd.Config{Restarter: fake, RestartDelay: time.Millisecond})
	conn, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	in, err := hostd.QueryRestart(testCtx(t), conn)
	if err != nil || in.Supported || !in.Unattended || in.Code != hostd.RestartNotPermitted || in.Error != "no shutdown privilege" {
		t.Fatalf("query: %+v, %v", in, err)
	}
	_, err = hostd.Restart(testCtx(t), conn, false)
	if restartCode(err) != hostd.RestartNotPermitted {
		t.Fatalf("restart: %v, want %s", err, hostd.RestartNotPermitted)
	}
	time.Sleep(50 * time.Millisecond)
	if fake.calls.Load() != 0 {
		t.Fatal("restarted although the check said no")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, hostd.AuditFile))
	if !bytes.Contains(raw, []byte(`"restart-refused"`)) || !bytes.Contains(raw, []byte(hostd.RestartNotPermitted)) {
		t.Fatalf("the refusal is not in the audit log:\n%s", raw)
	}
}

func TestRestartAudited(t *testing.T) {
	fake := newFakeRestarter()
	h, dir := ownedHost(t, hostd.Config{Restarter: fake, RestartDelay: time.Millisecond})
	conn, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := hostd.Restart(testCtx(t), conn, false); err != nil {
		t.Fatal(err)
	}
	<-fake.done
	raw, _ := os.ReadFile(filepath.Join(dir, hostd.AuditFile))
	if !bytes.Contains(raw, []byte(`"restart"`)) {
		t.Fatalf("no restart entry in the audit log:\n%s", raw)
	}
	if bytes.Contains(raw, []byte(h.Password())) {
		t.Fatal("the password is in the audit log")
	}
}

// dialPassword logs in to h with its password.
func dialPassword(t *testing.T, h *hostd.Host, dir string) *peer.Conn {
	t.Helper()
	conn, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: dir, Password: h.Password(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// A login with the temporary password does not survive the restart (the
// host makes a new one when it starts): the host says so, and whether it
// would pair the session instead. A pairing or a fixed password does.
func TestRestartRelogin(t *testing.T) {
	fake := newFakeRestarter()
	h, _ := runHost(t, hostd.Config{Restarter: fake, RestartDelay: time.Hour})
	clientDir := t.TempDir()
	conn := dialPassword(t, h, clientDir)
	in, err := hostd.QueryRestart(testCtx(t), conn)
	if err != nil || in.Relogin || !in.Pairable {
		t.Fatalf("temporary password: %+v, %v", in, err)
	}
	p, err := hostd.Pair(testCtx(t), conn, hostd.PairRequest{Name: "gateway"})
	if err != nil {
		t.Fatal(err)
	}
	paired, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: clientDir, Pairing: p, Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer paired.Close()
	if in, err := hostd.QueryRestart(testCtx(t), paired); err != nil || !in.Relogin || in.Pairable {
		t.Fatalf("pairing: %+v, %v", in, err)
	}
	if _, err := hostd.PairForRestart(testCtx(t), paired); restartCode(err) != hostd.RestartUnsupported {
		t.Fatalf("a restart pairing for a login that lasts: %v", err)
	}

	noPair, _ := runHost(t, hostd.Config{Restarter: newFakeRestarter(), NoPairing: true})
	if in, err := hostd.QueryRestart(testCtx(t), dialPassword(t, noPair, t.TempDir())); err != nil || in.Relogin || in.Pairable {
		t.Fatalf("temporary password, no pairing: %+v, %v", in, err)
	}
	fixed, _ := runHost(t, hostd.Config{Restarter: newFakeRestarter(), Password: "a fixed password for restarts"})
	if in, err := hostd.QueryRestart(testCtx(t), dialPassword(t, fixed, t.TempDir())); err != nil || !in.Relogin {
		t.Fatalf("fixed password: %+v, %v", in, err)
	}
}

// A restart that would close applications without saving needs the
// controller's consent, given after it saw the query say so.
func TestRestartForceNeedsConsent(t *testing.T) {
	fake := newFakeRestarter()
	fake.force = true
	h, _ := runHost(t, hostd.Config{Restarter: fake, RestartDelay: 10 * time.Millisecond})
	conn := dialPassword(t, h, t.TempDir())
	if in, err := hostd.QueryRestart(testCtx(t), conn); err != nil || !in.Force {
		t.Fatalf("query: %+v, %v", in, err)
	}
	if _, err := hostd.Restart(testCtx(t), conn, false); restartCode(err) != hostd.RestartChanged {
		t.Fatalf("forced restart without consent: %v, want %s", err, hostd.RestartChanged)
	}
	if in, err := hostd.Restart(testCtx(t), conn, true); err != nil || !in.Force {
		t.Fatalf("forced restart with consent: %+v, %v", in, err)
	}
	<-fake.done
	if !fake.forced.Load() {
		t.Fatal("the confirmed forced plan did not reach the restarter")
	}
}

// The boot ID is the same in the restart's answer and in the ping a
// controller makes when it logs in again; a restart that failed after the
// answer is told there, with its ID and reason.
func TestRestartBootAndOutcome(t *testing.T) {
	fake := newFakeRestarter()
	fake.fail = &hostd.RestartError{Code: hostd.RestartNotPermitted, Hint: hostd.HintPolkit, Message: "polkit says no"}
	h, _ := runHost(t, hostd.Config{Restarter: fake, RestartDelay: 10 * time.Millisecond})
	conn := dialPassword(t, h, t.TempDir())
	before, err := hostd.Ping(testCtx(t), conn, hostd.PingOptions{Count: 1})
	if err != nil || before.Info.Boot == "" || before.Info.Restart != nil {
		t.Fatalf("ping before: %+v, %v", before, err)
	}
	in, err := hostd.Restart(testCtx(t), conn, false)
	if err != nil || in.Boot != before.Info.Boot || in.ID == "" {
		t.Fatalf("restart: %+v, %v (boot before %q)", in, err, before.Info.Boot)
	}
	<-fake.done
	var after *hostd.PingResult
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if after, err = hostd.Ping(testCtx(t), conn, hostd.PingOptions{Count: 1}); err == nil && after.Info.Restart != nil {
			break
		}
	}
	o := after.Info.Restart
	if o == nil || o.ID != in.ID || o.Code != hostd.RestartNotPermitted || o.Hint != hostd.HintPolkit || o.Error != "polkit says no" {
		t.Fatalf("outcome: %+v", o)
	}
	if after.Info.Boot != before.Info.Boot {
		t.Fatal("the boot ID changed without a restart")
	}
}

// A restart pairing: it lets the client that had the host restart log in
// once after the restart, with its own key, within its life; it is never a
// paired device; the session it opens cannot pair nor get another one;
// both ends are audited.
func TestRestartPairing(t *testing.T) {
	h, _, dir := runHostDir(t, hostd.Config{Restarter: newFakeRestarter(), RestartDelay: time.Hour})
	clientDir := t.TempDir()
	conn := dialPassword(t, h, clientDir)
	p, err := hostd.PairForRestart(testCtx(t), conn)
	if err != nil {
		t.Fatal(err)
	}
	store := auth.OpenTokenStore(filepath.Join(dir, auth.TokensFile))
	if toks, err := store.List(); err != nil || len(toks) != 0 {
		t.Fatalf("the restart pairing is listed as a paired device: %+v, %v", toks, err)
	}
	// Another client key cannot use it.
	if _, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: t.TempDir(), Pairing: p, Locals: noLocals}); err == nil {
		t.Fatal("another client logged in with the restart pairing")
	}
	back, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: clientDir, Pairing: p, Locals: noLocals})
	if err != nil {
		t.Fatalf("logging in with the restart pairing: %v", err)
	}
	defer back.Close()
	// Once only.
	if _, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: clientDir, Pairing: p, Locals: noLocals}); err == nil {
		t.Fatalf("a second login with the restart pairing: %v", err)
	}
	// The session it opened lives on (the revocation check must not end
	// it for its token being gone) ...
	time.Sleep(50 * time.Millisecond)
	select {
	case <-back.Done():
		t.Fatal("the session of a used restart pairing was closed")
	default:
	}
	// ... and cannot turn it into lasting access, nor chain another.
	if _, err := hostd.Pair(testCtx(t), back, hostd.PairRequest{Name: "x"}); err == nil {
		t.Fatal("a login with a restart pairing paired")
	}
	if in, err := hostd.QueryRestart(testCtx(t), back); err != nil || in.Relogin || in.Pairable {
		t.Fatalf("query on a restart pairing's session: %+v, %v", in, err)
	}
	if _, err := hostd.PairForRestart(testCtx(t), back); err == nil {
		t.Fatal("a login with a restart pairing got another one")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, hostd.AuditFile))
	for _, ev := range []string{`"restart-pairing-created"`, `"restart-pairing-used"`} {
		if !bytes.Contains(raw, []byte(ev)) {
			t.Errorf("no %s in the audit log", ev)
		}
	}
	if bytes.Contains(raw, p.Token) {
		t.Fatal("the restart pairing's secret is in the audit log")
	}
}

// A restart pairing that expired while the host was down goes when the
// host starts.
func TestRestartPairingExpiresAtStart(t *testing.T) {
	dir := t.TempDir()
	store := auth.OpenTokenStore(filepath.Join(dir, auth.TokensFile))
	key := make([]byte, 32)
	if _, err := store.MintRestart(key, 30*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, auth.TokensFile)); !bytes.Contains(raw, []byte(`"restart": true`)) {
		t.Fatalf("no restart pairing stored:\n%s", raw)
	}
	time.Sleep(60 * time.Millisecond)
	h, err := hostd.New(hostd.Config{Dir: dir, Listen: "127.0.0.1:0", Locals: noLocals, Restarter: newFakeRestarter()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.Run(ctx) // returns at once; closes the socket
	if raw, _ := os.ReadFile(filepath.Join(dir, auth.TokensFile)); bytes.Contains(raw, []byte(`"restart"`)) {
		t.Fatalf("an expired restart pairing survived the host's start:\n%s", raw)
	}
}
