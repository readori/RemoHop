//go:build windows

package hostd

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The control channel on Windows is a named pipe, not the Unix socket of
// the other systems: Windows refuses to bind a Unix socket in some
// directories (on the test PC 761, "bind: An invalid argument was
// supplied" for host.sock in %AppData%\remohop, and the same for every
// socket under the user's profile), and what a socket leaves in the
// directory is a reparse point, which the Windows service's install step
// takes for a link and refuses.
//
// The pipe is named after the config directory, so each host has its own
// and its commands find it. Who may open it is the pipe's own access list:
// the user the host runs as and SYSTEM; for a host that runs as SYSTEM (the
// Windows service) SYSTEM and the Administrators, the accounts its state
// directory admits (internal/service), because the desktop app asks the
// service for its sessions as an administrator. Nobody connects from
// another machine.
//
// A name can be taken by whoever asks first. The host insists on making
// the pipe (it does not serve on one that exists), and a command talks
// only to a pipe that belongs to its own user, SYSTEM or the
// Administrators, and lets the other end identify it but not act as it.

// controlPipeName is the name of the pipe of the host on dir.
func controlPipeName(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	// One name for the directory however it is spelled: its long form
	// (not C:\Users\ADMINI~1\…) and no difference of case.
	if p, err := windows.UTF16PtrFromString(dir); err == nil {
		buf := make([]uint16, 1024)
		if n, err := windows.GetLongPathName(p, &buf[0], uint32(len(buf))); err == nil && n > 0 && int(n) < len(buf) {
			dir = windows.UTF16ToString(buf[:n])
		}
	}
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(dir))))
	return `\\.\pipe\remohop-host-` + hex.EncodeToString(sum[:16])
}

// controlPipeSDDL is the pipe's access list (see the top of this file),
// protected from inheritance.
func controlPipeSDDL() (string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	if user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return "D:P(A;;GA;;;SY)(A;;GA;;;BA)", nil
	}
	return "D:P(A;;GA;;;" + user.User.Sid.String() + ")(A;;GA;;;SY)", nil
}

// listenControl opens the control channel of the host on dir.
func listenControl(dir string) (net.Listener, error) {
	// A socket an earlier version's host left there.
	os.Remove(filepath.Join(dir, controlSocket))
	sddl, err := controlPipeSDDL()
	if err != nil {
		return nil, err
	}
	return listenPipe(controlPipeName(dir), sddl)
}

// dialControl connects to the control channel of the host running on dir.
func dialControl(dir string) (net.Conn, error) {
	name := controlPipeName(dir)
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Second)
	var h windows.Handle
	for {
		// The server may learn who this is, not act as it.
		h, err = windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			break
		}
		// Busy: the host is between two clients.
		if err != windows.ERROR_PIPE_BUSY || time.Now().After(deadline) {
			return nil, &net.OpError{Op: "dial", Net: "pipe", Addr: pipeAddr(name), Err: err}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := pipeOwnerTrusted(h); err != nil {
		windows.CloseHandle(h)
		return nil, &net.OpError{Op: "dial", Net: "pipe", Addr: pipeAddr(name), Err: err}
	}
	return newPipeConn(h, name), nil
}

// pipeOwnerTrusted reports whether the pipe behind h was made by this
// user, SYSTEM or an administrator: not by another user who took the name
// before the host did.
func pipeOwnerTrusted(h windows.Handle) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if owner.Equals(user.User.Sid) || owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return nil
	}
	return fmt.Errorf("the control pipe belongs to another account (%s)", owner)
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// pipeConn is one end of a connection. The handle is opened for
// overlapped I/O, which os.File then does through the runtime's poller:
// deadlines work, and Close ends a blocked Read.
type pipeConn struct {
	*os.File
	addr pipeAddr
}

func newPipeConn(h windows.Handle, name string) *pipeConn {
	return &pipeConn{os.NewFile(uintptr(h), name), pipeAddr(name)}
}

func (c *pipeConn) LocalAddr() net.Addr  { return c.addr }
func (c *pipeConn) RemoteAddr() net.Addr { return c.addr }

// pipeListener serves a named pipe. It always keeps one instance waiting,
// made before the previous one is handed out, so that the name never
// lapses while the host runs and nobody else can take it.
type pipeListener struct {
	name    string
	namep   *uint16
	buffer  uint32 // size of an instance's two buffers
	sa      *windows.SecurityAttributes
	closeEv windows.Handle

	mu   sync.Mutex
	next windows.Handle
	done bool
	// ov is the pending ConnectNamedPipe's (Accept is called by one
	// goroutine at a time).
	ov windows.Overlapped
}

func listenPipe(name, sddl string) (*pipeListener, error) {
	return listenPipeBuffered(name, sddl, 4096)
}

// listenPipeBuffered is listenPipe with buffers of that many bytes.
func listenPipeBuffered(name, sddl string, buffer uint32) (*pipeListener, error) {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, err
	}
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	l := &pipeListener{name: name, namep: p, buffer: buffer, sa: &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}}
	if l.closeEv, err = windows.CreateEvent(nil, 1, 0, nil); err != nil {
		return nil, err
	}
	// The first instance must be new: a pipe of this name that exists is
	// someone else's, and the host must not serve next to it.
	if l.next, err = l.create(true); err != nil {
		windows.CloseHandle(l.closeEv)
		return nil, &net.OpError{Op: "listen", Net: "pipe", Addr: pipeAddr(name), Err: err}
	}
	return l, nil
}

func (l *pipeListener) create(first bool) (windows.Handle, error) {
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	return windows.CreateNamedPipe(l.namep, flags,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		windows.PIPE_UNLIMITED_INSTANCES, l.buffer, l.buffer, 0, l.sa)
}

// Accept waits for the next client.
func (l *pipeListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	h := l.next
	l.next = 0
	done := l.done
	l.mu.Unlock()
	if done {
		if h != 0 {
			windows.CloseHandle(h)
		}
		return nil, net.ErrClosed
	}
	if h == 0 {
		// The last Accept could not make the next instance.
		var err error
		if h, err = l.create(false); err != nil {
			return nil, err
		}
	}
	err := l.connect(h)
	l.mu.Lock()
	if done = l.done; !done {
		// A failure leaves next at 0: the next Accept tries again.
		l.next, _ = l.create(false)
	}
	l.mu.Unlock()
	if err != nil || done {
		windows.CloseHandle(h)
		if done {
			return nil, net.ErrClosed
		}
		return nil, err
	}
	return newPipeConn(h, l.name), nil
}

// connect waits for a client on instance h, or for Close.
func (l *pipeListener) connect(h windows.Handle) error {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ev)
	// In the listener, on the heap: a goroutine's stack can move while the
	// call is pending.
	l.ov = windows.Overlapped{HEvent: ev}
	ov := &l.ov
	err = windows.ConnectNamedPipe(h, ov)
	if err == windows.ERROR_IO_PENDING {
		w, werr := windows.WaitForMultipleObjects([]windows.Handle{ev, l.closeEv}, false, windows.INFINITE)
		var n uint32
		if werr != nil || w != windows.WAIT_OBJECT_0 {
			windows.CancelIoEx(h, ov)
			windows.GetOverlappedResult(h, ov, &n, true)
			return net.ErrClosed
		}
		err = windows.GetOverlappedResult(h, ov, &n, false)
	}
	if err == windows.ERROR_PIPE_CONNECTED {
		// The client came between CreateNamedPipe and here.
		err = nil
	}
	return err
}

// Close ends Accept and frees the name.
func (l *pipeListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done {
		return errors.New("the control pipe is closed already")
	}
	l.done = true
	windows.SetEvent(l.closeEv)
	if l.next != 0 {
		windows.CloseHandle(l.next)
		l.next = 0
	}
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.name) }
