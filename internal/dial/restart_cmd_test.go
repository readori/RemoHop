package dial

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
)

// cliRestarter is the host's restart in these tests: it never restarts
// anything. restarted, if set, is called in its place (the test stands in
// a new host for the restarted one).
type cliRestarter struct {
	unattended bool
	fail       error
	calls      atomic.Int32
	restarted  func()
}

func (r *cliRestarter) Check(context.Context) (hostd.RestartPlan, error) {
	return hostd.RestartPlan{}, nil
}
func (r *cliRestarter) Unattended() bool { return r.unattended }
func (r *cliRestarter) Restart(context.Context, hostd.RestartPlan) error {
	r.calls.Add(1)
	if r.restarted != nil {
		go r.restarted()
	}
	return r.fail
}

var quickWait = restartWait{first: 400 * time.Millisecond, every: 100 * time.Millisecond, jitter: 20 * time.Millisecond, limit: 5 * time.Second}

// restartingHost runs a host whose "restart" replaces it, at the same
// address and with the same directory (identity, pairings), by a host of
// a new boot: as a computer that restarted and came back.
type restartingHost struct {
	t      *testing.T
	dir    string
	addr   string
	fake   *cliRestarter
	first  *hostd.Host
	stop   func()
	second chan *hostd.Host
}

func newRestartingHost(t *testing.T, cfg hostd.Config) *restartingHost {
	t.Helper()
	rh := &restartingHost{t: t, dir: t.TempDir(), fake: &cliRestarter{unattended: true}, second: make(chan *hostd.Host, 1)}
	cfg.Dir, cfg.Listen, cfg.Locals, cfg.Restarter, cfg.RestartDelay, cfg.BootID = rh.dir, "127.0.0.1:0", noLocals, rh.fake, 10*time.Millisecond, "boot-1"
	h, err := hostd.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	rh.addr, rh.first = h.Addr().String(), h
	var stopped atomic.Bool
	rh.stop = func() {
		if !stopped.Swap(true) {
			cancel()
			<-done
		}
	}
	t.Cleanup(rh.stop)
	rh.fake.restarted = func() {
		rh.stop()
		pc, err := net.ListenPacket("udp", rh.addr)
		if err != nil {
			close(rh.second)
			return
		}
		cfg2 := cfg
		cfg2.Listen, cfg2.PacketConn, cfg2.BootID, cfg2.Restarter = "", pc, "boot-2", &cliRestarter{unattended: true}
		h2, err := hostd.New(cfg2)
		if err != nil {
			close(rh.second)
			return
		}
		ctx2, cancel2 := context.WithCancel(context.Background())
		done2 := make(chan error, 1)
		go func() { done2 <- h2.Run(ctx2) }()
		rh.second <- h2
		t.Cleanup(func() { cancel2(); <-done2 })
	}
	return rh
}

// The host restarts with a new temporary password: this run paired with
// it (in memory) before the restart, and logs in again with the pairing;
// "back" is the new boot.
func TestRestartCommandWaits(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	t.Setenv("REMOHOP_QUIET", "1")
	rh := newRestartingHost(t, hostd.Config{})
	h1pw := firstPassword(t, rh)
	env, out, errb := cliEnv(rh.addr, h1pw, Options{})
	start := time.Now()
	if code := restartWith(testCtx(t), env, newRelogin(env), restartOpts{wait: true}, quickWait); code != cli.ExitOK {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out, errb)
	}
	if took := time.Since(start); took < quickWait.first {
		t.Fatalf("back after %v, before the first login was due", took)
	}
	if !strings.Contains(out.String(), "is restarting") || !strings.Contains(out.String(), "is back") {
		t.Fatalf("stdout: %s", out)
	}
	if strings.Contains(out.String()+errb.String(), h1pw) {
		t.Fatal("the password was printed")
	}
	if rh.fake.calls.Load() != 1 {
		t.Fatalf("restarted %d times", rh.fake.calls.Load())
	}
}

// firstPassword is the first host's temporary password.
func firstPassword(t *testing.T, rh *restartingHost) string { return rh.first.Password() }

// Without pairing, the temporary password goes with the restart: the
// command warns and asks before, and says so plainly when the host is
// back with a new one.
func TestRestartCommandNewPassword(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	t.Setenv("REMOHOP_QUIET", "1")
	rh := newRestartingHost(t, hostd.Config{NoPairing: true})
	env, _, errb := cliEnv(rh.addr, firstPassword(t, rh), Options{})
	asked := ""
	o := restartOpts{wait: true, confirm: func(q string) bool { asked = q; return true }}
	code := restartWith(testCtx(t), env, newRelogin(env), o, quickWait)
	if code != cli.ExitError || !strings.Contains(errb.String(), "temporary password") || !strings.Contains(errb.String(), "new password") {
		t.Fatalf("exit %d: %s", code, errb)
	}
	if asked == "" {
		t.Fatal("not asked before restarting with a password that will change")
	}
}

// A host that answers on the same boot has not restarted: the wait goes
// on, and a failure the host reports for this restart ends it with the
// host's reason.
func TestRestartCommandSameBoot(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	t.Setenv("REMOHOP_QUIET", "1")
	fake := &cliRestarter{unattended: true}
	h := startHost(t, hostd.Config{Password: "restart-password", Restarter: fake, RestartDelay: 10 * time.Millisecond})
	env, _, errb := cliEnv(h.Addr().String(), "restart-password", Options{})
	short := quickWait
	short.limit = time.Second
	if code := restartWith(testCtx(t), env, newRelogin(env), restartOpts{wait: true}, short); code != cli.ExitError ||
		!strings.Contains(errb.String(), "has not restarted") {
		t.Fatalf("same boot: exit %d: %s", code, errb)
	}

	failing := &cliRestarter{unattended: true, fail: &hostd.RestartError{Code: hostd.RestartNotPermitted, Message: "polkit says no", Hint: hostd.HintPolkit}}
	h2 := startHost(t, hostd.Config{Password: "restart-password", Restarter: failing, RestartDelay: 10 * time.Millisecond})
	env, _, errb = cliEnv(h2.Addr().String(), "restart-password", Options{})
	start := time.Now()
	if code := restartWith(testCtx(t), env, newRelogin(env), restartOpts{wait: true}, quickWait); code != cli.ExitError ||
		!strings.Contains(errb.String(), "polkit says no") {
		t.Fatalf("failed restart: exit %d: %s", code, errb)
	}
	if took := time.Since(start); took > quickWait.limit/2 {
		t.Fatalf("a failed restart was waited for %v", took)
	}
}

// A host under a user's account (not unattended) is restarted only with
// the user's consent: asked on a terminal, --yes without one.
func TestRestartCommandConfirm(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	t.Setenv("REMOHOP_QUIET", "1")
	fake := &cliRestarter{}
	h := startHost(t, hostd.Config{Password: "restart-password", Restarter: fake, RestartDelay: time.Hour})
	env, _, errb := cliEnv(h.Addr().String(), "restart-password", Options{})
	if code := restartWith(testCtx(t), env, newRelogin(env), restartOpts{}, quickWait); code != cli.ExitUsage || !strings.Contains(errb.String(), "--yes") {
		t.Fatalf("no terminal, no --yes: exit %d: %s", code, errb)
	}
	if !strings.Contains(errb.String(), "does not come back by itself") {
		t.Fatalf("no warning about a host under a user's account: %s", errb)
	}
	no := restartOpts{confirm: func(string) bool { return false }}
	if code := restartWith(testCtx(t), env, newRelogin(env), no, quickWait); code != cli.ExitError {
		t.Fatalf("answered no: exit %d", code)
	}
	if fake.calls.Load() != 0 {
		t.Fatal("restarted without consent")
	}
	env, out, errb := cliEnv(h.Addr().String(), "restart-password", Options{})
	if code := restartWith(testCtx(t), env, newRelogin(env), restartOpts{yes: true}, quickWait); code != cli.ExitOK || !strings.Contains(out.String(), "is restarting") {
		t.Fatalf("--yes: exit %d: %s", code, errb)
	}
}

// The host comes back with another identity at the same address: that is
// the usual host-key failure, not "back", and no more logins follow.
func TestRestartCommandHostKeyChanged(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	t.Setenv("REMOHOP_QUIET", "1")
	hctx, stopHost := context.WithCancel(context.Background())
	defer stopHost()
	h1, err := hostd.New(hostd.Config{Dir: t.TempDir(), Listen: "127.0.0.1:0", Password: "restart-password", Locals: noLocals,
		Restarter: &cliRestarter{unattended: true}, RestartDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h1.Run(hctx) }()
	addr := h1.Addr().String()
	env, _, errb := cliEnv(addr, "restart-password", Options{})
	rl := newRelogin(env)
	if code := restartWith(testCtx(t), env, rl, restartOpts{}, quickWait); code != cli.ExitOK {
		t.Fatalf("restart: %d %s", code, errb)
	}
	// The computer "restarts", and another machine answers at its address.
	stopHost()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Skipf("cannot rebind %s: %v", addr, err)
	}
	startHost(t, hostd.Config{PacketConn: pc, Password: "restart-password", Restarter: &cliRestarter{}})
	logins := 0
	_, err = waitBack(testCtx(t), time.Now(), quickWait, func(ctx context.Context) (*peer.Conn, error) {
		logins++
		return rl.login(ctx)
	}, func(context.Context, *peer.Conn) (bool, error) { return true, nil })
	if !restartFinal(err) || !errors.Is(err, ErrHostKeyChanged) || logins != 1 {
		t.Fatalf("a host with another key: %v after %d logins", err, logins)
	}
}

func TestRestartCommandUsage(t *testing.T) {
	env, _, errb := cliEnv("", "", Options{})
	if code := runRestartLocal(testCtx(t), env, nil); code != cli.ExitUsage {
		t.Fatalf("no target: %d %s", code, errb)
	}
	if code := runRestart(testCtx(t), env, []string{"extra"}); code != cli.ExitUsage {
		t.Fatalf("extra argument: %d", code)
	}
}

// The last login before the limit may start just before it and be cut
// short by it. That must not hide what the attempts before it found: the
// host kept answering as it was (it failed this way under load in CI).
func TestWaitBackLastAttemptCutShort(t *testing.T) {
	sched := restartWait{first: 10 * time.Millisecond, every: 10 * time.Millisecond, limit: 200 * time.Millisecond}
	asked := time.Now()
	deadline := asked.Add(sched.limit)
	login := func(ctx context.Context) (*peer.Conn, error) {
		if time.Until(deadline) < 40*time.Millisecond {
			<-ctx.Done() // the attempt the limit cuts short
			return nil, fmt.Errorf("login failed: %w", ctx.Err())
		}
		a, _ := peertest.Pair(t)
		return a, nil
	}
	same := func(context.Context, *peer.Conn) (bool, error) { return false, nil }
	_, err := waitBack(context.Background(), asked, sched, login, same)
	if !errors.Is(err, errRestartTimeout) || !strings.Contains(err.Error(), errNotRestarted.Error()) {
		t.Fatalf("err = %v, want a timeout that says the host has not restarted", err)
	}
}
