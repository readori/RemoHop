package web

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/svc/desktop"
	"github.com/readori/RemoHop/internal/wire"
)

// fakeTalk plays the host's talk service: it answers with a hello, or
// with refusal, and records the packets that arrive.
type fakeTalk struct {
	mu      sync.Mutex
	refusal map[string]string // the 'E' frame instead of a hello
	opts    []desktop.TalkOptions
	pkts    chan []byte
	ended   chan struct{}
	// failAfter, when set, ends the talk with that error after the first
	// packet.
	failAfter map[string]string
}

func (f *fakeTalk) serve(ctx context.Context, c *peer.Conn, s peer.Stream, req json.RawMessage) error {
	defer func() { f.ended <- struct{}{} }()
	var o desktop.TalkOptions
	peer.DecodeReq(req, &o)
	f.mu.Lock()
	f.opts = append(f.opts, o)
	refusal, failAfter := f.refusal, f.failAfter
	f.mu.Unlock()
	if refusal != nil {
		b, _ := json.Marshal(refusal)
		return wire.WriteFrame(s, 'E', b)
	}
	b, _ := json.Marshal(desktop.TalkHello{Output: "test speakers"})
	if err := wire.WriteFrame(s, 'H', b); err != nil {
		return err
	}
	for {
		typ, p, err := wire.ReadFrame(s, nil)
		if err != nil {
			return nil
		}
		if typ == 'T' {
			f.pkts <- p
			if failAfter != nil {
				b, _ := json.Marshal(failAfter)
				return wire.WriteFrame(s, 'E', b)
			}
		}
	}
}

func (f *fakeTalk) packet(t *testing.T) []byte {
	t.Helper()
	select {
	case p := <-f.pkts:
		return p
	case <-time.After(10 * time.Second):
		t.Fatal("no talk packet reached the host")
		return nil
	}
}

func (f *fakeTalk) waitEnded(t *testing.T, what string) {
	t.Helper()
	select {
	case <-f.ended:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: the host's talk stream did not end", what)
	}
}

// The page's microphone reaches the host: talk{on} opens the host's talk
// service with the page's sound format and answers with its hello; each
// binary 'T' message goes to the host as one packet, numbered; talk off,
// and switching to view only, end the host's stream. Packets without a
// talk are dropped, and the host's refusals and its own end reach the page
// with their codes.
func TestDesktopBridgeTalk(t *testing.T) {
	_, reg := newFakeDesktop(t, desktop.Hello{Input: true, Talk: true})
	ft := &fakeTalk{pkts: make(chan []byte, 64), ended: make(chan struct{}, 8)}
	reg.Handle(desktop.TalkServiceName, ft.serve)
	r := newRigServing(t, peertest.Options{}, reg)
	ws := openDesk(t, r)
	readControl(t, ws, "hello")
	sendBin := func(b []byte) {
		t.Helper()
		if err := websocket.Message.Send(ws, b); err != nil {
			t.Fatal(err)
		}
	}
	sendBin([]byte("Tearly")) // no talk yet: dropped

	sendTerm(t, ws, map[string]any{"type": "talk", "on": true, "sample_rate": 44100, "channels": 1})
	m := readControl(t, ws, "talk")
	if h, _ := m["talk"].(map[string]any); m["on"] != true || h["output"] != "test speakers" {
		t.Fatalf("talk %v", m)
	}
	ft.mu.Lock()
	o := ft.opts[0]
	ft.mu.Unlock()
	if o.SampleRate != 44100 || o.Channels != 1 || o.Codec != "opus" {
		t.Fatalf("the host was asked for %+v", o)
	}
	sendBin([]byte("Xnot talk"))
	sendBin([]byte("Topus1"))
	sendBin([]byte("Topus2"))
	for n := uint32(1); n <= 2; n++ {
		p := ft.packet(t)
		if binary.BigEndian.Uint32(p) != n || string(p[4:]) != "opus"+string(rune('0'+n)) {
			t.Fatalf("packet %d: %q", n, p)
		}
	}
	sendTerm(t, ws, map[string]any{"type": "talk", "on": false})
	ft.waitEnded(t, "talk off")

	// View only ends a talk, and refuses a new one.
	sendTerm(t, ws, map[string]any{"type": "talk", "on": true})
	readControl(t, ws, "talk")
	sendTerm(t, ws, map[string]any{"type": "view_only", "on": true})
	ft.waitEnded(t, "view only")
	sendTerm(t, ws, map[string]any{"type": "talk", "on": true})
	if m := readControl(t, ws, "talk"); m["on"] == true || m["code"] != desktop.TalkNoControl {
		t.Fatalf("talk in view only: %v", m)
	}
	sendTerm(t, ws, map[string]any{"type": "view_only", "on": false})

	// The host refuses: its code and words reach the page.
	ft.mu.Lock()
	ft.refusal = map[string]string{"error": "talking to this computer is switched off", "code": desktop.TalkOff}
	ft.mu.Unlock()
	sendTerm(t, ws, map[string]any{"type": "talk", "on": true})
	if m := readControl(t, ws, "talk"); m["on"] == true || m["code"] != desktop.TalkOff || m["error"] != "talking to this computer is switched off" {
		t.Fatalf("refused talk: %v", m)
	}
	ft.waitEnded(t, "refused")

	// The host ends the talk itself.
	ft.mu.Lock()
	ft.refusal = nil
	ft.failAfter = map[string]string{"error": "playing on the host stopped: no device", "code": desktop.TalkFailed}
	ft.mu.Unlock()
	sendTerm(t, ws, map[string]any{"type": "talk", "on": true})
	readControl(t, ws, "talk")
	sendBin([]byte("Topus"))
	ft.packet(t)
	if m := readControl(t, ws, "talk_end"); m["code"] != desktop.TalkFailed || m["error"] != "playing on the host stopped: no device" {
		t.Fatalf("talk_end %v", m)
	}
}
