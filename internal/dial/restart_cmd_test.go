package dial

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
)

// cliRestarter is the host's restart in these tests: it never restarts
// anything.
type cliRestarter struct {
	unattended bool
	calls      atomic.Int32
}

func (r *cliRestarter) Check() error     { return nil }
func (r *cliRestarter) Unattended() bool { return r.unattended }
func (r *cliRestarter) Restart() error   { r.calls.Add(1); return nil }

var quickWait = restartWait{first: 200 * time.Millisecond, every: 100 * time.Millisecond, jitter: 20 * time.Millisecond, limit: 5 * time.Second}

func TestRestartCommandWaits(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	t.Setenv("REMOHOP_QUIET", "1")
	fake := &cliRestarter{}
	h := startHost(t, hostd.Config{Password: "restart-password", Restarter: fake, RestartDelay: 10 * time.Millisecond})
	env, out, errb := cliEnv(h.Addr().String(), "restart-password", Options{})
	start := time.Now()
	if code := restartWith(testCtx(t), env, restartLogin(env), true, quickWait); code != cli.ExitOK {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out, errb)
	}
	if took := time.Since(start); took < quickWait.first {
		t.Fatalf("back after %v, before the first login was due", took)
	}
	if !strings.Contains(out.String(), "is restarting") || !strings.Contains(out.String(), "is back") {
		t.Fatalf("stdout: %s", out)
	}
	// Not unattended: said before the restart.
	if !strings.Contains(errb.String(), "does not come back by itself") {
		t.Fatalf("no warning about a host under a user's account: %s", errb)
	}
	if strings.Contains(out.String()+errb.String(), "restart-password") {
		t.Fatal("the password was printed")
	}
	for end := time.Now().Add(5 * time.Second); fake.calls.Load() == 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if fake.calls.Load() != 1 {
		t.Fatalf("restarted %d times", fake.calls.Load())
	}
}

func TestRestartCommandNoWait(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	t.Setenv("REMOHOP_QUIET", "1")
	h := startHost(t, hostd.Config{Password: "restart-password", Restarter: &cliRestarter{unattended: true}, RestartDelay: time.Hour})
	env, out, errb := cliEnv(h.Addr().String(), "restart-password", Options{})
	logins := 0
	login := restartLogin(env)
	counted := func(ctx context.Context) (*peer.Conn, error) { logins++; return login(ctx) }
	if code := restartWith(testCtx(t), env, counted, false, quickWait); code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, errb)
	}
	if logins != 1 || strings.Contains(errb.String(), "does not come back") || strings.Contains(out.String(), "is back") {
		t.Fatalf("logins %d, stdout %q, stderr %q", logins, out, errb)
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
		Restarter: &cliRestarter{}, RestartDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h1.Run(hctx) }()
	addr := h1.Addr().String()
	env, _, errb := cliEnv(addr, "restart-password", Options{})
	login := restartLogin(env)
	if code := restartWith(testCtx(t), env, login, false, quickWait); code != cli.ExitOK {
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
		return login(ctx)
	})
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
