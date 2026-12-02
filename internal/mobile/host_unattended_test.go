package mobile

import (
	"context"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/dial"
)

// unattendedRig is a phone host with "Reconnect without asking" set to
// always (unattended) and one device directory to log in from.
type unattendedRig struct {
	t      *testing.T
	l      *listener
	addr   string
	pw     string
	device string
}

func startUnattended(t *testing.T) *unattendedRig {
	t.Helper()
	_, _, l, addr := startPhoneHost(t)
	if err := SetHostReadmit(ReadmitAlways); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetHostReadmit(0) })
	return &unattendedRig{t: t, l: l, addr: addr, pw: hostDocNow(t).Password, device: t.TempDir()}
}

// quick logs in from the rig's device, expecting no question to the owner.
func (u *unattendedRig) quick() dialed {
	u.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := dial.Dial(ctx, u.addr, dial.Options{Password: u.pw, Dir: u.device})
	return dialed{c, err}
}

func (u *unattendedRig) noRequest() {
	u.t.Helper()
	select {
	case q := <-u.l.requests:
		u.t.Fatalf("the owner was asked: %s", q)
	default:
	}
}

func (u *unattendedRig) gone(c dialed) {
	u.t.Helper()
	c.conn.Close()
	waitDoc(u.t, "no session", func(d hostDoc) bool { return len(d.Sessions) == 0 })
}

// allow logs in from dir, has the owner allow it (with control or not)
// and returns the request and the connection.
func (u *unattendedRig) allow(dir string, control bool) (hostRequest, dialed) {
	u.t.Helper()
	req, out := login(u.t, u.l, u.addr, u.pw, dir)
	if err := DecideHostRequest(req.N, true, control); err != nil {
		u.t.Fatal(err)
	}
	r := <-out
	if r.err != nil {
		u.t.Fatal(r.err)
	}
	waitDoc(u.t, "the session", func(d hostDoc) bool { return len(d.Sessions) >= 1 })
	return req, r
}

// deny logs in from dir, expecting the owner to be asked, and denies it.
func (u *unattendedRig) deny(dir string) hostRequest {
	u.t.Helper()
	req, out := login(u.t, u.l, u.addr, u.pw, dir)
	DecideHostRequest(req.N, false, false)
	if r := <-out; r.err == nil {
		r.conn.Close()
		u.t.Fatal("a denied login connected")
	}
	return req
}

func labelOf(req hostRequest) string {
	for _, s := range []string{req.Device, req.Name, req.Identity} {
		if s != "" {
			return s
		}
	}
	return ""
}

// Unattended: the owner allows a device once (and Android's screen sharing
// with it); the app keeps the sharing running, paused, while nobody is
// connected, so the device comes back however long it was away, with the
// control it had, without anyone at the phone. The state lists it as
// allowed, for the notification. A new device is still asked.
func TestHostModeUnattendedIdle(t *testing.T) {
	u := startUnattended(t)
	if d := hostDocNow(t); d.Unattended || len(d.Allowed) != 0 || d.ReadmitMinutes != ReadmitAlways {
		t.Fatalf("before anyone was allowed: unattended %v, allowed %+v, readmit %d", d.Unattended, d.Allowed, d.ReadmitMinutes)
	}
	SetHostScreenSharing(true) // the owner allowed screen sharing with the first request
	req, r := u.allow(u.device, true)
	d := hostDocNow(t)
	if !d.Unattended || len(d.Allowed) != 1 {
		t.Fatalf("after allowing: unattended %v, allowed %+v", d.Unattended, d.Allowed)
	}
	if a := d.Allowed[0]; a.Identity != req.Identity || !a.Control || !a.Connected || a.Label != labelOf(req) {
		t.Fatalf("allowed %+v, want %s (%q) with control, connected", a, req.Identity, labelOf(req))
	}
	u.gone(r)

	// Idle: nobody connected, the sharing still runs (the app said nothing
	// else). The device is still allowed, away.
	d = waitDoc(t, "the device away", func(d hostDoc) bool { return len(d.Allowed) == 1 && !d.Allowed[0].Connected })
	if !d.Unattended || d.Viewers != 0 {
		t.Fatalf("idle: unattended %v, viewers %d", d.Unattended, d.Viewers)
	}
	// Away for a month.
	run, err := runningHost()
	if err != nil {
		t.Fatal(err)
	}
	run.mu.Lock()
	a := run.readmit[req.Identity]
	a.away = time.Now().Add(-30 * 24 * time.Hour)
	run.readmit[req.Identity] = a
	run.mu.Unlock()
	run.refreshReadmit(time.Now())

	for i := 0; i < 2; i++ {
		again := u.quick()
		if again.err != nil {
			t.Fatalf("return %d after idling: not let in: %v", i, again.err)
		}
		d = waitDoc(t, "the session again", func(d hostDoc) bool { return len(d.Sessions) == 1 })
		if !d.Sessions[0].Control || len(d.Requests) != 0 {
			t.Fatalf("readmitted %+v, requests %+v", d.Sessions, d.Requests)
		}
		u.noRequest()
		u.gone(again)
	}

	// A new device is always asked, unattended or not, and denying it
	// leaves the allowed list as it was.
	other := u.deny(t.TempDir())
	if !other.FirstSeen || other.Returning {
		t.Fatalf("a new device's request %+v", other)
	}
	if d := hostDocNow(t); len(d.Allowed) != 1 || d.Allowed[0].Identity != req.Identity {
		t.Fatalf("allowed after denying another device: %+v", d.Allowed)
	}
}

// The system ends the screen sharing (Android: the status bar's stop, the
// phone locking): the sessions end, and in unattended mode the allowed
// devices stay allowed but are asked (returning) until the owner allows
// the sharing again; then they come back without asking again.
func TestHostModeUnattendedSharingEnded(t *testing.T) {
	u := startUnattended(t)
	SetHostScreenSharing(true)
	req, r := u.allow(u.device, false)
	defer r.conn.Close()

	if err := HostSharingEnded(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.conn.Context().Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end with the sharing")
	}
	if !screenSharingOff() {
		t.Fatal("the screen still counts as shared")
	}
	d := waitDoc(t, "no session", func(d hostDoc) bool { return len(d.Sessions) == 0 })
	if !d.Unattended || !d.ScreenOff || len(d.Allowed) != 1 || d.Allowed[0].Identity != req.Identity {
		t.Fatalf("after the system ended the sharing: unattended %v, screen off %v, allowed %+v", d.Unattended, d.ScreenOff, d.Allowed)
	}

	// Nobody at the phone answers: refused, and still allowed.
	back := u.deny(u.device)
	if !back.Returning || back.Control || back.FirstSeen {
		t.Fatalf("request while not shared: %+v", back)
	}
	if d := hostDocNow(t); len(d.Allowed) != 1 {
		t.Fatalf("allowed after a refused return: %+v", d.Allowed)
	}

	// The owner taps the notification and allows the sharing again: the
	// device comes back without asking.
	SetHostScreenSharing(true)
	if d := hostDocNow(t); d.ScreenOff {
		t.Fatal("the state says the screen is off after the sharing was allowed again")
	}
	again := u.quick()
	if again.err != nil {
		t.Fatalf("not let in after the sharing was allowed again: %v", again.err)
	}
	u.noRequest()
	u.gone(again)
}

// With a time limit, the system ending the sharing forgets the allowed
// devices, as before (the owner disconnecting everyone).
func TestHostModeSharingEndedTimed(t *testing.T) {
	_, _, l, addr := startPhoneHost(t)
	SetHostScreenSharing(true)
	u := &unattendedRig{t: t, l: l, addr: addr, pw: hostDocNow(t).Password, device: t.TempDir()}
	_, r := u.allow(u.device, false)
	defer r.conn.Close()
	if d := hostDocNow(t); d.Unattended || len(d.Allowed) != 1 {
		t.Fatalf("10 minutes: unattended %v, allowed %+v", d.Unattended, d.Allowed)
	}
	if err := HostSharingEnded(); err != nil {
		t.Fatal(err)
	}
	d := waitDoc(t, "no session", func(d hostDoc) bool { return len(d.Sessions) == 0 })
	if len(d.Allowed) != 0 {
		t.Fatalf("still allowed: %+v", d.Allowed)
	}
	SetHostScreenSharing(true)
	if back := u.deny(u.device); back.Returning {
		t.Fatalf("a forgotten device marked returning: %+v", back)
	}
}

// Unattended access ends for good with the owner's Disconnect (one device),
// Disconnect everyone / Stop, and turning host mode off: the device is
// asked again (not as returning), and the state lists nobody.
func TestHostModeUnattendedRevoke(t *testing.T) {
	u := startUnattended(t)
	SetHostScreenSharing(true)
	asked := func(what string) {
		t.Helper()
		req := u.deny(u.device)
		if req.Returning {
			t.Fatalf("after %s: asked as returning: %+v", what, req)
		}
		if d := hostDocNow(t); d.Unattended || len(d.Allowed) != 0 {
			t.Fatalf("after %s: unattended %v, allowed %+v", what, d.Unattended, d.Allowed)
		}
	}

	// Disconnect, from the list of connected devices.
	_, r := u.allow(u.device, true)
	id := hostDocNow(t).Sessions[0].ID
	if err := DisconnectHostSession(id); err != nil {
		t.Fatal(err)
	}
	waitDoc(t, "no session", func(d hostDoc) bool { return len(d.Sessions) == 0 })
	r.conn.Close()
	asked("Disconnect")

	// Disconnect everyone (the notification's Stop does the same), while
	// the device is away: unattended idle.
	_, r = u.allow(u.device, false)
	u.gone(r)
	if d := hostDocNow(t); !d.Unattended {
		t.Fatal("not unattended after allowing again")
	}
	if err := DisconnectHostSession(0); err != nil {
		t.Fatal(err)
	}
	asked("Stop")

	// Host mode off and on again, with keeping across shares off: a new run
	// remembers nobody.
	if err := SetKeepAcrossShares(false); err != nil {
		t.Fatal(err)
	}
	_, r = u.allow(u.device, false)
	u.gone(r)
	StopHost()
	if d := hostDocNow(t); d.On || d.Unattended || len(d.Allowed) != 0 || d.ReadmitMinutes != ReadmitAlways {
		t.Fatalf("host mode off: %+v", d)
	}
	if err := StartHost(); err != nil {
		t.Fatal(err)
	}
	d := waitDoc(t, "the host again", func(d hostDoc) bool { return d.On && d.Password != "" })
	if d.Unattended || len(d.Allowed) != 0 {
		t.Fatalf("after host mode came back on: unattended %v, allowed %+v", d.Unattended, d.Allowed)
	}
	run, err := runningHost()
	if err != nil {
		t.Fatal(err)
	}
	u.addr, u.pw = run.h.Addr().String(), d.Password
	asked("turning host mode off")
}
