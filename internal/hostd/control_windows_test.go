//go:build windows

package hostd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// openAsOther tries to open the pipe as someone who is not this user
// (asOther).
func openAsOther(name string) error {
	return asOther(func() error {
		p, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return err
		}
		h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err == nil {
			windows.CloseHandle(h)
		}
		return err
	})
}

// asOther runs fn as someone who is not this user: with this process's
// token, less the user's own SID and the Administrators' (they only deny
// from then on), on this thread. Such a token still opens what Everyone may
// open.
func asOther(fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY, &token); err != nil {
		return fmt.Errorf("OpenProcessToken: %w", err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	disable := []windows.SIDAndAttributes{{Sid: user.User.Sid}, {Sid: admins}}
	var restricted windows.Token
	r, _, e := windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken").Call(
		uintptr(token), 0, uintptr(len(disable)), uintptr(unsafe.Pointer(&disable[0])), 0, 0, 0, 0, uintptr(unsafe.Pointer(&restricted)))
	runtime.KeepAlive(disable)
	runtime.KeepAlive(user)
	if r == 0 {
		return fmt.Errorf("CreateRestrictedToken: %w", e)
	}
	defer restricted.Close()
	r, _, e = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateLoggedOnUser").Call(uintptr(restricted))
	if r == 0 {
		return fmt.Errorf("ImpersonateLoggedOnUser: %w", e)
	}
	defer windows.RevertToSelf()
	return fn()
}

// The control pipe admits the host's user and SYSTEM and nobody else, a
// pipe that someone made under its name first is not served on, and each
// config directory has one name however the directory is spelled.
func TestControlPipeAccess(t *testing.T) {
	dir := t.TempDir()
	name := controlPipeName(dir)
	t.Logf("RESULT control pipe of %s: %s", dir, name)
	if !strings.HasPrefix(name, `\\.\pipe\remohop-host-`) {
		t.Fatalf("pipe name %q", name)
	}
	if other := controlPipeName(t.TempDir()); other == name {
		t.Error("two config directories share a pipe name")
	}
	if n := controlPipeName(strings.ToUpper(dir) + `\.`); n != name {
		t.Errorf("the name differs by the directory's spelling: %s", n)
	}
	buf := make([]uint16, 1024)
	if p, err := windows.UTF16PtrFromString(dir); err == nil {
		if n, err := windows.GetShortPathName(p, &buf[0], uint32(len(buf))); err == nil && n > 0 {
			short := windows.UTF16ToString(buf[:n])
			if got := controlPipeName(short); got != name {
				t.Errorf("the short path %s has another pipe name", short)
			} else if short != dir {
				t.Logf("RESULT the short path %s has the same pipe name", short)
			}
		}
	}

	// A socket file an earlier version's host left is removed.
	stale := filepath.Join(dir, controlSocket)
	os.WriteFile(stale, nil, 0o600)
	ln, err := listenControl(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := os.Stat(stale); err == nil {
		t.Error("listenControl left the old socket file")
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	// The access list: this user and SYSTEM, each with full access, not
	// inherited.
	c, err := dialControl(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := windows.Handle(c.(*pipeConn).Fd())
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	t.Logf("RESULT control pipe security: %s", sd.String())
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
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
		case sid.Equals(user.User.Sid):
			who = append(who, "user")
		case sid.IsWellKnown(windows.WinLocalSystemSid):
			who = append(who, "SYSTEM")
		case sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) && user.User.Sid.IsWellKnown(windows.WinLocalSystemSid):
			who = append(who, "Administrators")
		default:
			t.Errorf("the pipe admits %s", sid)
		}
	}
	if len(who) != 2 {
		t.Errorf("the pipe admits %v, want the user and SYSTEM", who)
	}

	// Nobody else: a token without this user's SID opens a pipe that
	// admits Everyone, and not the host's.
	open, err := listenPipe(name+"-open", "D:P(A;;GA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if err := openAsOther(name + "-open"); err != nil {
		t.Skipf("a token without the user's SID cannot open even a pipe that admits Everyone: %v", err)
	}
	err = openAsOther(name)
	t.Logf("RESULT opening the control pipe without the user's SID: %v (a pipe that admits Everyone opens)", err)
	if err != windows.ERROR_ACCESS_DENIED {
		t.Errorf("a token without the user's SID opening the control pipe: %v, want access denied", err)
	}
}

// A pipe that exists under the host's name (someone took it first): the
// host does not serve next to it.
func TestControlPipeTaken(t *testing.T) {
	dir := t.TempDir()
	squat, err := listenPipe(controlPipeName(dir), "D:P(A;;GA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	if ln, err := listenControl(dir); err == nil {
		ln.Close()
		t.Error("listenControl served on a pipe that existed")
	} else {
		t.Logf("RESULT a control pipe whose name is taken: %v", err)
	}
	squat.Close()
	ln, err := listenControl(dir)
	if err != nil {
		t.Fatalf("after the other pipe closed: %v", err)
	}
	ln.Close()
}
