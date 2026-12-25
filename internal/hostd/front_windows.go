//go:build windows

package hostd

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The front channel (front.go) on Windows is a named pipe, like the control
// channel, but open to more people. A host that runs as SYSTEM (the Windows
// service) keeps its control channel to SYSTEM and the Administrators; its
// front end is the desktop app of whoever sits at the computer, as a rule no
// administrator.
//
// So the pipe of a SYSTEM host also admits interactive users (the group
// S-1-5-4: logged on at this computer, not over the network and not a
// service) to read and write it, though not to make instances of it. Of
// those the host takes one: the user of the console session, the one whose
// screen a helper would see. The host asks Windows who opened the pipe (it
// may identify the client, not act as it) and compares the client's session
// and user with the console session and the user logged on there: when the
// client attaches, and again at every login with the password it lent.
// A host that runs as a user admits that user and SYSTEM, as on its control
// channel, and has nothing to compare.
//
// What an admitted front end gains is small and stays within its own
// rights: clients that prove the password it chose are handed to it, and
// are served by it, as its user. It never gets a client of the host's own
// passwords, nor anything the host can do.

// frontPipeBuffer is the size of the pipe's buffers: QUIC packets go
// through it, a screen's worth of them a second.
const frontPipeBuffer = 256 << 10

// frontPipeName is the name of the front channel of the host on dir.
func frontPipeName(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if p, err := windows.UTF16PtrFromString(dir); err == nil {
		buf := make([]uint16, 1024)
		if n, err := windows.GetLongPathName(p, &buf[0], uint32(len(buf))); err == nil && n > 0 && int(n) < len(buf) {
			dir = windows.UTF16ToString(buf[:n])
		}
	}
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(dir))))
	return `\\.\pipe\remohop-front-` + hex.EncodeToString(sum[:16])
}

// frontPipeRights is what an interactive user may do with the pipe of a
// SYSTEM host: read and write it (FILE_GENERIC_READ and FILE_GENERIC_WRITE)
// without FILE_CREATE_PIPE_INSTANCE, which would let it serve the name. It
// is also what a front end asks for when it opens the pipe. Windows counts
// that right into GENERIC_WRITE (it is FILE_APPEND_DATA under another
// name), so a front end that asked for GENERIC_WRITE would ask for the one
// thing it may not have.
const frontPipeRights = 0x12019b

// frontPipeSystemSDDL is the access list of the pipe of a SYSTEM host:
// SYSTEM and the Administrators as on its control channel, and interactive
// users with frontPipeRights. Protected from inheritance.
var frontPipeSystemSDDL = fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x%x;;;IU)", frontPipeRights)

// frontPipeSDDL is the pipe's access list and whether the host is SYSTEM.
func frontPipeSDDL() (sddl string, system bool, err error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", false, err
	}
	if user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return frontPipeSystemSDDL, true, nil
	}
	return "D:P(A;;GA;;;" + user.User.Sid.String() + ")(A;;GA;;;SY)", false, nil
}

// listenFront opens the front channel of the host on dir.
func listenFront(dir string) (net.Listener, error) {
	sddl, system, err := frontPipeSDDL()
	if err != nil {
		return nil, err
	}
	ln, err := listenPipeBuffered(frontPipeName(dir), sddl, frontPipeBuffer)
	if err != nil {
		return nil, err
	}
	return &frontPipeListener{ln, system}, nil
}

// frontPipeListener hands out the clients a SYSTEM host takes: the console
// session's user. The others are hung up on.
type frontPipeListener struct {
	*pipeListener
	system bool
}

func (l *frontPipeListener) Accept() (net.Conn, error) {
	for {
		c, err := l.pipeListener.Accept()
		if err != nil || !l.system {
			return c, err
		}
		fc, err := newFrontPipeConn(c.(*pipeConn))
		if err == nil && fc.atConsole() {
			return fc, nil
		}
		c.Close()
	}
}

// frontPipeConn is a front end's connection to a SYSTEM host, with who the
// front end is.
type frontPipeConn struct {
	*pipeConn
	session uint32
	user    *windows.SID
}

func newFrontPipeConn(c *pipeConn) (*frontPipeConn, error) {
	user, session, err := pipeClient(windows.Handle(c.Fd()))
	if err != nil {
		return nil, err
	}
	return &frontPipeConn{c, session, user}, nil
}

// atConsole reports whether the front end's user is the one at the
// computer now: its session is the console session, and it is the user
// logged on there (not a program another account runs in that session).
func (c *frontPipeConn) atConsole() bool {
	console := windows.WTSGetActiveConsoleSessionId()
	if console == 0xFFFFFFFF || c.session != console {
		return false
	}
	var t windows.Token
	if err := windows.WTSQueryUserToken(console, &t); err != nil {
		return false
	}
	defer t.Close()
	u, err := t.GetTokenUser()
	return err == nil && windows.EqualSid(u.User.Sid, c.user)
}

var procImpersonateNamedPipeClient = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateNamedPipeClient")

// pipeClient returns the user and the session of whoever opened the other
// end of pipe h. The host takes the client's identity for a moment to read
// it; a client lets a server identify it, not act as it (dialFront).
func pipeClient(h windows.Handle) (user *windows.SID, session uint32, err error) {
	// Impersonation belongs to the thread.
	runtime.LockOSThread()
	if r, _, e := procImpersonateNamedPipeClient.Call(uintptr(h)); r == 0 {
		runtime.UnlockOSThread()
		return nil, 0, fmt.Errorf("ImpersonateNamedPipeClient: %w", e)
	}
	user, session, err = threadUser()
	if rerr := windows.RevertToSelf(); rerr != nil {
		// The thread is still the client. It is not unlocked: it ends
		// with this goroutine and runs nothing else.
		return nil, 0, fmt.Errorf("RevertToSelf: %w", rerr)
	}
	runtime.UnlockOSThread()
	return user, session, err
}

// threadUser reads the user and session of the token the thread
// impersonates.
func threadUser() (*windows.SID, uint32, error) {
	var t windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &t); err != nil {
		return nil, 0, fmt.Errorf("OpenThreadToken: %w", err)
	}
	defer t.Close()
	u, err := t.GetTokenUser()
	if err != nil {
		return nil, 0, err
	}
	sid, err := u.User.Sid.Copy()
	if err != nil {
		return nil, 0, err
	}
	var session, n uint32
	if err := windows.GetTokenInformation(t, windows.TokenSessionId, (*byte)(unsafe.Pointer(&session)), uint32(unsafe.Sizeof(session)), &n); err != nil {
		return nil, 0, err
	}
	return sid, session, nil
}

// dialFront connects to the front channel of the host that runs on dir.
func dialFront(dir string) (net.Conn, error) { return dialFrontPipe(frontPipeName(dir)) }

func dialFrontPipe(name string) (net.Conn, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Second)
	var h windows.Handle
	for {
		// The host may learn who this is, not act as it.
		h, err = windows.CreateFile(p, frontPipeRights, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			break
		}
		// Busy: the host is between two clients.
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			return nil, &net.OpError{Op: "dial", Net: "pipe", Addr: pipeAddr(name), Err: err}
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Not a pipe that another user made under the host's name, to be
	// told this user's password.
	if err := pipeOwnerTrusted(h); err != nil {
		windows.CloseHandle(h)
		return nil, &net.OpError{Op: "dial", Net: "pipe", Addr: pipeAddr(name), Err: err}
	}
	return newPipeConn(h, name), nil
}
