package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
)

// provStream is a peer.Stream whose writes land in a channel; with stall
// set, writes block until the stream is closed.
type provStream struct {
	ctx    context.Context
	cancel context.CancelFunc
	out    chan []byte
	stall  bool
}

func newProvStream(stall bool) *provStream {
	ctx, cancel := context.WithCancel(context.Background())
	return &provStream{ctx: ctx, cancel: cancel, out: make(chan []byte, 1024), stall: stall}
}

func (p *provStream) Read([]byte) (int, error) { <-p.ctx.Done(); return 0, context.Canceled }
func (p *provStream) Write(b []byte) (int, error) {
	if p.stall {
		<-p.ctx.Done()
		return 0, context.Canceled
	}
	p.out <- append([]byte(nil), b...)
	return len(b), nil
}
func (p *provStream) Close() error                     { p.cancel(); return nil }
func (p *provStream) CloseWrite() error                { return nil }
func (p *provStream) Reset()                           { p.cancel() }
func (p *provStream) Context() context.Context         { return p.ctx }
func (p *provStream) SetDeadline(time.Time) error      { return nil }
func (p *provStream) SetReadDeadline(time.Time) error  { return nil }
func (p *provStream) SetWriteDeadline(time.Time) error { return nil }

var _ peer.Stream = (*provStream)(nil)

// frame reads the next frame written to the stream.
func (p *provStream) frame(t *testing.T) (byte, []byte) {
	t.Helper()
	select {
	case b := <-p.out:
		return b[4], b[5:]
	case <-time.After(3 * time.Second):
		t.Fatal("no frame")
	}
	return 0, nil
}

func serveAsync(h *ProvidedAudio, s *provStream, req string) chan error {
	done := make(chan error, 1)
	go func() { done <- h.Serve(context.Background(), nil, s, json.RawMessage(req)) }()
	return done
}

func waitListeners(t *testing.T, h *ProvidedAudio, n int) {
	t.Helper()
	for i := 0; i < 300 && h.Listeners() != n; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if h.Listeners() != n {
		t.Fatalf("listeners = %d, want %d", h.Listeners(), n)
	}
}

func checkHello(t *testing.T, s *provStream) {
	t.Helper()
	typ, body := s.frame(t)
	var h AudioHello
	if typ != frameHello || json.Unmarshal(body, &h) != nil {
		t.Fatalf("want hello, got %q %s", typ, body)
	}
	if h.Codec != "opus" || h.SampleRate != 48000 || h.Channels != 1 || h.FrameMS != 20 || h.Source != "phone microphone" {
		t.Fatalf("hello = %+v", h)
	}
}

func TestProvidedAudioViewers(t *testing.T) {
	var starts, stops atomic.Int32
	h := NewProvidedAudio(ProvidedAudioConfig{
		Start: func(ch, ms int) error {
			if ch != 1 || ms != 20 {
				t.Errorf("Start(%d,%d)", ch, ms)
			}
			starts.Add(1)
			return nil
		},
		Stop: func() { stops.Add(1) },
	})
	a, b := newProvStream(false), newProvStream(false)
	da := serveAsync(h, a, `{}`)
	waitListeners(t, h, 1)
	db := serveAsync(h, b, `{}`)
	waitListeners(t, h, 2)
	checkHello(t, a)
	checkHello(t, b)
	if starts.Load() != 1 {
		t.Fatalf("starts = %d", starts.Load())
	}
	base := time.Now()
	for i := 0; i < 3; i++ {
		h.Push([]byte{byte(i), 1, 2}, base.Add(time.Duration(i)*time.Millisecond))
	}
	for _, s := range []*provStream{a, b} {
		for i := 0; i < 3; i++ {
			typ, p := s.frame(t)
			if typ != frameAudio || len(p) != audioHeaderLen+3 {
				t.Fatalf("frame %q len %d", typ, len(p))
			}
			seq := uint32(p[0])<<24 | uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
			var cap uint64
			for _, c := range p[4:12] {
				cap = cap<<8 | uint64(c)
			}
			if seq != uint32(i+1) || int64(cap) != base.Add(time.Duration(i)*time.Millisecond).UnixMicro() || p[12] != byte(i) {
				t.Fatalf("seq %d cap %d data %d for packet %d", seq, cap, p[12], i)
			}
		}
	}
	a.Close()
	<-da
	if stops.Load() != 0 {
		t.Fatal("stopped with a listener left")
	}
	b.Close()
	<-db
	if stops.Load() != 1 {
		t.Fatalf("stops = %d", stops.Load())
	}
}

func TestProvidedAudioStalledViewer(t *testing.T) {
	h := NewProvidedAudio(ProvidedAudioConfig{})
	stalled, ok := newProvStream(true), newProvStream(false)
	d1 := serveAsync(h, stalled, `{}`)
	d2 := serveAsync(h, ok, `{}`)
	waitListeners(t, h, 2)
	checkHello(t, ok)
	pushed := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			h.Push([]byte{1}, time.Now())
			if i%50 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
		close(pushed)
	}()
	select {
	case <-pushed:
	case <-time.After(3 * time.Second):
		t.Fatal("Push blocked")
	}
	typ, _ := ok.frame(t)
	if typ != frameAudio {
		t.Fatalf("frame %q", typ)
	}
	stalled.Close()
	ok.Close()
	<-d1
	<-d2
}

func TestProvidedAudioDropsOld(t *testing.T) {
	h := NewProvidedAudio(ProvidedAudioConfig{})
	s := newProvStream(false)
	d := serveAsync(h, s, `{}`)
	waitListeners(t, h, 1)
	checkHello(t, s)
	h.Push([]byte{9}, time.Now().Add(-audioMaxAge-time.Second))
	h.Push([]byte{7}, time.Now())
	typ, p := s.frame(t)
	if typ != frameAudio || p[audioHeaderLen] != 7 || p[3] != 1 {
		t.Fatalf("got %q % x", typ, p)
	}
	s.Close()
	<-d
}

func TestProvidedAudioProbeAndClose(t *testing.T) {
	var starts atomic.Int32
	h := NewProvidedAudio(ProvidedAudioConfig{Start: func(int, int) error { starts.Add(1); return nil }})
	p := newProvStream(false)
	if err := <-serveAsync(h, p, `{"probe":true}`); err != nil {
		t.Fatal(err)
	}
	checkHello(t, p)
	if starts.Load() != 0 || h.Listeners() != 0 {
		t.Fatal("probe subscribed")
	}
	s := newProvStream(false)
	d := serveAsync(h, s, `{}`)
	waitListeners(t, h, 1)
	checkHello(t, s)
	boom := errors.New("boom")
	h.CloseAll(boom)
	typ, body := s.frame(t)
	var m errorMsg
	json.Unmarshal(body, &m)
	if typ != frameError || m.Error != "boom" || <-d == nil {
		t.Fatalf("got %q %s", typ, body)
	}
	late := newProvStream(false)
	if err := <-serveAsync(h, late, `{}`); err == nil {
		t.Fatal("new request accepted")
	}
	late.frame(t)
	h.Reopen()
	var wg sync.WaitGroup
	wg.Add(1)
	s2 := newProvStream(false)
	go func() { defer wg.Done(); <-serveAsync(h, s2, `{}`) }()
	waitListeners(t, h, 1)
	s2.Close()
	wg.Wait()
}

// TestViewerPlaysAPhoneHostsMonoSound: a viewer opens the sound of a phone
// host (provided audio, 1 channel) and gets its packets. Viewers used to
// accept only stereo and refused every phone with "unsupported audio".
func TestViewerPlaysAPhoneHostsMonoSound(t *testing.T) {
	h := NewProvidedAudio(ProvidedAudioConfig{
		Channels: 1,
		Source:   "phone microphone",
		Start:    func(int, int) error { return nil },
		Stop:     func() {},
	})
	reg := peer.NewRegistry()
	reg.Handle(AudioServiceName, h.Serve)
	client, _ := peertest.PairWith(t, reg)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, err := OpenAudio(ctx, client, AudioOptions{})
	if err != nil {
		t.Fatalf("open a phone's sound: %v", err)
	}
	defer a.Close()
	if hello := a.Hello(); hello.Channels != 1 || hello.Source != "phone microphone" {
		t.Fatalf("hello = %+v", hello)
	}
	waitListeners(t, h, 1)
	h.Push([]byte{0xF8, 0xFF, 0xFE}, time.Now())
	p, err := a.Next(ctx)
	if err != nil || p.Seq != 1 {
		t.Fatalf("packet %+v, %v", p, err)
	}
}
