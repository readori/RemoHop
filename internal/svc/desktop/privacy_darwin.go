package desktop

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Privacy mode on a macOS host (docs/design/privacy-mode.md, "macOS"): the
// cover is a process of its own (privacycover_darwin.go), which the host's
// ScreenCaptureKit capture leaves out (sckSetExcluded). The AVFoundation
// capture cannot leave anything out, so a host that captures that way does
// not offer privacy mode.

// PrivacyEndedCover: the cover process went away without being asked
// (it crashed or was killed). macOS only.
const PrivacyEndedCover = "cover"

func platformPrivacy() (privacyStart, string) {
	if os.Getenv("REMOHOP_MAC_DIRECT_CAPTURE") == "1" || !macSCKPicture() {
		return nil, "needs the ScreenCaptureKit capture, which can leave the cover out of the picture " +
			"(set REMOHOP_MAC_CAPTURE=sck for the host); the AVFoundation capture would show it to the viewer"
	}
	return startMacCover, ""
}

// How long the cover process may take to start and to show itself.
var (
	macCoverStart = 10 * time.Second
	macCoverStop  = 3 * time.Second
)

// The host tells the cover every macCoverAlive that it still looks after
// the cover: while a privacy watchdog has run within macCoverBeatAge. A
// cover that hears nothing for coverQuiet (privacycover_darwin.go) takes
// itself down. Without this a host that hangs without exiting would leave
// the screen black and the local keyboard and mouse held back, with
// nothing local to get past the tap but the power button.
const (
	macCoverAlive   = time.Second
	macCoverBeatAge = 2 * time.Second
)

// macCoverExe is the program the cover runs: this one. A variable so that
// a test can start the cover from the app or the CLI.
var macCoverExe = os.Executable

// startMacCover starts the cover process, has the capture leave it out,
// then lets it show itself.
func startMacCover(ended func(code string)) (func(), error) {
	exe, err := macCoverExe()
	if err != nil {
		return nil, fmt.Errorf("privacy mode: %w", err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), privacyCoverEnv+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Pipes of our own, not StdoutPipe: Wait would close those, and the
	// cover's last line (why it ended) could be lost.
	stdout, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stderr, errW, err := os.Pipe()
	if err != nil {
		stdout.Close()
		outW.Close()
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	err = cmd.Start()
	outW.Close()
	errW.Close()
	if err != nil {
		stdout.Close()
		stderr.Close()
		return nil, fmt.Errorf("privacy mode: start the cover: %w", err)
	}
	go func() {
		defer stderr.Close()
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			slog.Debug("desktop: privacy cover", "says", sc.Text())
		}
	}()
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	lines := make(chan string, 8)
	go func() {
		defer close(lines)
		defer stdout.Close()
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- strings.TrimSpace(sc.Text())
		}
	}()
	kill := func() {
		stdin.Close()
		select {
		case <-exited:
		case <-time.After(macCoverStop):
			_ = cmd.Process.Kill()
			<-exited
		}
	}
	// wait waits for the line want; anything else ends the start.
	wait := func(want string) error {
		select {
		case l, ok := <-lines:
			switch {
			case !ok:
				return errors.New("the cover process ended")
			case l == want:
				return nil
			case strings.HasPrefix(l, "error "):
				return errors.New(strings.TrimPrefix(l, "error "))
			case strings.HasPrefix(l, "ended "):
				return errors.New(macCoverEndedWhy(strings.TrimPrefix(l, "ended ")))
			default:
				return fmt.Errorf("the cover process said %q", l)
			}
		case <-time.After(macCoverStart):
			return fmt.Errorf("the cover process did not say %s within %s", want, macCoverStart)
		}
	}
	if err := wait("ready"); err != nil {
		kill()
		return nil, fmt.Errorf("privacy mode: %w", err)
	}
	// Never pretend: the cover shows only once every capture leaves it
	// out.
	if err := sckSetExcluded(cmd.Process.Pid); err != nil {
		kill()
		_ = sckSetExcluded(0)
		return nil, fmt.Errorf("privacy mode: the capture cannot leave the cover out: %w", err)
	}
	if _, err := io.WriteString(stdin, "show\n"); err != nil {
		kill()
		_ = sckSetExcluded(0)
		return nil, fmt.Errorf("privacy mode: %w", err)
	}
	if err := wait("shown"); err != nil {
		kill()
		_ = sckSetExcluded(0)
		return nil, fmt.Errorf("privacy mode: %w", err)
	}
	var (
		mu       sync.Mutex
		stopping bool
	)
	quit := make(chan struct{})
	go macCoverHeartbeat(stdin, time.Now(), quit)
	// Lines after "shown": the cover ending privacy mode on its own.
	go func() {
		code := PrivacyEndedCover
		for l := range lines {
			if strings.HasPrefix(l, "ended ") {
				code = strings.TrimPrefix(l, "ended ")
			}
		}
		<-exited
		mu.Lock()
		s := stopping
		mu.Unlock()
		if !s {
			ended(code)
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			stopping = true
			mu.Unlock()
			close(quit)
			kill()
			// The cover is gone; the capture may see everything again.
			if err := sckSetExcluded(0); err != nil {
				slog.Warn("desktop: privacy mode: the capture still leaves out the cover's process", "err", err)
			}
		})
	}, nil
}

// macCoverHeartbeat writes "alive" to the cover every macCoverAlive while
// the privacy watchdogs run (or for macCoverBeatAge after the cover went up
// at since, before a watchdog's first round), until quit.
func macCoverHeartbeat(w io.Writer, since time.Time, quit <-chan struct{}) {
	t := time.NewTicker(macCoverAlive)
	defer t.Stop()
	for {
		select {
		case <-quit:
			return
		case <-t.C:
		}
		last := time.Unix(0, privacyBeat.Load())
		if since.After(last) {
			last = since
		}
		if time.Since(last) > macCoverBeatAge {
			continue
		}
		if _, err := io.WriteString(w, "alive\n"); err != nil {
			return
		}
	}
}

// macCoverEndedWhy says why the cover ended on its own, for an error.
func macCoverEndedWhy(code string) string {
	if code == PrivacyEndedLocked {
		return "the host's screen is locked"
	}
	return "the cover ended (" + code + ")"
}
