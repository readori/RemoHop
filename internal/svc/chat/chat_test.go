package chat

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/wire"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// rig is a viewer connected to a hub of its own.
type rig struct {
	hub    *Hub
	clk    *clock
	client *peer.Conn
}

func newRig(t *testing.T, o peertest.Options) *rig {
	t.Helper()
	clk := &clock{t: time.Unix(1_000_000, 0)}
	hub := NewHub()
	hub.now = clk.now
	reg := peer.NewRegistry()
	reg.Handle(Service, hub.Handler())
	client, _ := peertest.PairOpts(t, reg, o)
	return &rig{hub: hub, clk: clk, client: client}
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	return c
}

func (r *rig) open(t *testing.T) *Client {
	t.Helper()
	c, err := Open(ctx(t), r.client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// thread waits for the hub's only thread to satisfy ok.
func (r *rig) thread(t *testing.T, ok func(Thread) bool) Thread {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		ts := r.hub.Threads()
		if len(ts) == 1 && ok(ts[0]) {
			return ts[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("threads: %+v", ts)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRoundTrip(t *testing.T) {
	r := newRig(t, peertest.Options{})
	var hooked []string
	var mu sync.Mutex
	stop := r.hub.OnMessage(func(th Thread, m Message) {
		mu.Lock()
		hooked = append(hooked, m.Text)
		mu.Unlock()
	})
	defer stop()
	c := r.open(t)
	if c.Max() != MaxRunes {
		t.Fatalf("max %d", c.Max())
	}
	if err := c.Send(ctx(t), "  hello\r\nthere ‮ "); err != nil {
		t.Fatal(err)
	}
	th := r.thread(t, func(th Thread) bool { return len(th.Messages) == 1 })
	if m := th.Messages[0]; m.From != FromViewer || m.Text != "hello\nthere" {
		t.Fatalf("viewer's message: %+v", m)
	}
	if th.Unread != 1 || !th.Open || th.Ended {
		t.Fatalf("thread: %+v", th)
	}
	mu.Lock()
	if len(hooked) != 1 || hooked[0] != "hello\nthere" {
		t.Fatalf("OnMessage: %q", hooked)
	}
	mu.Unlock()
	if err := r.hub.MarkRead(th.Session); err != nil {
		t.Fatal(err)
	}
	if got := r.hub.Threads()[0].Unread; got != 0 {
		t.Fatalf("unread after MarkRead: %d", got)
	}

	if _, err := r.hub.Send(th.Session, "hi, go ahead 你好"); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-c.Messages():
		if m.Text != "hi, go ahead 你好" || m.At.IsZero() {
			t.Fatalf("host's message: %+v", m)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no message from the host")
	}
	if _, err := r.hub.Send(th.Session+1, "x"); !errors.Is(err, ErrNoThread) {
		t.Fatalf("send to nobody: %v", err)
	}

	// The viewer leaves: the thread stays, closed, and cannot be written to.
	c.Close()
	th = r.thread(t, func(th Thread) bool { return !th.Open })
	if _, err := r.hub.Send(th.Session, "still there?"); !errors.Is(err, ErrNotListening) {
		t.Fatalf("send to a closed chat: %v", err)
	}
	r.client.Close()
	r.thread(t, func(th Thread) bool { return th.Ended })
}

// TestSharedThread: two chat streams of one session are one thread; the
// host's reply reaches both.
func TestSharedThread(t *testing.T) {
	r := newRig(t, peertest.Options{})
	a, b := r.open(t), r.open(t)
	if err := a.Send(ctx(t), "from a"); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(ctx(t), "from b"); err != nil {
		t.Fatal(err)
	}
	th := r.thread(t, func(th Thread) bool { return len(th.Messages) == 2 })
	if _, err := r.hub.Send(th.Session, "both"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*Client{a, b} {
		select {
		case m := <-c.Messages():
			if m.Text != "both" {
				t.Fatalf("got %q", m.Text)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a stream did not get the reply")
		}
	}
}

// TestSeparateViewers: two sessions have separate threads; one viewer
// never sees the other's conversation.
func TestSeparateViewers(t *testing.T) {
	hub := NewHub()
	reg := peer.NewRegistry()
	reg.Handle(Service, hub.Handler())
	c1, _ := peertest.PairWith(t, reg)
	c2, _ := peertest.PairWith(t, reg)
	a, err := Open(ctx(t), c1)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(ctx(t), c2)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := a.Send(ctx(t), "secret of a"); err != nil {
		t.Fatal(err)
	}
	ts := hub.Threads()
	if len(ts) != 2 || ts[0].Session == ts[1].Session {
		t.Fatalf("threads: %+v", ts)
	}
	var ta Thread
	for _, th := range ts {
		if len(th.Messages) == 1 {
			ta = th
		}
	}
	if _, err := hub.Send(ta.Session, "for a only"); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-a.Messages():
		if m.Text != "for a only" {
			t.Fatalf("a got %q", m.Text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a got nothing")
	}
	select {
	case m := <-b.Messages():
		t.Fatalf("b got a's message %q", m.Text)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestLength(t *testing.T) {
	r := newRig(t, peertest.Options{})
	c := r.open(t)
	if err := c.Send(ctx(t), strings.Repeat("é", MaxRunes)); err != nil {
		t.Fatalf("%d characters: %v", MaxRunes, err)
	}
	if err := c.Send(ctx(t), strings.Repeat("é", MaxRunes+1)); !errors.Is(err, ErrTooLong) {
		t.Fatalf("%d characters: %v", MaxRunes+1, err)
	}
	if err := c.Send(ctx(t), " \n\t "); !errors.Is(err, ErrEmpty) {
		t.Fatalf("blank: %v", err)
	}
	// The host checks for itself, whatever the viewer's program does.
	long := strings.Repeat("a", MaxRunes+1)
	if err := sendUnchecked(t, c, 77, long); !errors.Is(err, ErrTooLong) {
		t.Fatalf("unchecked long message: %v", err)
	}
	if _, err := r.hub.Send(r.hub.Threads()[0].Session, long); !errors.Is(err, ErrTooLong) {
		t.Fatalf("host's long reply: %v", err)
	}
	if n := len(r.hub.Threads()[0].Messages); n != 1 {
		t.Fatalf("%d messages kept, want 1", n)
	}
}

// sendUnchecked sends text without Clean, as another program could, and
// returns the host's answer.
func sendUnchecked(t *testing.T, c *Client, id uint64, text string) error {
	t.Helper()
	ch := make(chan error, 1)
	c.mu.Lock()
	c.wait[id] = ch
	c.mu.Unlock()
	if err := c.write(message{ID: id, Text: &text}); err != nil {
		t.Fatal(err)
	}
	return waitAck(t, ch)
}

func waitAck(t *testing.T, ch chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("no answer from the host")
		return nil
	}
}

func TestRate(t *testing.T) {
	r := newRig(t, peertest.Options{})
	c := r.open(t)
	for i := range rateBurst {
		if err := c.Send(ctx(t), "quick"); err != nil {
			t.Fatalf("message %d: %v", i+1, err)
		}
	}
	if err := c.Send(ctx(t), "one too many"); !errors.Is(err, ErrTooFast) {
		t.Fatalf("over the limit: %v", err)
	}
	// A second stream of the same session shares the limit.
	c2 := r.open(t)
	if err := c2.Send(ctx(t), "other tab"); !errors.Is(err, ErrTooFast) {
		t.Fatalf("second stream: %v", err)
	}
	r.clk.advance(rateEvery)
	if err := c.Send(ctx(t), "later"); err != nil {
		t.Fatalf("after a second: %v", err)
	}
	if err := c.Send(ctx(t), "again"); !errors.Is(err, ErrTooFast) {
		t.Fatalf("one per second: %v", err)
	}
	if n := len(r.hub.Threads()[0].Messages); n != rateBurst+1 {
		t.Fatalf("%d messages kept, want %d", n, rateBurst+1)
	}
}

func TestInvalidUTF8(t *testing.T) {
	for _, s := range []string{"a\xffb", "a�b", "\xc3"} {
		if _, err := Clean(s); !errors.Is(err, ErrBadUTF8) {
			t.Errorf("Clean(%q): %v", s, err)
		}
	}
	r := newRig(t, peertest.Options{})
	c := r.open(t)
	ch := make(chan error, 1)
	c.mu.Lock()
	c.wait[9] = ch
	c.mu.Unlock()
	// Raw bytes, so that no JSON encoder repairs them on the way.
	body := []byte("{\"id\":9,\"text\":\"bad \xff\xfe byte\"}")
	var frame bytes.Buffer
	binary.Write(&frame, binary.BigEndian, uint32(len(body)))
	frame.Write(body)
	c.wmu.Lock()
	_, err := c.s.Write(frame.Bytes())
	c.wmu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := waitAck(t, ch); !errors.Is(err, ErrBadUTF8) {
		t.Fatalf("invalid bytes: %v", err)
	}
	// A lone surrogate escape decodes to U+FFFD.
	if err := sendUnchecked(t, c, 10, "x�"); !errors.Is(err, ErrBadUTF8) {
		t.Fatalf("U+FFFD: %v", err)
	}
	// The stream is still usable.
	if err := c.Send(ctx(t), "fine"); err != nil {
		t.Fatal(err)
	}
	if n := len(r.hub.Threads()[0].Messages); n != 1 {
		t.Fatalf("%d messages kept, want 1", n)
	}
}

// TestRefusedOpen: a host that refuses the stream for the chat feature
// gives ErrOff; one without the service, ErrUnsupported.
func TestRefusedOpen(t *testing.T) {
	r := newRig(t, peertest.Options{Authorize: func(service string) error {
		return errors.New(`the host does not allow chat (feature "chat" is switched off; its owner can allow it with ` + "`remohop config feature chat on`)")
	}})
	if _, err := Open(ctx(t), r.client); !errors.Is(err, ErrOff) {
		t.Fatalf("switched off: %v", err)
	}
	client, _ := peertest.PairWith(t, peer.NewRegistry())
	if _, err := Open(ctx(t), client); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("no service: %v", err)
	}
}

// TestViewerChecksHostText: the viewer checks the host's text too.
func TestViewerChecksHostText(t *testing.T) {
	reg := peer.NewRegistry()
	reg.Handle(Service, func(ctx context.Context, c *peer.Conn, s peer.Stream, raw json.RawMessage) error {
		wire.WriteJSON(s, message{Hello: &hello{Max: MaxRunes}})
		long := strings.Repeat("x", MaxRunes+1)
		wire.WriteJSON(s, message{Msg: &wireMsg{Text: long}})
		wire.WriteJSON(s, message{Msg: &wireMsg{Text: "\x1b]0;evil\x07ok"}})
		<-s.Context().Done()
		return nil
	})
	client, _ := peertest.PairWith(t, reg)
	c, err := Open(ctx(t), client)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case m := <-c.Messages():
		if m.Text != "]0;evilok" {
			t.Fatalf("got %q", m.Text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nothing")
	}
}

func TestHostChatCLI(t *testing.T) {
	r := newRig(t, peertest.Options{})
	c := r.open(t)
	if err := c.Send(ctx(t), "line one\nline two"); err != nil {
		t.Fatal(err)
	}
	session := r.thread(t, func(th Thread) bool { return len(th.Messages) == 1 }).Session
	call := func(op string, args, out any) error {
		switch op {
		case "chat-read":
			*out.(*readResult) = r.hub.since(args.(readArgs).After)
			return nil
		case "chat-send":
			a := args.(sendArgs)
			m, err := r.hub.Send(a.Session, a.Text)
			if err == nil {
				*out.(*Message) = m
			}
			return err
		}
		return errors.New("unknown op")
	}
	stdin, w := ioPipe()
	var stdout, stderr syncBuf
	env := &cli.Env{Stdin: stdin, Stdout: &stdout, Stderr: &stderr}
	done := make(chan int, 1)
	go func() { done <- hostChat(context.Background(), env, 0, 10*time.Millisecond, call) }()
	w.Write([]byte("/bogus\nhello back\n"))
	select {
	case m := <-c.Messages():
		if m.Text != "hello back" {
			t.Fatalf("viewer got %q", m.Text)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the reply did not arrive; stderr: %s", stderr.String())
	}
	w.Write([]byte("/quit\n"))
	if code := <-done; code != cli.ExitOK {
		t.Fatalf("exit %d", code)
	}
	out := stdout.String()
	first := fmt.Sprintf("%d %s> line one\n", session, r.hub.Threads()[0].Name)
	cont := strings.Repeat(" ", len(first)-len("line one\n")) + "line two\n"
	if !strings.Contains(out, first+cont) {
		t.Fatalf("stdout: %q", out)
	}
	if strings.Contains(out, "you> hello back") {
		t.Fatalf("own message echoed: %q", out)
	}
	if !strings.Contains(stderr.String(), "unknown command") {
		t.Fatalf("stderr: %q", stderr.String())
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func ioPipe() (*io.PipeReader, *io.PipeWriter) { return io.Pipe() }

// TestSummariesAndMessages: summaries carry no text; messages are fetched
// per thread after a number.
func TestSummariesAndMessages(t *testing.T) {
	r := newRig(t, peertest.Options{})
	c := r.open(t)
	for _, s := range []string{"one", "two", "three"} {
		if err := c.Send(ctx(t), s); err != nil {
			t.Fatal(err)
		}
	}
	th := r.thread(t, func(th Thread) bool { return len(th.Messages) == 3 })
	sum := r.hub.Summaries()
	if len(sum) != 1 || sum[0].Messages != nil || sum[0].Last != th.Messages[2].N || sum[0].LastAt == 0 || sum[0].Unread != 3 {
		t.Fatalf("summary: %+v", sum)
	}
	ms, err := r.hub.Messages(th.Session, th.Messages[0].N)
	if err != nil || len(ms) != 2 || ms[0].Text != "two" {
		t.Fatalf("messages after the first: %+v %v", ms, err)
	}
	if _, err := r.hub.Messages(th.Session+1, 0); !errors.Is(err, ErrNoThread) {
		t.Fatalf("no thread: %v", err)
	}
}

// TestByteCap: the hub keeps at most keepBytes of text, dropping the
// oldest messages first, across threads.
func TestByteCap(t *testing.T) {
	h := NewHub()
	a := &thread{Thread: Thread{Session: 1}, streams: map[*hostStream]struct{}{}}
	b := &thread{Thread: Thread{Session: 2}, streams: map[*hostStream]struct{}{}}
	h.threads = []*thread{a, b}
	big := strings.Repeat("x", 6000)
	h.mu.Lock()
	for i := range 400 {
		th := a
		if i%2 == 1 {
			th = b
		}
		h.addLocked(th, FromViewer, big)
	}
	total := 0
	for _, th := range h.threads {
		for _, m := range th.Messages {
			total += len(m.Text)
		}
	}
	bytes, first := h.bytes, min(a.Messages[0].N, b.Messages[0].N)
	h.mu.Unlock()
	if total != bytes || total > keepBytes || total < keepBytes-6000 {
		t.Fatalf("kept %d bytes (counted %d), cap %d", total, bytes, keepBytes)
	}
	if want := uint64(400 - keepBytes/6000 + 1); first != want {
		t.Fatalf("oldest kept is %d, want %d", first, want)
	}
}

// TestSendToStalledViewer: a viewer whose queue is full is dropped, and the
// host's message is neither reported sent nor kept.
func TestSendToStalledViewer(t *testing.T) {
	h := NewHub()
	stopped := false
	st := &hostStream{out: make(chan message), stop: func() { stopped = true }} // never read
	th := &thread{Thread: Thread{Session: 7}, streams: map[*hostStream]struct{}{st: {}}}
	h.threads = []*thread{th}
	if _, err := h.Send(7, "hello?"); !errors.Is(err, ErrNotListening) {
		t.Fatalf("send to a stalled viewer: %v", err)
	}
	if !stopped || len(th.Messages) != 0 {
		t.Fatalf("stopped %v, kept %d", stopped, len(th.Messages))
	}
}

func TestHostCommand(t *testing.T) {
	for _, c := range []struct {
		line, cmd, args, text string
	}{
		{"/to 3", "/to", "3", ""},
		{"  /list ", "/list", "", ""},
		{"/today is fine", "/today", "is fine", ""},
		{"//etc/hosts is the file", "", "", "/etc/hosts is the file"},
		{"hello /to 3", "", "", "hello /to 3"},
	} {
		cmd, args, text := hostCommand(c.line)
		if cmd != c.cmd || strings.Join(args, " ") != c.args || text != c.text {
			t.Errorf("%q: %q %q %q", c.line, cmd, args, text)
		}
	}
}

// TestInputTooLong: a line longer than a message ends the chat with a
// message, not silently.
func TestInputTooLong(t *testing.T) {
	var stderr syncBuf
	env := &cli.Env{Stdin: strings.NewReader(strings.Repeat("x", MaxMessage+10) + "\n"), Stdout: io.Discard, Stderr: &stderr}
	call := func(op string, args, out any) error {
		if op == "chat-read" {
			*out.(*readResult) = readResult{}
		}
		return nil
	}
	if code := hostChat(context.Background(), env, 0, time.Hour, call); code != cli.ExitError || !strings.Contains(stderr.String(), "longer than a message") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}
