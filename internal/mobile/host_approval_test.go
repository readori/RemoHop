package mobile

import (
	"context"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
)

// A waiting request carries the host's own deadline, which the app's
// countdown follows: HostRequestLeftMillis agrees with it, HoldHostRequest
// (the owner tapped Allow and Android's screen recording prompt follows)
// moves it, and once it has passed the request is gone: no answer, hold or
// countdown applies to it any more.
func TestHostRequestDeadline(t *testing.T) {
	const ask = 1500 * time.Millisecond
	_, _, l, addr := startPhoneHostWith(t, func(c *hostd.Config) { c.AskTimeout = ask })
	pw := hostDocNow(t).Password
	device := t.TempDir()

	start := time.Now()
	req, out := login(t, l, addr, pw, device)
	deadline := time.UnixMilli(req.Deadline)
	if d := deadline.Sub(start); d < ask-100*time.Millisecond || d > ask+time.Second {
		t.Fatalf("deadline %v after the login started, want about %v (request %+v)", d, ask, req)
	}
	if req.Left < 1 || req.Left > 2 {
		t.Fatalf("left %d s, want 1 or 2", req.Left)
	}
	if left := HostRequestLeftMillis(req.N); left <= 0 || left > ask.Milliseconds() {
		t.Fatalf("HostRequestLeftMillis %d, want 1..%d", left, ask.Milliseconds())
	}
	if d := waitDoc(t, "the request", func(d hostDoc) bool { return len(d.Requests) == 1 }); d.Requests[0].Deadline != req.Deadline {
		t.Fatalf("state's deadline %d, the request's %d", d.Requests[0].Deadline, req.Deadline)
	}

	// The owner is answering: it waits on past the ask timeout.
	if err := HoldHostRequest(req.N); err != nil {
		t.Fatal(err)
	}
	d := waitDoc(t, "the later deadline", func(d hostDoc) bool { return len(d.Requests) == 1 && d.Requests[0].Deadline > req.Deadline })
	if held := time.UnixMilli(d.Requests[0].Deadline).Sub(time.Now()); held < 20*time.Second || held > HostAnswerHold+time.Second {
		t.Fatalf("held for %v, want about %v", held, HostAnswerHold)
	}
	time.Sleep(time.Until(deadline) + 300*time.Millisecond)
	if left := HostRequestLeftMillis(req.N); left < 20000 {
		t.Fatalf("after the first deadline: %d ms left, want the hold", left)
	}
	if err := DecideHostRequest(req.N, true, false); err != nil {
		t.Fatalf("allowed after the first deadline, within the hold: %v", err)
	}
	r := <-out
	if r.err != nil {
		t.Fatal(r.err)
	}
	// The viewer goes first, then the owner ends them all: the device it
	// allowed asks again (it kept its readmission when its own close
	// landed first, and the next login got in unasked, now and then in CI).
	r.conn.Close()
	waitDoc(t, "no session", func(d hostDoc) bool { return len(d.Sessions) == 0 })
	DisconnectHostSession(0)

	// Nobody answers: at the deadline it is gone, and a late answer or
	// hold is refused.
	req, out = login(t, l, addr, pw, device)
	if r := <-out; r.err == nil {
		r.conn.Close()
		t.Fatal("an unanswered request was let in")
	}
	if left := HostRequestLeftMillis(req.N); left != 0 {
		t.Fatalf("expired request: %d ms left", left)
	}
	if err := HoldHostRequest(req.N); err == nil {
		t.Fatal("an expired request was held")
	}
	if err := DecideHostRequest(req.N, true, true); err == nil {
		t.Fatal("an expired request was allowed")
	}
	if d := hostDocNow(t); len(d.Requests) != 0 || len(d.Sessions) != 0 {
		t.Fatalf("after expiry: requests %+v, sessions %+v", d.Requests, d.Sessions)
	}
}

// A device the owner allowed in this sharing comes back without being
// asked only while the screen is shared. When the app says the sharing has
// ended, its next login is a request like any other (marked returning,
// with the control it had), so the owner starts the sharing again by
// allowing it, rather than the device getting a session with no picture.
// Control the owner gave it stays across a silent return, also when it was
// given from the list of connected devices after a view-only login.
func TestHostModeReadmitNeedsSharing(t *testing.T) {
	_, _, l, addr := startPhoneHost(t)
	pw := hostDocNow(t).Password
	device := t.TempDir()
	quick := func() dialed {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c, err := dial.Dial(ctx, addr, dial.Options{Password: pw, Dir: device})
		return dialed{c, err}
	}
	gone := func(c dialed) {
		t.Helper()
		c.conn.Close()
		waitDoc(t, "no session", func(d hostDoc) bool { return len(d.Sessions) == 0 })
	}
	noRequest := func() {
		t.Helper()
		select {
		case q := <-l.requests:
			t.Fatalf("the owner was asked: %s", q)
		default:
		}
	}

	SetHostScreenSharing(true)
	req, out := login(t, l, addr, pw, device)
	if req.Returning || req.Control {
		t.Fatalf("a first request marked returning: %+v", req)
	}
	if err := DecideHostRequest(req.N, true, false); err != nil {
		t.Fatal(err)
	}
	r := <-out
	if r.err != nil {
		t.Fatal(r.err)
	}
	d := waitDoc(t, "the session", func(d hostDoc) bool { return len(d.Sessions) == 1 })
	if s := d.Sessions[0]; s.Control || s.Since <= 0 || time.Since(time.UnixMilli(s.Since)) > 10*time.Second {
		t.Fatalf("view-only session %+v", s)
	}
	// The owner allows control from the list of connected devices.
	if err := SetHostSessionControl(d.Sessions[0].ID, true); err != nil {
		t.Fatal(err)
	}
	gone(r)

	// Sharing on: back silently, with the control it was given.
	again := quick()
	if again.err != nil {
		t.Fatalf("not let in again while sharing: %v", again.err)
	}
	d = waitDoc(t, "the session again", func(d hostDoc) bool { return len(d.Sessions) == 1 })
	if !d.Sessions[0].Control || len(d.Requests) != 0 {
		t.Fatalf("readmitted %+v, requests %+v", d.Sessions, d.Requests)
	}
	noRequest()
	gone(again)

	// Sharing off: asked, as returning with control.
	SetHostScreenSharing(false)
	req, out = login(t, l, addr, pw, device)
	if !req.Returning || !req.Control || req.Left < 50 {
		t.Fatalf("request after the sharing ended: %+v", req)
	}
	d = waitDoc(t, "the request listed", func(d hostDoc) bool { return len(d.Requests) == 1 })
	if q := d.Requests[0]; q.N != req.N || !q.Returning || !q.Control {
		t.Fatalf("listed %+v", q)
	}
	if len(d.Sessions) != 0 {
		t.Fatalf("let in before the owner answered: %+v", d.Sessions)
	}
	SetHostScreenSharing(true) // the owner allowed screen recording
	if err := DecideHostRequest(req.N, true, true); err != nil {
		t.Fatal(err)
	}
	if r = <-out; r.err != nil {
		t.Fatal(r.err)
	}
	d = waitDoc(t, "the session", func(d hostDoc) bool { return len(d.Sessions) == 1 })
	if !d.Sessions[0].Control {
		t.Fatalf("allowed with control: %+v", d.Sessions[0])
	}
	gone(r)

	// Answered view-only this time: that is what it comes back with.
	SetHostScreenSharing(false)
	req, out = login(t, l, addr, pw, device)
	if !req.Returning || !req.Control {
		t.Fatalf("request: %+v", req)
	}
	if err := DecideHostRequest(req.N, true, false); err != nil {
		t.Fatal(err)
	}
	if r = <-out; r.err != nil {
		t.Fatal(r.err)
	}
	gone(r)
	req, out = login(t, l, addr, pw, device)
	if !req.Returning || req.Control {
		t.Fatalf("after a view-only answer: %+v", req)
	}
	DecideHostRequest(req.N, false, false)
	if r := <-out; r.err == nil {
		r.conn.Close()
		t.Fatal("a denied login connected")
	}
}
