package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/wire"
)

// A provided audio source is the audio counterpart of a provided screen:
// native code (the phone's microphone and an Opus encoder) hands over Opus
// packets with their capture time and this hub fans them out to every
// viewer of the "desktop.audio" service, using the same wire protocol as
// the ffmpeg host: an AudioHello, then 'A' frames.
//
// Every viewer has its own bounded queue (the oldest packet goes when it is
// full) and its own sequence counter, so a viewer that stops reading
// delays neither the others nor the pusher.

// providedAudioQueue is how many packets a viewer may have queued.
const providedAudioQueue = 64

// ProvidedAudioConfig configures a ProvidedAudio.
type ProvidedAudioConfig struct {
	// Channels is the channel count of the pushed Opus packets (default 1).
	Channels int
	// Source is what the hello says is captured (default "phone microphone").
	Source string
	// Ready, if set, says whether the source could start now; a probe is
	// answered with its error.
	Ready func() error
	// Start is called when the first listener arrives, with the frame
	// length the listener asked for; an error is sent to that listener and
	// refuses it. Stop is called when the last one leaves. Calls are
	// serialised and must not block for long.
	Start func(channels, frameMS int) error
	Stop  func()
}

type providedAudioPacket struct {
	data     []byte
	captured time.Time
}

type audioSub struct {
	q    chan providedAudioPacket
	seq  uint32
	end  chan struct{} // closed when the hub ends the stream
	err  error         // reason, set before end is closed
	once sync.Once
}

// ProvidedAudio is the hub.
type ProvidedAudio struct {
	cfg ProvidedAudioConfig

	ctl sync.Mutex // serialises Start/Stop with joining and leaving

	mu      sync.Mutex
	subs    map[*audioSub]struct{}
	frameMS int
	refused error
}

// NewProvidedAudio makes a hub with no listeners.
func NewProvidedAudio(cfg ProvidedAudioConfig) *ProvidedAudio {
	if cfg.Channels <= 0 {
		cfg.Channels = 1
	}
	if cfg.Source == "" {
		cfg.Source = "phone microphone"
	}
	return &ProvidedAudio{cfg: cfg, subs: map[*audioSub]struct{}{}}
}

// Listeners is the number of viewers subscribed.
func (p *ProvidedAudio) Listeners() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.subs)
}

// Push hands the hub one Opus packet captured at the given time (the zero
// time: now). The bytes are copied once. It never blocks, and returns at
// once when nobody listens.
func (p *ProvidedAudio) Push(data []byte, captured time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.subs) == 0 {
		return
	}
	if captured.IsZero() {
		captured = time.Now()
	}
	pk := providedAudioPacket{data: append([]byte(nil), data...), captured: captured}
	for s := range p.subs {
		for {
			select {
			case s.q <- pk:
			default:
				// Full: drop the oldest (Push is the only sender, and
				// holds mu).
				select {
				case <-s.q:
				default:
				}
				continue
			}
			break
		}
	}
}

// CloseAll ends every stream with an 'E' frame carrying err, and makes new
// requests fail with it until Reopen.
func (p *ProvidedAudio) CloseAll(err error) {
	p.mu.Lock()
	p.refused = err
	for s := range p.subs {
		s.finish(err)
	}
	p.mu.Unlock()
}

// Reopen lets new requests in again after CloseAll.
func (p *ProvidedAudio) Reopen() {
	p.mu.Lock()
	p.refused = nil
	p.mu.Unlock()
}

func (s *audioSub) finish(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.end)
	})
}

// join subscribes a viewer, starting the source if it is the first.
func (p *ProvidedAudio) join(frameMS int) (*audioSub, int, error) {
	p.ctl.Lock()
	defer p.ctl.Unlock()
	p.mu.Lock()
	if p.refused != nil {
		err := p.refused
		p.mu.Unlock()
		return nil, 0, err
	}
	first := len(p.subs) == 0
	if first {
		p.frameMS = frameMS
	}
	p.mu.Unlock()
	if first && p.cfg.Start != nil {
		if err := p.cfg.Start(p.cfg.Channels, frameMS); err != nil {
			return nil, 0, err
		}
	}
	s := &audioSub{q: make(chan providedAudioPacket, providedAudioQueue), end: make(chan struct{})}
	p.mu.Lock()
	if p.refused != nil { // closed while starting
		err := p.refused
		p.mu.Unlock()
		if first && p.cfg.Stop != nil {
			p.cfg.Stop()
		}
		return nil, 0, err
	}
	p.subs[s] = struct{}{}
	fm := p.frameMS
	p.mu.Unlock()
	return s, fm, nil
}

func (p *ProvidedAudio) leave(s *audioSub) {
	p.ctl.Lock()
	defer p.ctl.Unlock()
	p.mu.Lock()
	delete(p.subs, s)
	last := len(p.subs) == 0
	p.mu.Unlock()
	if last && p.cfg.Stop != nil {
		p.cfg.Stop()
	}
}

// Serve is the "desktop.audio" handler.
func (p *ProvidedAudio) Serve(ctx context.Context, c *peer.Conn, s peer.Stream, raw json.RawMessage) error {
	var o AudioOptions
	err := peer.DecodeReq(raw, &o)
	if err == nil {
		err = o.normalize()
	}
	if err != nil {
		writeFatal(s, errors.New("bad request: "+err.Error()))
		return err
	}
	hello := func(frameMS int) error {
		body, _ := json.Marshal(AudioHello{Codec: "opus", SampleRate: audioSampleRate, Channels: p.cfg.Channels,
			FrameMS: frameMS, Source: p.cfg.Source})
		s.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return wire.WriteFrame(s, frameHello, body)
	}
	if o.Probe {
		p.mu.Lock()
		err := p.refused
		p.mu.Unlock()
		if err == nil && p.cfg.Ready != nil {
			err = p.cfg.Ready()
		}
		if err != nil {
			writeFatal(s, err)
			return err
		}
		return hello(o.FrameMS)
	}
	sub, frameMS, err := p.join(o.FrameMS)
	if err != nil {
		writeFatal(s, err)
		return err
	}
	defer p.leave(sub)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := hello(frameMS); err != nil {
		return err
	}
	go func() {
		io.Copy(io.Discard, s)
		cancel()
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-sub.end:
			writeFatal(s, sub.err)
			return sub.err
		case pk := <-sub.q:
			if time.Since(pk.captured) > audioMaxAge {
				continue
			}
			sub.seq++
			msg := make([]byte, 5+audioHeaderLen+len(pk.data))
			putFrameHead(msg, frameAudio, audioHeaderLen+len(pk.data))
			putUint32(msg[5:], sub.seq)
			putUint64(msg[9:], uint64(pk.captured.UnixMicro()))
			copy(msg[5+audioHeaderLen:], pk.data)
			s.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := s.Write(msg); err != nil {
				return err
			}
		}
	}
}
