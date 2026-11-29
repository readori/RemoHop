package hostd_test

import (
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
)

// A request carries its deadline from the moment its owner is told, and
// the owner can ask for a little more time once (ExtendApproval): the
// request then waits until the new deadline, and no longer than the ask
// timeout plus DefaultAskTimeout in all.
func TestApprovalDeadlineAndExtension(t *testing.T) {
	const ask = 600 * time.Millisecond
	asked := make(chan hostd.Approval, 4)
	h, _ := ownedHost(t, hostd.Config{AskTimeout: ask, OnApproval: func(a hostd.Approval) { asked <- a }})
	set(t, hostd.SettingAsk, "on")
	opts := dial.Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals}
	login := func() chan error {
		out := make(chan error, 1)
		go func() {
			c, err := dial.Dial(testCtx(t), h.Addr().String(), opts)
			if err == nil {
				c.Close()
			}
			out <- err
		}()
		return out
	}

	// Unanswered: refused at its deadline, which the owner saw.
	out := login()
	a := <-asked
	if d := a.Deadline.Sub(a.Since); d < ask-50*time.Millisecond || d > ask+200*time.Millisecond {
		t.Fatalf("deadline %v after the request started, want about %v", d, ask)
	}
	if p := h.Pending(); len(p) != 1 || !p[0].Deadline.Equal(a.Deadline) {
		t.Fatalf("pending %+v, want the deadline %v", p, a.Deadline)
	}
	if err := <-out; auth.CodeOf(err) != auth.CodeDenied {
		t.Fatalf("unanswered login: %v", err)
	}
	if late := time.Since(a.Deadline); late < 0 || late > time.Second {
		t.Fatalf("refused %v after its deadline", late)
	}
	if _, err := h.ExtendApproval(a.N, time.Second); err == nil {
		t.Fatal("a request that timed out was extended")
	}

	// Extended: it waits past the ask timeout, and an answer then counts.
	out = login()
	a = <-asked
	until, err := h.ExtendApproval(a.N, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if d := until.Sub(a.Since); d < 1900*time.Millisecond || d > 2500*time.Millisecond {
		t.Fatalf("extended to %v after the start, want about 2 s", d)
	}
	if p := h.Pending(); len(p) != 1 || !p[0].Deadline.Equal(until) {
		t.Fatalf("pending %+v, want the new deadline %v", p, until)
	}
	time.Sleep(ask + 300*time.Millisecond)
	if len(h.Pending()) != 1 {
		t.Fatal("the extended request was refused at the old deadline")
	}
	if err := h.Decide(a.N, true); err != nil {
		t.Fatal(err)
	}
	if err := <-out; err != nil {
		t.Fatalf("login allowed after the old deadline: %v", err)
	}

	// Never beyond the ask timeout plus DefaultAskTimeout, and never
	// shorter than it was.
	out = login()
	a = <-asked
	until, err = h.ExtendApproval(a.N, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if max := a.Since.Add(ask + hostd.DefaultAskTimeout); until.After(max) {
		t.Fatalf("extended to %v, beyond %v", until, max)
	}
	if again, _ := h.ExtendApproval(a.N, time.Millisecond); !again.Equal(until) {
		t.Fatalf("a shorter extension moved the deadline from %v to %v", until, again)
	}
	h.Decide(a.N, false)
	if err := <-out; auth.CodeOf(err) != auth.CodeDenied {
		t.Fatalf("denied login: %v", err)
	}
}
