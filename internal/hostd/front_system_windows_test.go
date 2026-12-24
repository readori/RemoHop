//go:build windows

package hostd_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/wire"
)

// The front end of a host that runs as SYSTEM, as the Windows service does.
// TestFrontSystemE2E runs this test program a second time as SYSTEM, through
// a scheduled task, to be the serving host (TestFrontSystemHelper), and is
// the front end itself, as the user who runs the tests.

// svcWho says which process serves a session, and as whom.
const svcWho = "hostdtest-who"

type whoReport struct {
	PID  int    `json:"pid"`
	User string `json:"user"`
}

func init() {
	peer.Handle(svcWho, func(_ context.Context, _ *peer.Conn, s peer.Stream, _ json.RawMessage) error {
		r := whoReport{PID: os.Getpid()}
		if u, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil {
			r.User = u.User.Sid.String()
		}
		return wire.WriteJSON(s, r)
	})
	perm.Register(svcWho, perm.Always)
}

func who(ctx context.Context, c *peer.Conn) (whoReport, error) {
	var r whoReport
	s, err := c.Open(ctx, svcWho, nil)
	if err != nil {
		return r, err
	}
	defer s.Close()
	return r, wire.ReadJSON(s, &r)
}

// frontSystemArg marks the run of this program that is the SYSTEM host.
const frontSystemArg = "front-system-helper"

type frontSystemParams struct {
	Dir      string `json:"dir"`
	Password string `json:"password"`
}

// frontSystemFacts is what the SYSTEM host says of itself.
type frontSystemFacts struct {
	Addr    string `json:"addr"`
	PID     int    `json:"pid"`
	System  bool   `json:"system"`
	Session uint32 `json:"session"`
	// Console is the console session; ConsoleUser who is logged on there
	// (ConsoleErr when Windows would not say).
	Console     uint32 `json:"console"`
	ConsoleUser string `json:"console_user"`
	ConsoleErr  string `json:"console_err"`
	Error       string `json:"error"`
}

func frontSystemFiles(t *testing.T) (params, facts, stop, log string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(filepath.Dir(exe), "front-system-e2e")
	return base + ".params.json", base + ".facts.json", base + ".stop", base + ".log"
}

// TestFrontSystemHelper is the serving host of TestFrontSystemE2E, which
// runs it as SYSTEM. It does nothing in any other run.
func TestFrontSystemHelper(t *testing.T) {
	if !slices.Contains(os.Args, frontSystemArg) {
		t.Skip("run by TestFrontSystemE2E only")
	}
	paramsPath, factsPath, stopPath, logPath := frontSystemFiles(t)
	var p frontSystemParams
	if b, err := os.ReadFile(paramsPath); err != nil || json.Unmarshal(b, &p) != nil || p.Dir == "" {
		t.Fatalf("no parameters: %v", err)
	}
	var facts frontSystemFacts
	say := func() {
		b, _ := json.Marshal(facts)
		os.WriteFile(factsPath+".tmp", b, 0o644)
		os.Rename(factsPath+".tmp", factsPath)
	}
	facts.PID = os.Getpid()
	if u, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil {
		facts.System = u.User.Sid.IsWellKnown(windows.WinLocalSystemSid)
	}
	windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &facts.Session)
	facts.Console = windows.WTSGetActiveConsoleSessionId()
	var tok windows.Token
	if err := windows.WTSQueryUserToken(facts.Console, &tok); err != nil {
		facts.ConsoleErr = err.Error()
	} else {
		if u, err := tok.GetTokenUser(); err == nil {
			facts.ConsoleUser = u.User.Sid.String()
		}
		tok.Close()
	}
	logFile, err := os.Create(logPath)
	if err != nil {
		facts.Error = err.Error()
		say()
		t.Fatal(err)
	}
	defer logFile.Close()
	// The host's directory is SYSTEM's, as the service's is.
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		facts.Error = err.Error()
		say()
		t.Fatal(err)
	}
	h, err := hostd.New(hostd.Config{Dir: p.Dir, Listen: "127.0.0.1:0", Password: p.Password, Front: true, Limiter: generous, Locals: noLocals,
		Logger: slog.New(slog.NewTextHandler(logFile, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		facts.Error = err.Error()
		say()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	facts.Addr = h.Addr().String()
	say()
	deadline := time.After(4 * time.Minute)
	for stopped := false; !stopped; {
		select {
		case <-deadline:
			stopped = true
		case err := <-done:
			facts.Error = fmt.Sprintf("the host ended: %v", err)
			say()
			t.Fatal(facts.Error)
		case <-time.After(200 * time.Millisecond):
			if _, err := os.Stat(stopPath); err == nil {
				stopped = true
			}
		}
	}
	cancel()
	<-done
}

// A host that runs as SYSTEM takes the desktop app of the user at the
// console as its front end, and nobody else's. A client with the front end's
// password is asked about there and served there, by the user's process,
// with the user's rights; a client with the SYSTEM host's own password is
// served by that host, as before.
//
// REMOHOP_FRONT_SYSTEM_E2E=1, as an administrator: it makes and removes a
// scheduled task that runs this program as SYSTEM.
func TestFrontSystemE2E(t *testing.T) {
	if os.Getenv("REMOHOP_FRONT_SYSTEM_E2E") != "1" {
		t.Skip("set REMOHOP_FRONT_SYSTEM_E2E=1 (as an administrator: it runs this program as SYSTEM through a scheduled task)")
	}
	quickFrontRetry(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	paramsPath, factsPath, stopPath, logPath := frontSystemFiles(t)
	svcDir := filepath.Join(filepath.Dir(exe), "front-system-e2e-host")
	for _, f := range []string{factsPath, stopPath, logPath} {
		os.Remove(f)
	}
	os.RemoveAll(svcDir)
	const password = "the-system-hosts-own-password"
	b, _ := json.Marshal(frontSystemParams{Dir: svcDir, Password: password})
	if err := os.WriteFile(paramsPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	schtasks := func(args ...string) (string, error) {
		out, err := exec.Command("schtasks.exe", args...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	task := fmt.Sprintf("RemoHopFrontTest%d", os.Getpid())
	command := exe
	if strings.ContainsAny(exe, " \t") {
		command = `"` + exe + `"`
	}
	command += " -test.run=TestFrontSystemHelper -test.count=1 -test.timeout=5m " + frontSystemArg
	if out, err := schtasks("/Create", "/TN", task, "/TR", command, "/SC", "ONCE", "/ST", "23:59", "/RU", "SYSTEM", "/RL", "HIGHEST", "/F"); err != nil {
		t.Fatalf("making the scheduled task: %v: %s", err, out)
	}
	t.Cleanup(func() {
		os.WriteFile(stopPath, nil, 0o644)
		// The host ends when it sees the file; the task is ended in any case.
		time.Sleep(time.Second)
		schtasks("/End", "/TN", task)
		if out, err := schtasks("/Delete", "/TN", task, "/F"); err != nil {
			t.Errorf("removing the scheduled task: %v: %s", err, out)
		}
		if t.Failed() {
			if b, err := os.ReadFile(logPath); err == nil {
				t.Logf("the SYSTEM host's log:\n%s", b)
			}
		}
		for _, f := range []string{paramsPath, factsPath, stopPath, logPath} {
			os.Remove(f)
		}
		os.RemoveAll(svcDir)
	})
	if out, err := schtasks("/Run", "/TN", task); err != nil {
		t.Fatalf("running the scheduled task: %v: %s", err, out)
	}
	var facts frontSystemFacts
	waitUntil(t, "the SYSTEM host", 90*time.Second, func() bool {
		b, err := os.ReadFile(factsPath)
		return err == nil && json.Unmarshal(b, &facts) == nil && (facts.Addr != "" || facts.Error != "")
	})
	if facts.Error != "" {
		t.Fatalf("the SYSTEM host: %s", facts.Error)
	}
	if !facts.System {
		t.Fatal("the scheduled task's host does not run as SYSTEM")
	}
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	user := u.User.Sid.String()
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		t.Fatal(err)
	}
	atConsole := session == facts.Console && facts.ConsoleUser == user
	t.Logf("RESULT front-system: the host is SYSTEM in session %d; this test is in session %d; the console session is %d; this test's user is the one logged on there: %v %s",
		facts.Session, session, facts.Console, facts.ConsoleUser == user, facts.ConsoleErr)

	ctx := testCtx(t)
	login := func(password string) chan dialResult {
		out := make(chan dialResult, 1)
		go func() {
			c, err := dial.Dial(ctx, facts.Addr, dial.Options{Dir: t.TempDir(), Password: password, Locals: noLocals})
			out <- dialResult{c, err}
		}()
		return out
	}
	// The SYSTEM host's own password: served by it, as SYSTEM.
	r := result(t, login(password))
	if r.err != nil {
		t.Fatalf("login with the SYSTEM host's password: %v", r.err)
	}
	w, err := who(ctx, r.conn)
	r.conn.Close()
	if err != nil || w.PID != facts.PID || w.User != "S-1-5-18" {
		t.Fatalf("the SYSTEM host's own client is served by process %d as %s (the host is process %d): %v", w.PID, w.User, facts.PID, err)
	}

	asked := make(chan hostd.Approval, 4)
	front, _ := runHostIn(t, hostd.Config{Dir: t.TempDir(), FrontOf: svcDir,
		OnApproval: func(a hostd.Approval) { asked <- a },
		Overrides:  &hostd.Overrides{AskAll: true, TempPasswordOnly: true}})
	if !atConsole {
		// Not the user at the computer: the SYSTEM host takes no front
		// end of theirs, and their password opens nothing.
		time.Sleep(3 * time.Second)
		if st := front.Front(); st.Attached {
			t.Fatalf("a SYSTEM host took the front end of a user who is not at the console: %+v", st)
		}
		if r := result(t, login(front.Password())); auth.CodeOf(r.err) != auth.CodeAuthFailed {
			if r.err == nil {
				r.conn.Close()
			}
			t.Fatalf("the password of a front end that was not taken: %v", r.err)
		}
		t.Log("RESULT front-system PASS (this user is not at the console: its front end is not taken)")
		return
	}
	waitUntil(t, "the front end is attached to the SYSTEM host", 30*time.Second, func() bool { return front.Front().Attached })
	out := login(front.Password())
	a := nextApproval(t, asked)
	if err := front.Decide(a.N, true); err != nil {
		t.Fatal(err)
	}
	r = result(t, out)
	if r.err != nil {
		t.Fatalf("login with the front end's password: %v", r.err)
	}
	defer r.conn.Close()
	waitUntil(t, "the front end's session", 10*time.Second, func() bool { return len(front.Sessions()) == 1 })
	w, err = who(ctx, r.conn)
	if err != nil {
		t.Fatal(err)
	}
	if w.PID != os.Getpid() || w.User != user {
		t.Fatalf("the front end's client is served by process %d as %s, want this process (%d) as this user", w.PID, w.User, os.Getpid())
	}
	t.Log("RESULT front-system PASS (the front end's client is served by the user's process, the SYSTEM host's own by SYSTEM)")
}
