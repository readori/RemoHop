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

	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
)

// fakeRestarter stands in for the system's restart in every test: no test
// may ever restart the machine it runs on.
type fakeRestarter struct {
	check      error
	unattended bool
	calls      atomic.Int32
	done       chan struct{} // closed by the first Restart
}

func newFakeRestarter() *fakeRestarter { return &fakeRestarter{done: make(chan struct{})} }

func (f *fakeRestarter) Check() error     { return f.check }
func (f *fakeRestarter) Unattended() bool { return f.unattended }
func (f *fakeRestarter) Restart() error {
	if f.calls.Add(1) == 1 {
		close(f.done)
	}
	return nil
}

// runHost starts a host with its own lifetime: stop ends Run and returns
// once it has returned.
func runHost(t *testing.T, cfg hostd.Config) (h *hostd.Host, stop func()) {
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
	return h, stop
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
	if _, err := hostd.Restart(testCtx(t), conn); restartCode(err) != hostd.RestartNoControl {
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
	if _, err := hostd.Restart(testCtx(t), conn); restartCode(err) != hostd.RestartNoControl {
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
	in, err = hostd.Restart(testCtx(t), conn)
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
	if _, err := hostd.Restart(testCtx(t), conn); restartCode(err) != hostd.RestartBusy {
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
	h, stop := runHost(t, hostd.Config{Restarter: fake, RestartDelay: time.Hour})
	conn, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := hostd.Restart(testCtx(t), conn); err != nil {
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
	_, err = hostd.Restart(testCtx(t), conn)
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
	if _, err := hostd.Restart(testCtx(t), conn); err != nil {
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
