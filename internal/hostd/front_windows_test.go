//go:build windows

package hostd

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// acceptOne accepts one client of ln; the channel is closed if it fails.
func acceptOne(ln net.Listener) chan net.Conn {
	out := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			close(out)
			return
		}
		out <- c
	}()
	return out
}

func accepted(t *testing.T, out chan net.Conn) net.Conn {
	t.Helper()
	select {
	case c := <-out:
		if c == nil {
			t.Fatal("the pipe's host could not accept its client")
		}
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("the pipe's host did not see its client")
	}
	return nil
}

// pipeHandle is the handle of one end of a pipe.
func pipeHandle(t *testing.T, c net.Conn) windows.Handle {
	t.Helper()
	switch c := c.(type) {
	case *pipeConn:
		return windows.Handle(c.Fd())
	case *frontPipeConn:
		return windows.Handle(c.Fd())
	}
	t.Fatalf("not a pipe: %T", c)
	return 0
}

// clientLevel is how far the host of pipe h may go as its client: the
// impersonation level of the token it is given.
func clientLevel(h windows.Handle) (uint32, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, e := procImpersonateNamedPipeClient.Call(uintptr(h)); r == 0 {
		return 0, fmt.Errorf("ImpersonateNamedPipeClient: %w", e)
	}
	level, err := func() (uint32, error) {
		var t windows.Token
		if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &t); err != nil {
			return 0, fmt.Errorf("OpenThreadToken: %w", err)
		}
		defer t.Close()
		var level, n uint32
		err := windows.GetTokenInformation(t, windows.TokenImpersonationLevel, (*byte)(unsafe.Pointer(&level)), uint32(unsafe.Sizeof(level)), &n)
		return level, err
	}()
	if rerr := windows.RevertToSelf(); rerr != nil {
		panic(rerr)
	}
	return level, err
}

// exchange sends more than the pipe's buffers hold from one end to the
// other and checks that it arrives as sent.
func exchange(t *testing.T, from, to net.Conn) {
	t.Helper()
	sent := make([]byte, 3*frontPipeBuffer+12345)
	rand.Read(sent)
	werr := make(chan error, 1)
	go func() {
		from.SetWriteDeadline(time.Now().Add(20 * time.Second))
		_, err := from.Write(sent)
		werr <- err
	}()
	got := make([]byte, len(sent))
	to.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.ReadFull(to, got); err != nil {
		t.Fatalf("reading from the pipe: %v", err)
	}
	if err := <-werr; err != nil {
		t.Fatalf("writing to the pipe: %v", err)
	}
	if !bytes.Equal(sent, got) {
		t.Fatal("the pipe delivered other bytes than were written")
	}
	from.SetWriteDeadline(time.Time{})
	to.SetReadDeadline(time.Time{})
}

// me returns this process's user and session.
func me(t *testing.T) (*windows.SID, uint32) {
	t.Helper()
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		t.Fatal(err)
	}
	return u.User.Sid, session
}

// The front channel's pipe of a host that runs as a user, not as SYSTEM:
// one name for a directory however it is spelled, and not the control
// channel's; a second host does not get the name; what is written arrives;
// the host can tell who opened the pipe at once, and cannot act as them;
// and nobody but the user and SYSTEM opens it.
func TestFrontPipe(t *testing.T) {
	dir := t.TempDir()
	name := frontPipeName(dir)
	if !strings.HasPrefix(name, `\\.\pipe\remohop-front-`) || name == controlPipeName(dir) {
		t.Fatalf("pipe name %q (the control pipe is %q)", name, controlPipeName(dir))
	}
	if other := frontPipeName(t.TempDir()); other == name {
		t.Error("two directories share a front pipe's name")
	}
	if n := frontPipeName(strings.ToUpper(dir) + `\.`); n != name {
		t.Errorf("the name differs by the directory's spelling: %s", n)
	}
	sddl, system, err := frontPipeSDDL()
	if err != nil {
		t.Fatal(err)
	}
	if system {
		t.Skip("this test is of a host that runs as a user; TestFrontSystemE2E is of one that runs as SYSTEM")
	}
	if strings.Contains(sddl, "IU") || strings.Contains(sddl, "WD") {
		t.Fatalf("the pipe of a user's host admits a group: %s", sddl)
	}
	ln, err := listenFront(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if second, err := listenFront(dir); err == nil {
		second.Close()
		t.Error("a second host got the front pipe's name")
	}

	out := acceptOne(ln)
	c, err := dialFront(dir)
	if err != nil {
		t.Fatalf("the front end cannot open the pipe: %v", err)
	}
	defer c.Close()
	s := accepted(t, out)
	defer s.Close()

	// Who opened it, before a byte went through.
	user, session := me(t)
	gotUser, gotSession, err := pipeClient(pipeHandle(t, s))
	if err != nil {
		t.Fatalf("the host cannot tell who opened the pipe: %v", err)
	}
	if !windows.EqualSid(gotUser, user) || gotSession != session {
		t.Errorf("the host takes its client for another: same user %v, session %d (this process is in %d)", windows.EqualSid(gotUser, user), gotSession, session)
	}
	level, err := clientLevel(pipeHandle(t, s))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("RESULT front pipe: client in session %d (the console session is %d), the host's token for it has level %d", gotSession, windows.WTSGetActiveConsoleSessionId(), level)
	if level != windows.SecurityIdentification {
		t.Errorf("the host's token for its client has level %d, want %d: to tell who it is, not to act as it", level, windows.SecurityIdentification)
	}

	exchange(t, c, s)
	exchange(t, s, c)

	// The access list: this user and SYSTEM, not inherited.
	sd, err := windows.GetSecurityInfo(pipeHandle(t, c), windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("no access list: %v", err)
	}
	if ctl, _, _ := sd.Control(); ctl&windows.SE_DACL_PROTECTED == 0 {
		t.Error("the access list is not protected from inheritance")
	}
	var who []string
	for i := uint16(0); i < dacl.AceCount; i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &ace); err != nil {
			t.Fatal(err)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE:
			t.Errorf("entry %d is of type %d", i, ace.Header.AceType)
		case sid.Equals(user):
			who = append(who, "user")
		case sid.IsWellKnown(windows.WinLocalSystemSid):
			who = append(who, "SYSTEM")
		default:
			t.Errorf("the pipe admits %s", sid)
		}
	}
	if len(who) != 2 {
		t.Errorf("the pipe admits %v, want the user and SYSTEM", who)
	}

	// Nobody else: a token without this user's SID opens a pipe that
	// admits Everyone, and not this one.
	open, err := listenPipe(name+"-open", "D:P(A;;GA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if err := openAsOther(name + "-open"); err != nil {
		t.Skipf("a token without the user's SID cannot open even a pipe that admits Everyone: %v", err)
	}
	err = openAsOther(name)
	t.Logf("RESULT front pipe: opened without the user's SID: %v", err)
	if err != windows.ERROR_ACCESS_DENIED {
		t.Errorf("a token without the user's SID opening the front pipe: %v, want access denied", err)
	}
}

// What a SYSTEM host lets an interactive user do with its front pipe
// (frontPipeRights) is enough for a front end and no more. Someone who has
// only that, no administrator and not the pipe's owner, opens the pipe as a
// front end does, is told apart by the host, exchanges data with it, and
// cannot make an instance of the pipe, which would be to serve the name.
// Everyone stands in for the interactive users, whom a test cannot make up.
func TestFrontPipeRights(t *testing.T) {
	name := frontPipeName(t.TempDir()) + "-rights"
	sddl := strings.Replace(frontPipeSystemSDDL, ";;;IU)", ";;;WD)", 1)
	if sddl == frontPipeSystemSDDL || !strings.Contains(sddl, fmt.Sprintf("(A;;0x%x;;;WD)", frontPipeRights)) {
		t.Fatalf("the SYSTEM host's access list is not what this test takes it for: %s", frontPipeSystemSDDL)
	}
	ln, err := listenPipeBuffered(name, sddl, frontPipeBuffer)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	out := acceptOne(ln)
	var c net.Conn
	err = asOther(func() error {
		var err error
		c, err = dialFrontPipe(name)
		return err
	})
	t.Logf("RESULT front pipe: opened as a front end by someone with only the front end's rights: %v", err)
	if err != nil {
		t.Fatalf("someone with only the front end's rights cannot open the pipe as a front end does: %v", err)
	}
	defer c.Close()
	s := accepted(t, out)
	defer s.Close()
	user, session := me(t)
	gotUser, gotSession, err := pipeClient(pipeHandle(t, s))
	if err != nil {
		t.Fatalf("the host cannot tell who opened the pipe: %v", err)
	}
	if !windows.EqualSid(gotUser, user) || gotSession != session {
		t.Errorf("the host takes its client for another: same user %v, session %d (this process is in %d)", windows.EqualSid(gotUser, user), gotSession, session)
	}
	exchange(t, c, s)
	exchange(t, s, c)

	// Not to serve the name.
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	err = asOther(func() error {
		h, err := windows.CreateNamedPipe(p, windows.PIPE_ACCESS_DUPLEX, windows.PIPE_TYPE_BYTE|windows.PIPE_REJECT_REMOTE_CLIENTS,
			windows.PIPE_UNLIMITED_INSTANCES, 4096, 4096, 0, nil)
		if err == nil {
			windows.CloseHandle(h)
		}
		return err
	})
	t.Logf("RESULT front pipe: an instance made by someone with only the front end's rights: %v", err)
	if err != windows.ERROR_ACCESS_DENIED {
		t.Errorf("someone with only the front end's rights making an instance of the pipe: %v, want access denied", err)
	}
	// For the record: asking for GENERIC_WRITE asks for the right to make
	// instances too, which is why a front end does not ask for it.
	t.Logf("RESULT front pipe: opened with GENERIC_READ|GENERIC_WRITE by someone with only the front end's rights: %v", openAsOther(name))
}

// Only SYSTEM can ask Windows who is logged on at the console. A host that
// is not SYSTEM has nobody to compare its client with (it does not ask:
// its pipe admits its own user alone); if it asked all the same, the answer
// is no, never a yes by mistake.
func TestFrontPipeConsole(t *testing.T) {
	name := frontPipeName(t.TempDir()) + "-console"
	user, session := me(t)
	ln, err := listenPipeBuffered(name, "D:P(A;;GA;;;"+user.String()+")(A;;GA;;;SY)", frontPipeBuffer)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	out := acceptOne(ln)
	c, err := dialFrontPipe(name)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := accepted(t, out)
	defer s.Close()
	fc, err := newFrontPipeConn(s.(*pipeConn))
	if err != nil {
		t.Fatal(err)
	}
	got := fc.atConsole()
	console := windows.WTSGetActiveConsoleSessionId()
	want := false
	var tok windows.Token
	qerr := windows.WTSQueryUserToken(console, &tok)
	if qerr == nil {
		if u, err := tok.GetTokenUser(); err == nil {
			want = session == console && windows.EqualSid(u.User.Sid, user)
		}
		tok.Close()
	}
	t.Logf("RESULT front pipe: this process is in session %d, the console session is %d, asking who is logged on there: %v; at the console: %v", session, console, qerr, got)
	if got != want {
		t.Errorf("at the console: %v, want %v", got, want)
	}
}
