package dial

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/bg"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
)

// asCLI makes the test binary run as `remohop`, so that the tests below
// start real processes.
const asCLI = "DIALTEST_AS_REMOHOP"

func TestMain(m *testing.M) {
	if os.Getenv(asCLI) != "" {
		os.Exit(cli.Main(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// holdService runs until its stream ends, and counts.
const holdService = "dialtest-hold"

var holding atomic.Int32

func init() {
	perm.Register(holdService, perm.Shell)
	peer.Handle(holdService, func(_ context.Context, _ *peer.Conn, s peer.Stream, _ json.RawMessage) error {
		holding.Add(1)
		defer holding.Add(-1)
		_, err := io.Copy(io.Discard, s)
		if err == nil {
			<-s.Context().Done()
		}
		return err
	})
}

// sharedSetup is a host this machine is paired with, dialled by address,
// and a settings folder of its own.
type sharedSetup struct {
	t      *testing.T
	dir    string
	host   *hostd.Host
	target string
}

func newSharedSetup(t *testing.T) *sharedSetup {
	t.Helper()
	// Not t.TempDir(): the path of a Unix socket is at most some hundred
	// bytes long.
	dir, err := os.MkdirTemp("", "rh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("REMOHOP_CONFIG_DIR", dir)
	host := startHost(t, hostd.Config{})
	s := &sharedSetup{t: t, dir: dir, host: host, target: host.Addr().String()}
	conn, err := Dial(testCtx(t), s.target, Options{Password: host.Password()})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	p, err := hostd.Pair(testCtx(t), conn, hostd.PairRequest{Name: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	if err := SavePairing(InfoOf(conn), p, "lab", ""); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	s.sessions(0)
	return s
}

// inProcess runs the background process as a goroutine, and counts how
// often it is started.
func (s *sharedSetup) inProcess() *atomic.Int32 {
	s.t.Helper()
	var n atomic.Int32
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	old, oldCheck := startShared, sharedCheck
	sharedCheck = 20 * time.Millisecond
	startShared = func(sh shared) error {
		n.Add(1)
		wg.Go(func() {
			log := slog.New(slog.NewTextHandler(s.t.Output(), nil))
			if err := serveShared(ctx, sh, Options{Logger: log}, log); err != nil {
				s.t.Errorf("shared connection: %v", err)
			}
		})
		return nil
	}
	s.t.Cleanup(func() {
		cancel()
		wg.Wait()
		startShared, sharedCheck = old, oldCheck
	})
	return &n
}

// command is what a command gets to run on.
func (s *sharedSetup) command(name string) (*peer.Conn, error) {
	env := &cli.Env{Target: "lab", Command: name, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}
	return dialCommand(testCtx(s.t), env, Options{})
}

func (s *sharedSetup) run(name string) {
	s.t.Helper()
	conn, err := s.command(name)
	if err != nil {
		s.t.Fatal(err)
	}
	defer conn.Close()
	echo(s.t, conn)
	if in := InfoOf(conn); in == nil || in.Target != s.target || in.Auth != auth.KindToken || in.Path == "" {
		s.t.Errorf("the session's description: %+v", in)
	}
}

// sessions waits until the host has n sessions.
func (s *sharedSetup) sessions(n int) {
	s.t.Helper()
	if !waitUntil(10*time.Second, func() bool { return len(s.host.Sessions()) == n }) {
		s.t.Fatalf("the host has %d sessions, want %d", len(s.host.Sessions()), n)
	}
}

func (s *sharedSetup) kept() []bg.Info {
	s.t.Helper()
	l, err := bg.List()
	if err != nil {
		s.t.Fatal(err)
	}
	return l
}

// The commands after the first share one session, one after the other and at
// the same time, and it stays when they are done.
func TestSharedConnection(t *testing.T) {
	s := newSharedSetup(t)
	started := s.inProcess()
	s.run("shell")
	s.sessions(0) // a single command leaves nothing behind
	if n := started.Load(); n != 0 {
		t.Fatalf("a single command started %d background processes", n)
	}
	s.run("shell")
	s.sessions(1)
	id := s.host.Sessions()[0].ID()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { s.run("shell") })
	}
	wg.Wait()
	s.run("cp")
	s.sessions(1)
	if got := s.host.Sessions()[0].ID(); got != id {
		t.Errorf("session %d in place of %d: the connection was not kept", got, id)
	}
	if n := started.Load(); n != 1 {
		t.Errorf("%d background processes, want 1", n)
	}
	if l := s.kept(); len(l) != 1 || l[0].Kind != sharedKind || l[0].Target != s.target {
		t.Errorf("remohop ps: %+v", l)
	}

	// Commands with a connection of their own do not use it.
	conn, err := s.command("forward")
	if err != nil {
		t.Fatal(err)
	}
	s.sessions(2)
	conn.Close()
	s.sessions(1)
}

// A command that is interrupted ends at the host, as when it had its own
// connection, and the others go on.
func TestSharedCommandInterrupted(t *testing.T) {
	s := newSharedSetup(t)
	s.inProcess()
	s.run("shell")
	s.run("shell")
	before := holding.Load()
	conn, err := s.command("shell")
	if err != nil {
		t.Fatal(err)
	}
	st, err := conn.Open(testCtx(t), holdService, nil)
	if err != nil {
		t.Fatal(err)
	}
	st.Write([]byte("x"))
	if !waitUntil(5*time.Second, func() bool { return holding.Load() == before+1 }) {
		t.Fatal("the command does not run")
	}
	conn.Close()
	if !waitUntil(5*time.Second, func() bool { return holding.Load() == before }) {
		t.Error("the interrupted command still runs at the host")
	}
	s.run("shell")
	s.sessions(1)
}

// The host's Disconnect ends the connection, and nothing logs in again
// until the user runs a command, which connects by itself.
func TestSharedHostDisconnects(t *testing.T) {
	s := newSharedSetup(t)
	started := s.inProcess()
	s.run("shell")
	s.run("shell")
	s.sessions(1)
	if err := s.host.Disconnect(s.host.Sessions()[0].ID(), hostd.ReasonDisconnectedAtHost); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(5*time.Second, func() bool { return len(s.kept()) == 0 }) {
		t.Fatal("the background process is still there")
	}
	time.Sleep(300 * time.Millisecond)
	s.sessions(0)
	s.run("shell")
	s.sessions(0)
	if n := started.Load(); n != 1 {
		t.Errorf("%d background processes were started, want 1", n)
	}
}

// A connection that is lost, and not ended by anybody, is made again
// without a command.
func TestSharedReconnects(t *testing.T) {
	s := newSharedSetup(t)
	s.inProcess()
	s.run("shell")
	s.run("shell")
	s.sessions(1)
	first := s.host.Sessions()[0]
	if err := s.host.Disconnect(first.ID(), hostShuttingDown); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(10*time.Second, func() bool { l := s.host.Sessions(); return len(l) == 1 && l[0] != first }) {
		t.Fatal("the lost connection was not made again")
	}
	s.run("shell")
	s.sessions(1)
}

// Everything on this side that ends it.
func TestSharedEndsHere(t *testing.T) {
	s := newSharedSetup(t)
	s.inProcess()
	gone := func(how string) {
		t.Helper()
		if !waitUntil(5*time.Second, func() bool { return len(s.kept()) == 0 }) {
			t.Fatalf("%s: the background process is still there", how)
		}
		s.sessions(0)
	}
	again := func() {
		t.Helper()
		s.run("shell")
		s.run("shell")
		s.sessions(1)
	}
	again()
	// (Its record names this process here, which a stop waits for.)
	if err := endShared(s.kept()[0]); err != nil {
		t.Fatal(err)
	}
	gone("disconnect")

	again()
	sh := shared{dir: s.dir, target: s.target, name: s.kept()[0].Channel}
	c, err := hostd.DialLocal(sh.dir, sh.name)
	if err != nil {
		t.Fatal(err)
	}
	l, rep, err := sh.ask(testCtx(t), c, sharedHello{Version: "v99.0.0"})
	if err != nil || rep.OK || !rep.Direct {
		t.Fatalf("a command of another version: %+v, %v", rep, err)
	}
	l.Close("")
	gone("another version")

	again()
	var out bytes.Buffer
	env := &cli.Env{Stdout: &out, Stderr: &out}
	if code := runConfig(testCtx(t), env, []string{"set", SettingKeepConnection, "off"}); code != 0 {
		t.Fatalf("config: %s", out.String())
	}
	gone("switched off")
	s.run("shell")
	s.run("shell")
	s.sessions(0)
	runConfig(testCtx(t), env, []string{"unset", SettingKeepConnection})

	again()
	if _, err := mustStore(t, s.dir).Forget("lab"); err != nil {
		t.Fatal(err)
	}
	gone("forgotten")
}

// Without a connection a command says why, once; and a process that is
// killed with its command is not started for each one.
func TestSharedFallsBack(t *testing.T) {
	s := newSharedSetup(t)
	started := s.inProcess()
	s.run("shell")
	fake := sharedFor(s.dir, s.target, "", os.Environ())
	at := time.Now().Add(-3 * time.Second)
	b, _ := at.MarshalText()
	os.WriteFile(fake.file(".run"), b, 0o600)
	if !fake.killed() {
		t.Error("a process that vanished after three seconds does not count as killed")
	}
	s.run("shell")
	s.sessions(0)
	if n := started.Load(); n != 0 {
		t.Errorf("%d background processes started after one was killed", n)
	}
	os.Remove(fake.file(".run"))

	// It does not come up: the command connects by itself.
	oldStart, oldWait := startShared, sharedStart
	sharedStart = 50 * time.Millisecond
	startShared = func(shared) error { return nil }
	s.run("shell")
	startShared, sharedStart = oldStart, oldWait

	// Nothing answers at the host's address: said once, not dialled twice.
	oldDirect := directTimeout
	directTimeout = 500 * time.Millisecond
	defer func() { directTimeout = oldDirect }()
	st := mustStore(t, s.dir)
	p, _, _ := st.Get(s.target)
	if err := st.Update("127.0.0.1:9", func(q *Peer) error { *q = p; q.Target, q.Alias = "127.0.0.1:9", "gone"; return nil }); err != nil {
		t.Fatal(err)
	}
	sharedFor(s.dir, "127.0.0.1:9", "", os.Environ()).note()
	env := &cli.Env{Target: "gone", Command: "shell"}
	if conn, err := dialCommand(testCtx(t), env, Options{}); err == nil {
		conn.Close()
		t.Error("connected to nobody")
	} else if n := started.Load(); n != 1 || !strings.Contains(err.Error(), "127.0.0.1:9") {
		t.Errorf("after %d background processes: %v", n, err)
	}
}

// Passwords and codes on the command line are for that command alone, and
// -v shows how a connection is made.
func TestSharedOnlyForSavedLogins(t *testing.T) {
	s := newSharedSetup(t)
	for name, c := range map[string]struct {
		env  *cli.Env
		opts Options
		want bool
	}{
		"saved":       {&cli.Env{Target: "lab", Command: "shell"}, Options{}, true},
		"password":    {&cli.Env{Target: "lab", Command: "shell"}, Options{Password: "x"}, false},
		"code":        {&cli.Env{Target: "lab", Command: "shell"}, Options{TOTPCode: "123456"}, false},
		"verbose":     {&cli.Env{Target: "lab", Command: "shell", Globals: cli.Globals{Verbose: true}}, Options{}, false},
		"not saved":   {&cli.Env{Target: "127.0.0.1:9", Command: "shell"}, Options{}, false},
		"long-lived":  {&cli.Env{Target: "lab", Command: "forward"}, Options{}, false},
		"no command":  {&cli.Env{Target: "lab"}, Options{}, false},
		"other route": {&cli.Env{Target: "lab", Command: "shell"}, Options{Signal: "other.example"}, true},
	} {
		sh, ok := sharedOf(c.env, c.opts)
		if ok != c.want {
			t.Errorf("%s: %v, want %v", name, ok, c.want)
		}
		if name == "other route" && sh.name == sharedFor(s.dir, s.target, "", os.Environ()).name {
			t.Error("another rendezvous server shares the same connection")
		}
	}
	t.Setenv(keepConnectionEnv, "0")
	if _, ok := sharedOf(&cli.Env{Target: "lab", Command: "shell"}, Options{}); ok {
		t.Error(keepConnectionEnv + "=0 has no effect")
	}
}

// The real thing: processes, as a script would start them.
func TestSharedProcesses(t *testing.T) {
	s := newSharedSetup(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	remohop := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(testCtx(t), exe, args...)
		cmd.Env = append(os.Environ(), asCLI+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("remohop %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	t.Cleanup(func() {
		for _, in := range s.kept() {
			bg.Stop(in.PID)
		}
		if t.Failed() {
			logs, _ := filepath.Glob(filepath.Join(s.dir, "run", "*.log"))
			for _, l := range logs {
				b, _ := os.ReadFile(l)
				t.Logf("%s:\n%s", filepath.Base(l), b)
			}
		}
	})
	remohop("lab", "ping", "-c", "1")
	s.sessions(0)
	remohop("lab", "ping", "-c", "1")
	s.sessions(1)
	first := s.host.Sessions()[0]
	start := time.Now()
	for range 10 {
		if out := remohop("lab", "ping", "-c", "1", "--json"); !strings.Contains(out, `"auth": "token"`) || !strings.Contains(out, `"remote": "`+s.target+`"`) {
			t.Errorf("ping: %s", out)
		}
	}
	t.Logf("10 commands over the shared connection: %s", time.Since(start).Round(time.Millisecond))
	if l := s.host.Sessions(); len(l) != 1 || l[0] != first {
		t.Errorf("the connection was not kept: %d sessions", len(l))
	}
	if out := remohop("ps"); !strings.Contains(out, sharedKind) {
		t.Errorf("ps: %s", out)
	}
	if out := remohop("lab", "disconnect"); !strings.Contains(out, "disconnected") {
		t.Errorf("disconnect: %s", out)
	}
	s.sessions(0)
	if out := remohop("lab", "disconnect"); !strings.Contains(out, "no shared connection") {
		t.Errorf("second disconnect: %s", out)
	}
}
