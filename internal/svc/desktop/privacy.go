package desktop

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Privacy mode (docs/design/privacy-mode.md): a cover on the host's physical
// screen that the capture does not see, with local input blocked where the
// host can. It is host-wide, the sessions are not: the cover goes up with the
// first session that asks for it and comes down when the last one lets go,
// switches it off or ends.

// privacyPlatform says whether this host can put the cover up now: start
// when it can, else why not. start puts the cover up and returns the
// function that takes it down; it calls ended (on any goroutine, at most
// once) when the platform had to end privacy mode on its own (the host's
// session locked, say), after it has already stopped blocking local input.
// A variable so that tests can replace it.
var privacyPlatform = platformPrivacy

// privacyStart is the type of privacyPlatform's start.
type privacyStart func(ended func(code string)) (stop func(), err error)

// Why the host ended privacy mode on its own (Hello.PrivacyEnded).
const (
	// PrivacyEndedLocked: the host's session was locked, logged off or
	// disconnected from the console.
	PrivacyEndedLocked = "locked"
	// PrivacyEndedSecure: the host showed a secure screen (the lock or
	// sign-in screen, Ctrl+Alt+Del, a UAC prompt).
	PrivacyEndedSecure = "secure"
	// PrivacyEndedQuiet: nothing was heard from the viewer for
	// privacyQuiet.
	PrivacyEndedQuiet = "quiet"
)

// privacyBlocked says whether privacy mode must not be on right now even
// though the platform has it: the host's session is locked or shows a
// secure screen, where local input must never be blocked. It returns the
// code (PrivacyEndedLocked or PrivacyEndedSecure) and why, or "" and "".
// The hub refuses to put the cover up while it says so, and the Windows
// cover polls it to end privacy mode. A variable so that tests can replace
// it.
var privacyBlocked = platformPrivacyBlocked

// privacyUnsupported is why privacy mode is not available on this host now,
// "" when it is.
func privacyUnsupported() string {
	_, why := privacyPlatform()
	return why
}

// privacyHub holds the sessions that have the cover up, each with what to
// call when the host ends privacy mode on its own.
type privacyHub struct {
	mu      sync.Mutex
	holders map[any]func(code string)
	stop    func()
	// gen counts covers put up, so that an ended call from a cover that
	// is already gone is ignored.
	gen int
}

// privacy is the host's one hub.
var privacy privacyHub

// set switches the cover on or off for holder. Switching on puts the cover
// up if it is not already; ended (may be nil) is called if the host ends
// privacy mode on its own. Switching off is release.
func (p *privacyHub) set(holder any, on bool, ended func(code string)) error {
	if !on {
		p.release(holder)
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.holders[holder]; ok {
		p.holders[holder] = ended
		return nil
	}
	// Never on a locked host or a secure screen, whether the cover is
	// to go up or is up already (the platform is ending it then).
	if _, why := privacyBlocked(); why != "" {
		return errors.New(why)
	}
	if p.stop == nil {
		start, why := privacyPlatform()
		if start == nil {
			if why == "" {
				why = "privacy mode is not supported on this host"
			}
			return errors.New(why)
		}
		p.gen++
		gen := p.gen
		// Not under p.mu: the platform calls it from its own
		// thread, which stop may be waiting for.
		stop, err := start(func(code string) { go p.end(gen, code) })
		if err != nil {
			return err
		}
		if stop == nil {
			stop = func() {}
		}
		p.stop = stop
		slog.Info("desktop: privacy mode on: the host's screen is covered and local input is blocked")
	}
	if p.holders == nil {
		p.holders = map[any]func(string){}
	}
	p.holders[holder] = ended
	return nil
}

// release lets go of holder's cover, taking the cover down when nobody
// else holds it. Releasing a holder that holds nothing does nothing.
func (p *privacyHub) release(holder any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.holders[holder]; !ok {
		return
	}
	delete(p.holders, holder)
	if len(p.holders) > 0 {
		return
	}
	p.takeDown("")
}

// end is the platform ending privacy mode on its own: every holder lets go,
// the cover comes down and each holder is told why.
func (p *privacyHub) end(gen int, code string) {
	p.mu.Lock()
	if gen != p.gen || p.stop == nil {
		p.mu.Unlock()
		return
	}
	holders := p.holders
	p.holders = nil
	p.takeDown(code)
	p.mu.Unlock()
	for _, ended := range holders {
		if ended != nil {
			ended(code)
		}
	}
}

// takeDown takes the cover down (under p.mu).
func (p *privacyHub) takeDown(code string) {
	if p.stop == nil {
		return
	}
	stop := p.stop
	p.stop = nil
	// Taking the cover down must not be skipped by a panic in the
	// platform code: log it and carry on.
	func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("desktop: taking the privacy cover down failed", "panic", r)
			}
		}()
		stop()
	}()
	switch code {
	case "":
		slog.Info("desktop: privacy mode off: the host's screen and local input are back")
	case PrivacyEndedLocked:
		slog.Warn("desktop: privacy mode ended: the host's session was locked")
	case PrivacyEndedSecure:
		slog.Warn("desktop: privacy mode ended: the host showed a secure screen (lock, sign-in, Ctrl+Alt+Del or UAC)")
	default:
		slog.Warn("desktop: privacy mode ended by the host", "why", code)
	}
}

// holds reports whether holder has the cover up.
func (p *privacyHub) holds(holder any) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.holders[holder]
	return ok
}

// up reports whether the cover is up for anyone.
func (p *privacyHub) up() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stop != nil
}

// The privacy watchdog. A controller that dies without a word (killed, a
// pulled cable) leaves its session open until the transport gives up, which
// takes far longer than anyone should be locked out of their own computer.
// Every client pings every 2 s (Session.pingLoop) besides its acks and
// input, whether or not the user does anything, and only clients built on
// Session know the "privacy" control, so a session that holds the cover and has heard nothing from its
// client for privacyQuiet lets go of the cover at once. The session itself
// may live on; privacy mode has to be switched on again.
var (
	privacyQuiet = 6 * time.Second
	privacyTick  = 500 * time.Millisecond
)

// privacyBeat is when a privacy watchdog last ran its loop (UnixNano): a
// host whose watchdogs are stuck (a deadlock) has stopped looking after
// the cover.
var privacyBeat atomic.Int64

// privacyWatch runs while h holds the cover (started by hostControl, under
// injMu, at most once at a time). hostControl reads privacyTick and
// privacyQuiet and passes them in, so the watchdog never reads the
// package variables a later test changes (a watchdog of an earlier test
// can outlive it by a tick).
func (h *hostSession) privacyWatch(tick, quietLimit time.Duration) {
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-h.ctx.Done():
		case <-t.C:
		}
		h.injMu.Lock()
		if h.ctx.Err() != nil || !privacy.holds(h) {
			// Ended, or taken down another way (run's teardown
			// releases it as well).
			h.privacyWatching = false
			h.injMu.Unlock()
			return
		}
		// The watchdog is alive (macOS: the cover takes itself down when
		// it stops hearing so, privacy_darwin.go).
		privacyBeat.Store(time.Now().UnixNano())
		quiet := time.Since(time.Unix(0, h.heard.Load()))
		if quiet < quietLimit || h.ctlBusy.Load() {
			h.injMu.Unlock()
			continue
		}
		privacy.release(h)
		h.privacyWatching = false
		h.injMu.Unlock()
		slog.Warn("desktop: privacy mode ended: nothing heard from the viewer", "quiet", quiet.Round(100*time.Millisecond))
		h.privacyEnd(PrivacyEndedQuiet)
		return
	}
}

// privacyEnd is called when the host ended this session's privacy mode on
// its own: the next Hello says why (PrivacyEnded), and run is told to send
// one.
func (h *hostSession) privacyEnd(code string) {
	h.privacyWhy.Store(&code)
	select {
	case h.privacyLost <- struct{}{}:
	default:
	}
}

// privacySessionEnd says whether a WTS session change (WM_WTSSESSION_CHANGE's
// wParam) ends privacy mode: the session locked, logged off, or lost the
// console. Here rather than in the Windows file so that it is tested
// everywhere.
func privacySessionEnd(event uintptr) bool {
	switch event {
	case 0x2, // WTS_CONSOLE_DISCONNECT
		0x4, // WTS_REMOTE_DISCONNECT
		0x6, // WTS_SESSION_LOGOFF
		0x7: // WTS_SESSION_LOCK
		return true
	}
	return false
}

// privacyBlockedWhy is what a refusal says for a blocked code.
func privacyBlockedWhy(code string) string {
	if code == PrivacyEndedLocked {
		return "the host's screen is locked; privacy mode can be switched on once it is unlocked"
	}
	return "the host shows a secure screen (sign-in, Ctrl+Alt+Del, UAC); privacy mode can be switched on once its desktop is back"
}

// WTSINFOEXW offsets. Level is a DWORD; the union after it
// (WTSINFOEX_LEVEL1_W) holds LARGE_INTEGER fields, so it is 8-byte aligned
// and starts at offset 8, not 4: SessionId at 8, SessionState at 12,
// SessionFlags at 16. Measured on Windows 11 (an unlocked session 3:
// Level 1, 0 at 4, SessionId 3, SessionState 0 = WTSActive, SessionFlags 1
// = unlocked). Reading SessionFlags at 12 took WTSActive for "locked".
const (
	wtsInfoLevel        = 0
	wtsInfoSessionID    = 8
	wtsInfoSessionState = 12
	wtsInfoSessionFlags = 16
)

// wtsLockState reads the lock state from a WTSINFOEXW buffer (Level 1; the
// offsets above). SessionFlags is WTS_SESSIONSTATE_LOCK (0),
// WTS_SESSIONSTATE_UNLOCK (1) or WTS_SESSIONSTATE_UNKNOWN (-1) on Windows
// 8 and later (Windows 7 swaps lock and unlock; privacy mode needs Windows
// 10 anyway). known is false for a buffer it cannot read or an unknown
// state. Here rather than in the Windows file so that it is tested
// everywhere.
func wtsLockState(b []byte) (locked, known bool) {
	if len(b) < wtsInfoSessionFlags+4 || binary.LittleEndian.Uint32(b[wtsInfoLevel:]) != 1 {
		return false, false
	}
	switch int32(binary.LittleEndian.Uint32(b[wtsInfoSessionFlags:])) {
	case 0:
		return true, true
	case 1:
		return false, true
	}
	return false, false
}

// privacyBlockedBy is privacyBlocked's decision, from the session's
// WTSINFOEXW (nil if it could not be read) and the secure-desktop reason
// ("" on the user's desktop): the Windows cover polls it, and refuses with
// it. Here so that it is tested everywhere.
func privacyBlockedBy(info []byte, secure string) (code, why string) {
	if locked, known := wtsLockState(info); known && locked {
		return PrivacyEndedLocked, privacyBlockedWhy(PrivacyEndedLocked)
	}
	if secure != "" {
		return PrivacyEndedSecure, privacyBlockedWhy(PrivacyEndedSecure)
	}
	return "", ""
}
