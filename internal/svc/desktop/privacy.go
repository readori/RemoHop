package desktop

import (
	"errors"
	"log/slog"
	"sync"
)

// Privacy mode (docs/design/privacy-mode.md): a cover on the host's physical
// screen that the capture does not see, with local input blocked where the
// host can. It is host-wide, the sessions are not: the cover goes up with the
// first session that asks for it and comes down when the last one lets go,
// switches it off or ends.

// privacyPlatform says whether this host can put the cover up now: start
// when it can (it puts the cover up and returns the function that takes it
// down), else why not. A variable so that tests can replace it.
var privacyPlatform = platformPrivacy

// privacyUnsupported is why privacy mode is not available on this host now,
// "" when it is.
func privacyUnsupported() string {
	_, why := privacyPlatform()
	return why
}

// privacyHub holds the sessions that have the cover up.
type privacyHub struct {
	mu      sync.Mutex
	holders map[any]struct{}
	stop    func()
}

// privacy is the host's one hub.
var privacy privacyHub

// set switches the cover on or off for holder. Switching on puts the cover
// up if it is not already; switching off is release.
func (p *privacyHub) set(holder any, on bool) error {
	if !on {
		p.release(holder)
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.holders[holder]; ok {
		return nil
	}
	if p.stop == nil {
		start, why := privacyPlatform()
		if start == nil {
			if why == "" {
				why = "privacy mode is not supported on this host"
			}
			return errors.New(why)
		}
		stop, err := start()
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
		p.holders = map[any]struct{}{}
	}
	p.holders[holder] = struct{}{}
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
	if len(p.holders) > 0 || p.stop == nil {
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
	slog.Info("desktop: privacy mode off: the host's screen and local input are back")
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
