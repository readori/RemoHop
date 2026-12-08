package desktop

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/wire"
)

// TalkSession is an open talk to the host: what Send is given plays on the
// host's speakers (talk.go).
type TalkSession struct {
	s     peer.Stream
	hello TalkHello
	q     *talkQueueOf
	done  chan struct{}

	mu   sync.Mutex
	err  error
	once sync.Once
	// late counts packets dropped because they waited too long to be sent.
	late uint64
}

// OpenTalk asks the host to play what the client sends and waits for its
// answer. A refusal is a *TalkError: TalkNoControl when this session may
// not control the host (the host's permission check refused the stream:
// input off, view-only, a grant without input), TalkUnsupported for an
// older host, or the code the host gave.
func OpenTalk(ctx context.Context, conn *peer.Conn, o TalkOptions) (*TalkSession, error) {
	if err := o.normalize(); err != nil {
		return nil, err
	}
	s, err := conn.Open(ctx, TalkServiceName, o)
	if err != nil {
		if e, ok := errors.AsType[*peer.RemoteError](err); ok {
			if e.Message == peer.ErrUnknownService {
				return nil, &TalkError{Code: TalkUnsupported, Message: "this host cannot play what you say (update RemoHop on it)"}
			}
			return nil, &TalkError{Code: TalkNoControl, Message: sanitize(e.Message, 600)}
		}
		return nil, err
	}
	stop := context.AfterFunc(ctx, s.Reset)
	typ, payload, err := wire.ReadFrame(s, nil)
	stop()
	if err != nil {
		s.Reset()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("desktop: talk: %w", err)
	}
	switch typ {
	case frameError:
		s.Reset()
		return nil, talkErrorFrom(payload)
	case frameHello:
	default:
		s.Reset()
		return nil, fmt.Errorf("desktop: talk: unexpected frame %q", typ)
	}
	var h TalkHello
	if err := json.Unmarshal(payload, &h); err != nil {
		s.Reset()
		return nil, fmt.Errorf("desktop: talk: bad hello: %w", err)
	}
	h.Output = sanitize(h.Output, 200)
	t := &TalkSession{s: s, hello: h, q: newTalkQueue(talkQueue), done: make(chan struct{})}
	go t.readLoop()
	go t.writeLoop()
	return t, nil
}

func talkErrorFrom(payload []byte) *TalkError {
	var m talkErrorMsg
	json.Unmarshal(payload, &m)
	code := m.Code
	switch code {
	case TalkNoControl, TalkOff, TalkUnsupported, TalkBusy, TalkFailed:
	default:
		code = TalkFailed
	}
	return &TalkError{Code: code, Message: sanitize(m.Error, 2000)}
}

// Hello says where the host plays.
func (t *TalkSession) Hello() TalkHello { return t.hello }

// Send queues one Opus packet to be sent. It never blocks: when the link
// is slower than the sound, the oldest waiting packets are dropped. It
// fails once the talk ended, and for a packet that is empty or too long.
func (t *TalkSession) Send(pkt []byte) error {
	select {
	case <-t.done:
		return t.Err()
	default:
	}
	if len(pkt) == 0 || len(pkt) > maxAudioPacket {
		return fmt.Errorf("desktop: talk: packet of %d bytes", len(pkt))
	}
	t.q.push(talkPacket{data: append([]byte(nil), pkt...), at: time.Now()})
	return nil
}

// Dropped is how many packets were not sent because the link was slow.
func (t *TalkSession) Dropped() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.q.dropped.Load() + t.late
}

// Done is closed when the talk ends; Err says why.
func (t *TalkSession) Done() <-chan struct{} { return t.done }

// Err is why the talk ended (nil while it goes on): a *TalkError when the
// host ended it.
func (t *TalkSession) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// Close ends the talk; the host plays what it has and stops.
func (t *TalkSession) Close() error {
	t.finish(errors.New("desktop: talk closed"))
	return nil
}

func (t *TalkSession) finish(err error) {
	t.once.Do(func() {
		t.mu.Lock()
		t.err = err
		t.mu.Unlock()
		close(t.done)
	})
}

// readLoop waits for the host's word: an 'E' frame, or the stream's end.
func (t *TalkSession) readLoop() {
	for {
		typ, payload, err := wire.ReadFrame(t.s, nil)
		if err != nil {
			t.finish(fmt.Errorf("desktop: talk ended: %w", err))
			return
		}
		if typ == frameError {
			t.finish(talkErrorFrom(payload))
			t.s.Reset()
			return
		}
	}
}

// writeLoop sends what Send queued, oldest first, dropping packets that
// waited longer than talkMaxAge. After Close it sends what is still
// queued and closes the stream, so that the host plays to the end.
func (t *TalkSession) writeLoop() {
	var seq uint32
	send := func(p talkPacket) bool {
		if time.Since(p.at) > talkMaxAge {
			t.mu.Lock()
			t.late++
			t.mu.Unlock()
			return true
		}
		seq++
		msg := make([]byte, 5+talkHeaderLen+len(p.data))
		putFrameHead(msg, frameTalk, talkHeaderLen+len(p.data))
		binary.BigEndian.PutUint32(msg[5:], seq)
		copy(msg[5+talkHeaderLen:], p.data)
		t.s.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := t.s.Write(msg); err != nil {
			t.finish(fmt.Errorf("desktop: talk: %w", err))
			return false
		}
		return true
	}
	for {
		select {
		case p := <-t.q.ch:
			if !send(p) {
				t.s.Reset()
				return
			}
		case <-t.done:
			for {
				select {
				case p := <-t.q.ch:
					if !send(p) {
						t.s.Reset()
						return
					}
					continue
				default:
				}
				break
			}
			t.s.Close()
			return
		}
	}
}
