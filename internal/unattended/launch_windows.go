package unattended

import (
	"bufio"
	"cmp"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// helperProc is a running helper, as the service sees it.
type helperProc struct {
	mu      sync.Mutex // orders kill with closing proc
	session uint32
	pid     uint32
	proc    windows.Handle
	pipe    string
	secret  []byte
	exited  chan struct{}
}

func (p *helperProc) alive() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// kill ends the helper.
func (p *helperProc) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.alive() {
		windows.TerminateProcess(p.proc, 1)
	}
}

// newKillJob makes a job object whose processes die when the service does
// (its handle closes with the process).
func newKillJob() (windows.Handle, error) {
	j, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(j, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(j)
		return 0, err
	}
	return j, nil
}

// sessionToken is the service's own token (LocalSystem), moved to
// session. Setting TokenSessionId needs SeTcbPrivilege, which LocalSystem
// holds. log receives a note when the privileges cannot be enabled.
func sessionToken(session uint32, log io.Writer) (windows.Token, error) {
	var self windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ADJUST_PRIVILEGES, &self); err != nil {
		return 0, fmt.Errorf("OpenProcessToken: %w", err)
	}
	defer self.Close()
	// LocalSystem holds these; make sure they are enabled for
	// SetTokenInformation(TokenSessionId) and CreateProcessAsUser.
	if err := enablePrivileges(self, "SeTcbPrivilege", "SeAssignPrimaryTokenPrivilege", "SeIncreaseQuotaPrivilege"); err != nil {
		fmt.Fprintf(log, "unattended: enabling privileges: %v\n", err)
	}
	var tok windows.Token
	if err := windows.DuplicateTokenEx(self, windows.MAXIMUM_ALLOWED, nil, windows.SecurityIdentification, windows.TokenPrimary, &tok); err != nil {
		return 0, fmt.Errorf("DuplicateTokenEx: %w", err)
	}
	sid := session
	if err := windows.SetTokenInformation(tok, windows.TokenSessionId, (*byte)(unsafe.Pointer(&sid)), uint32(unsafe.Sizeof(sid))); err != nil {
		tok.Close()
		return 0, fmt.Errorf("moving the token to session %d: %w (the service must run as LocalSystem)", session, err)
	}
	return tok, nil
}

// sessionLaunch is a process to start in another session as LocalSystem
// (launchInSession).
type sessionLaunch struct {
	session uint32
	exe     string
	args    []string // the command line after exe
	dir     string   // "" for the service's
	desktop string   // e.g. winsta0\Winlogon
	// The child's standard handles: inheritable ends of pipes the caller
	// made (closed here once the child has them), or 0 for none. Only
	// these are inherited (PROC_THREAD_ATTRIBUTE_HANDLE_LIST).
	stdin, stdout, stderr windows.Handle
	// asUser starts it as the user signed in to that session, with that
	// user's environment, instead of as LocalSystem.
	asUser bool
	// job, if not 0, ties the process to the service's lifetime.
	job windows.Handle
	log io.Writer
}

// launchInSession starts l with the service's token moved to l.session,
// or as that session's user (asUser), with no window, and returns its process handle and ID (the caller closes
// the handle). The child's ends of the standard handles are closed here,
// whether or not it started.
func launchInSession(l sessionLaunch) (windows.Handle, uint32, error) {
	var handles []windows.Handle
	for _, h := range []windows.Handle{l.stdin, l.stdout, l.stderr} {
		if h != 0 && !slices.Contains(handles, h) {
			handles = append(handles, h)
		}
	}
	defer func() {
		for _, h := range handles {
			windows.CloseHandle(h)
		}
	}()
	var tok windows.Token
	var env *uint16 // the service's
	var err error
	if l.asUser {
		if tok, err = userToken(l.session); err != nil {
			return 0, 0, err
		}
		defer tok.Close()
		if err := windows.CreateEnvironmentBlock(&env, tok, false); err != nil {
			return 0, 0, fmt.Errorf("CreateEnvironmentBlock: %w", err)
		}
		defer windows.DestroyEnvironmentBlock(env)
	} else {
		if tok, err = sessionToken(l.session, l.log); err != nil {
			return 0, 0, err
		}
		defer tok.Close()
	}
	si := &windows.StartupInfoEx{}
	if len(handles) > 0 {
		attrs, err := windows.NewProcThreadAttributeList(1)
		if err != nil {
			return 0, 0, err
		}
		defer attrs.Delete()
		if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
			return 0, 0, err
		}
		si.ProcThreadAttributeList = attrs.List()
		si.Flags |= windows.STARTF_USESTDHANDLES
		si.StdInput, si.StdOutput, si.StdErr = l.stdin, l.stdout, l.stderr
	}
	si.Cb = uint32(unsafe.Sizeof(*si))
	si.Flags |= windows.STARTF_USESHOWWINDOW
	si.ShowWindow = windows.SW_HIDE
	if si.Desktop, err = windows.UTF16PtrFromString(l.desktop); err != nil {
		return 0, 0, err
	}
	exeW, err := windows.UTF16PtrFromString(l.exe)
	if err != nil {
		return 0, 0, err
	}
	cmdW, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{l.exe}, l.args...)))
	if err != nil {
		return 0, 0, err
	}
	var dirW *uint16
	if l.dir != "" {
		if dirW, err = windows.UTF16PtrFromString(l.dir); err != nil {
			return 0, 0, err
		}
	}
	var pi windows.ProcessInformation
	// os/exec also creates inheritable handles under ForkLock.
	syscall.ForkLock.Lock()
	err = windows.CreateProcessAsUser(tok, exeW, cmdW, nil, nil, len(handles) > 0,
		windows.CREATE_NO_WINDOW|windows.CREATE_SUSPENDED|windows.EXTENDED_STARTUPINFO_PRESENT|windows.CREATE_UNICODE_ENVIRONMENT,
		env, dirW, &si.StartupInfo, &pi)
	syscall.ForkLock.Unlock()
	if err != nil {
		return 0, 0, err
	}
	if l.job != 0 {
		if err := windows.AssignProcessToJobObject(l.job, pi.Process); err != nil {
			fmt.Fprintf(l.log, "unattended: cannot tie %s to the service's lifetime: %v\n", filepath.Base(l.exe), err)
		}
	}
	windows.ResumeThread(pi.Thread)
	windows.CloseHandle(pi.Thread)
	return pi.Process, pi.ProcessId, nil
}

// inheritablePipe makes a pipe whose child end (read for the child's
// input, write for its output) is inheritable and whose parent end is not.
func inheritablePipe(childReads bool) (child, parent windows.Handle, err error) {
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), InheritHandle: 1}
	var r, w windows.Handle
	if err := windows.CreatePipe(&r, &w, sa, 0); err != nil {
		return 0, 0, err
	}
	if childReads {
		child, parent = r, w
	} else {
		child, parent = w, r
	}
	windows.SetHandleInformation(parent, windows.HANDLE_FLAG_INHERIT, 0)
	return child, parent, nil
}

// launchHelper starts `remohop service session-helper` in session as
// LocalSystem, on winsta0\Winlogon (a desktop every interactive session has;
// the helper's threads move to the input desktop by themselves), and hands
// it its configuration through its standard input. log receives what the
// helper prints.
func launchHelper(session uint32, job windows.Handle, log io.Writer) (*helperProc, error) {
	cfg, err := newHelperConfig(windows.GetCurrentProcessId(), session)
	if err != nil {
		return nil, err
	}
	secret, _ := hex.DecodeString(cfg.Secret)
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// Standard input carries the configuration; standard output and error
	// come back to the service's log.
	inR, inW, err := inheritablePipe(true)
	if err != nil {
		return nil, err
	}
	outW, outR, err := inheritablePipe(false)
	if err != nil {
		windows.CloseHandle(inR)
		windows.CloseHandle(inW)
		return nil, err
	}
	proc, pid, err := launchInSession(sessionLaunch{session: session, exe: exe,
		args:    []string{"service", "session-helper", "--session", strconv.FormatUint(uint64(session), 10)},
		desktop: `winsta0\Winlogon`, stdin: inR, stdout: outW, stderr: outW, job: job, log: log})
	if err != nil {
		windows.CloseHandle(inW)
		windows.CloseHandle(outR)
		return nil, fmt.Errorf("starting the session helper in session %d: %w", session, err)
	}

	p := &helperProc{session: session, pid: pid, proc: proc, pipe: cfg.Pipe, secret: secret, exited: make(chan struct{})}
	go func() {
		windows.WaitForSingleObject(proc, windows.INFINITE)
		var code uint32
		windows.GetExitCodeProcess(proc, &code)
		fmt.Fprintf(log, "unattended: session helper (session %d, pid %d) exited with status %d\n", session, pid, code)
		p.mu.Lock()
		windows.CloseHandle(proc)
		close(p.exited)
		p.mu.Unlock()
	}()
	go func() {
		f := os.NewFile(uintptr(outR), "helper-output")
		defer f.Close()
		sc := bufio.NewScanner(io.LimitReader(f, 64<<20))
		for sc.Scan() {
			fmt.Fprintf(log, "unattended: session helper (session %d): %s\n", session, sanitizeLine(sc.Text()))
		}
	}()
	line, _ := json.Marshal(cfg)
	in := os.NewFile(uintptr(inW), "helper-input")
	_, err = in.Write(append(line, '\n'))
	in.Close()
	if err != nil {
		p.kill()
		return nil, fmt.Errorf("handing the session helper its configuration: %w", err)
	}
	return p, nil
}

// sanitizeLine keeps a helper's log line printable and short.
func sanitizeLine(s string) string {
	if len(s) > 2000 {
		s = s[:2000]
	}
	b := []rune(s)
	for i, r := range b {
		if r < 0x20 || r == 0x7f {
			b[i] = '?'
		}
	}
	return string(b)
}

// enablePrivileges enables privileges the token holds.
func enablePrivileges(tok windows.Token, names ...string) error {
	var firstErr error
	for _, name := range names {
		var luid windows.LUID
		p, _ := windows.UTF16PtrFromString(name)
		if err := windows.LookupPrivilegeValue(nil, p, &luid); err != nil {
			firstErr = cmp.Or(firstErr, fmt.Errorf("%s: %w", name, err))
			continue
		}
		tp := windows.Tokenprivileges{PrivilegeCount: 1}
		tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}
		if err := windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil); err != nil {
			firstErr = cmp.Or(firstErr, fmt.Errorf("%s: %w", name, err))
		}
	}
	return firstErr
}
