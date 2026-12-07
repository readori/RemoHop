package desktop

import (
	"context"
	"errors"
	"fmt"

	"github.com/readori/RemoHop/internal/wayland"
)

// The wlroots portal (sway, river, labwc...) and Hyprland's record the
// screen but offer no RemoteDesktop. Those compositors take input through
// their own virtual pointer and keyboard protocols, which any program of
// the desktop's user may use; wayland.WlrInput does. So on a portal
// without remote input the injector sends input that way, where the
// compositor (WAYLAND_DISPLAY, or the one socket in the runtime directory)
// offers both protocols. The session's input is gated as any other's:
// this is only reached for a session that may send input.

// specStream is the recorded monitor of a capture, as the portal gave it.
func specStream(spec captureSpec) wayland.Stream {
	return wayland.Stream{X: spec.x, Y: spec.y, Width: spec.width, Height: spec.height}
}

// newPortalInjector is the injector of a portal capture: through the
// portal's remote desktop session, or, on a portal without one, through
// the compositor's virtual pointer and keyboard.
func newPortalInjector(spec captureSpec) (injector, error) {
	err := portalInputError()
	if errors.Is(err, wayland.ErrNoRemoteInput) {
		return newWlrInjector(spec, err)
	}
	if err != nil {
		return nil, err
	}
	return newWaylandInjector(spec), nil
}

// newWlrInjector is the injector of a portal capture whose portal offers
// no remote input (why): through the compositor's virtual pointer and
// keyboard, or, without them, an error that keeps the session view only
// and says why.
func newWlrInjector(spec captureSpec, why error) (injector, error) {
	ctx, cancel := context.WithTimeout(context.Background(), waylandTimeout)
	defer cancel()
	in, err := wayland.OpenWlrInput(ctx, specStream(spec))
	if err != nil {
		if errors.Is(err, wayland.ErrNoVirtualInput) {
			return nil, fmt.Errorf("%w, and %w", why, err)
		}
		return nil, fmt.Errorf("%w, and the compositor's virtual keyboard and pointer are unavailable: %w", why, err)
	}
	m := newWaylandInjector(spec)
	m.wlr = in
	m.session = func() (waylandSession, error) { return in, nil }
	return m, nil
}

// wlrInputError says, for CheckScreen, whether a capture through a portal
// without remote input takes input: nil where the compositor offers its
// virtual pointer and keyboard, else why sessions are view only.
func wlrInputError() error {
	ctx, cancel := context.WithTimeout(context.Background(), waylandTimeout)
	defer cancel()
	if err := wayland.CheckWlrInput(ctx); err != nil {
		return fmt.Errorf("%w, and %w", wayland.ErrNoRemoteInput, err)
	}
	return nil
}
