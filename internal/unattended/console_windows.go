package unattended

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"golang.org/x/sys/windows"
)

// ConsoleProcess is a program the service started in the console session
// (StartInConsole). It is tied to the service's lifetime.
type ConsoleProcess struct {
	// Stdin feeds the program's standard input; Stdout and Stderr carry
	// its output. The caller closes Stdin when done with it, and reads
	// Stdout and Stderr until they end (or the pipes fill and the program
	// stalls).
	Stdin          io.WriteCloser
	Stdout, Stderr io.ReadCloser

	session uint32
	pid     uint32
	mu      sync.Mutex // orders Kill with closing proc
	proc    windows.Handle
	exited  chan struct{}
	code    uint32
}

// Session is the session the program runs in.
func (p *ConsoleProcess) Session() uint32 { return p.session }

// Pid is the program's process ID.
func (p *ConsoleProcess) Pid() int { return int(p.pid) }

// Exited is closed when the program has ended.
func (p *ConsoleProcess) Exited() <-chan struct{} { return p.exited }

// Wait waits for the program to end and returns its exit status.
func (p *ConsoleProcess) Wait() uint32 {
	<-p.exited
	return p.code
}

// Kill ends the program; Wait then returns.
func (p *ConsoleProcess) Kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.exited:
	default:
		windows.TerminateProcess(p.proc, 1)
	}
}

// StartInConsole starts exe with args as LocalSystem in the session on the
// console (the one the helper serves), on desktop (winsta0\Default when
// ""), with no window and its standard handles on pipes. A program started
// there sees that session's screen directly, e.g. ffmpeg capturing with
// ddagrab, which session 0 cannot. dir is its working directory ("" for
// the service's).
func StartInConsole(exe string, args []string, dir, desktop string) (*ConsoleProcess, error) {
	b := current.Load()
	if b == nil {
		return nil, ErrNotActive
	}
	session, ok := b.currentTarget(false)
	if !ok {
		return nil, errors.New("no session is on the console")
	}
	if desktop == "" {
		desktop = `winsta0\Default`
	}
	return startInSession(session, exe, args, dir, desktop, b.job, b.log)
}

func startInSession(session uint32, exe string, args []string, dir, desktop string, job windows.Handle, log io.Writer) (*ConsoleProcess, error) {
	var child, parent [3]windows.Handle
	closeAll := func() {
		for i := range child {
			if child[i] != 0 {
				windows.CloseHandle(child[i])
			}
			if parent[i] != 0 {
				windows.CloseHandle(parent[i])
			}
		}
	}
	for i := range child {
		var err error
		if child[i], parent[i], err = inheritablePipe(i == 0); err != nil {
			closeAll()
			return nil, err
		}
	}
	proc, pid, err := launchInSession(sessionLaunch{session: session, exe: exe, args: args, dir: dir, desktop: desktop,
		stdin: child[0], stdout: child[1], stderr: child[2], job: job, log: log})
	// launchInSession closed the child ends.
	if err != nil {
		for _, h := range parent {
			windows.CloseHandle(h)
		}
		return nil, fmt.Errorf("starting %s in session %d: %w", exe, session, err)
	}
	p := &ConsoleProcess{
		Stdin:   os.NewFile(uintptr(parent[0]), "console-stdin"),
		Stdout:  os.NewFile(uintptr(parent[1]), "console-stdout"),
		Stderr:  os.NewFile(uintptr(parent[2]), "console-stderr"),
		session: session, pid: pid, proc: proc, exited: make(chan struct{}),
	}
	go func() {
		windows.WaitForSingleObject(proc, windows.INFINITE)
		p.mu.Lock()
		windows.GetExitCodeProcess(proc, &p.code)
		windows.CloseHandle(proc)
		close(p.exited)
		p.mu.Unlock()
	}()
	return p, nil
}
