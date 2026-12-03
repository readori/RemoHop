package desktop

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
)

// A Linux host does not offer privacy mode and says why; the client does
// not even send the control.
func TestPrivacyUnsupportedLinux(t *testing.T) {
	startXvfb(t, 320, 240)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	h := sess.Hello()
	if h.Privacy || !strings.Contains(h.Unsupported[ControlPrivacy], "Linux") {
		t.Fatalf("privacy %v, unsupported %q", h.Privacy, h.Unsupported[ControlPrivacy])
	}
	if err := sess.Privacy(ctx, true); err == nil || !strings.Contains(err.Error(), "Linux") {
		t.Fatalf("privacy on: %v", err)
	}
	if err := sess.Privacy(ctx, false); err != nil {
		t.Fatalf("privacy off on a host without it: %v", err)
	}
}

// The fail-safe, end to end on a real host session with a fake cover: the
// cover comes down when the client closes the session, and when the
// connection to the host drops without a word.
func TestPrivacyFailSafeXvfb(t *testing.T) {
	startXvfb(t, 320, 240)
	f := useFakeCover(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	for _, how := range []string{"session closed", "connection dropped"} {
		client, _ := peertest.Pair(t)
		sess, err := Open(ctx, client, Options{FPS: 10})
		if err != nil {
			t.Fatal(err)
		}
		if h := sess.Hello(); !h.Privacy || h.PrivacyOn || h.Unsupported[ControlPrivacy] != "" {
			t.Fatalf("%s: hello privacy %v, on %v, unsupported %q", how, h.Privacy, h.PrivacyOn, h.Unsupported[ControlPrivacy])
		}
		if err := sess.Privacy(ctx, true); err != nil {
			t.Fatalf("%s: privacy on: %v", how, err)
		}
		if !f.isUp() {
			t.Fatalf("%s: the cover is not up", how)
		}
		switch how {
		case "session closed":
			// Off and on again first: the switch works both ways.
			if err := sess.Privacy(ctx, false); err != nil || f.isUp() {
				t.Fatalf("privacy off: %v, up %v", err, f.isUp())
			}
			if err := sess.Privacy(ctx, true); err != nil {
				t.Fatal(err)
			}
			sess.Close()
		case "connection dropped":
			client.Close()
		}
		waitDown(t, f, "after "+how)
	}
	if ups, downs := f.counts(); ups != 3 || downs != 3 {
		t.Fatalf("cover up %d times, down %d times", ups, downs)
	}
}

// A view-only session gets no privacy switch, and the host refuses the
// control if it is sent anyway.
func TestPrivacyViewOnlyXvfb(t *testing.T) {
	startXvfb(t, 320, 240)
	f := useFakeCover(t)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 10, ViewOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if h := sess.Hello(); h.Privacy || !strings.Contains(h.Unsupported[ControlPrivacy], "input is off") {
		t.Fatalf("view-only hello: privacy %v, unsupported %q", h.Privacy, h.Unsupported[ControlPrivacy])
	}
	// Bypass the client's own checks: the host must refuse.
	if err := sess.call(ctx, Control{Type: ctlPrivacy, On: true}); err == nil || !strings.Contains(err.Error(), "input is off") {
		t.Fatalf("host accepted privacy from a view-only session: %v", err)
	}
	if f.isUp() {
		t.Fatal("the cover went up for a view-only session")
	}
}

// The host ends privacy mode on its own (its session locked): the client
// is told at once in a stats message (not with the next Hello, which waits
// for a key frame that a capture restarting on the secure desktop holds
// up), the encoder is not restarted for it, and the picture goes on.
func TestPrivacyEndedStatsXvfb(t *testing.T) {
	startXvfb(t, 320, 240)
	f := useFakeCover(t)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.Privacy(ctx, true); err != nil {
		t.Fatal(err)
	}
	gen := sess.Hello().Generation
	// Let a regular stats frame go first, so that the next one is not
	// simply the periodic one.
	for {
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Stats != nil {
			break
		}
	}
	ended := time.Now()
	f.end(PrivacyEndedLocked)
	for {
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatalf("no stats saying privacy ended: %v", err)
		}
		if ev.Hello != nil && ev.Hello.Generation != gen {
			t.Fatalf("the encoder was restarted for the end of privacy mode (generation %d -> %d)", gen, ev.Hello.Generation)
		}
		if ev.Stats == nil || ev.Stats.PrivacyEnded == "" {
			continue
		}
		if ev.Stats.PrivacyEnded != PrivacyEndedLocked {
			t.Fatalf("privacy ended %q", ev.Stats.PrivacyEnded)
		}
		if d := time.Since(ended); d > 700*time.Millisecond {
			t.Fatalf("told after %v, not at once (stats go every %v)", d, statsEvery)
		}
		break
	}
	waitDown(t, f, "after the session locked")
	for {
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatalf("no picture after privacy ended: %v", err)
		}
		if ev.Stats != nil && ev.Stats.PrivacyEnded != "" {
			t.Fatal("told twice")
		}
		if ev.Frame != nil {
			break
		}
	}
}

// Through a real session: a locked host refuses privacy mode with the
// reason, and the client's switch stays off.
func TestPrivacyRefusedWhileLockedXvfb(t *testing.T) {
	startXvfb(t, 320, 240)
	f := useFakeCover(t)
	fakeBlocked(t)(PrivacyEndedLocked)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.Privacy(ctx, true); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("privacy on while locked: %v", err)
	}
	if f.isUp() {
		t.Fatal("the cover went up on a locked host")
	}
}
