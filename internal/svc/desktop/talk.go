package desktop

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/inject"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/wire"
)

// Talking to the host (viewer -> host speakers; docs/design/talk.md).
//
// The reverse of audio forwarding (audio.go): a viewer sends its
// microphone, encoded to Opus, on the "desktop.talk" service, and the host
// plays it on its default output. It is a stream of its own, opened next
// to the desktop stream when the viewer presses Talk and closed when it
// stops, so each talk is one stream:
//
//	client -> host: stream request: JSON TalkOptions
//	host -> client: wire frames
//	  'H' JSON TalkHello      the host plays what follows
//	  'E' JSON talkErrorMsg   the host cannot (first) or stopped playing
//	                          (later); it closes the stream after it
//	client -> host: wire frames
//	  'T' talk                talkHeaderLen-byte header + one Opus packet
//	closing the stream ends the talk.
//
// Talk packet header (big-endian):
//
//	[0:4]  sequence number, per stream, starting at 1
//
// Security: sound from the speakers reaches the person at the computer
// like typing does, so the service belongs to the "input" feature: a host
// whose owner switched input off, a session its owner admitted view-only
// and a grant without input are refused by the host's permission check
// before this code runs, and a talk in progress ends when input is taken
// away. The host's owner can switch talking off alone with
// REMOHOP_DESKTOP_TALK=off. The host writes audit entries when a talk
// starts and ends, logs it, and tells its front end (hostd.Notify), so
// that the desktop app says from its tray who is talking.
//
// Memory and latency are bounded: the host keeps at most talkQueue
// packets waiting, dropping the oldest, drops packets that waited longer
// than talkMaxAge, and writes to the player at most talkMaxLead ahead of
// real time, so a burst after a network stall is not played late.

// TalkServiceName is the peer service for talking to the host.
const TalkServiceName = "desktop.talk"

func init() {
	peer.Handle(TalkServiceName, serveTalk)
	perm.Register(TalkServiceName, perm.Input)
}

const frameTalk = 'T'

// talkHeaderLen is the length of a talk packet's header.
const talkHeaderLen = 4

const (
	// talkQueue is how many packets may wait on either side (about 160 ms
	// at 20 ms packets) before the oldest are dropped.
	talkQueue = 8
	// talkMaxAge is how long a packet may wait to be written or sent;
	// older ones are dropped.
	talkMaxAge = 300 * time.Millisecond
	// talkMaxLead is how far ahead of real time the host writes sound to
	// the player.
	talkMaxLead = 200 * time.Millisecond
	// maxTalkers bounds the talks one host plays at once.
	maxTalkers = 4
	// hostTalkEnv set to off, 0 or false makes the host refuse to play
	// what viewers say.
	hostTalkEnv = "REMOHOP_DESKTOP_TALK"
)

// Codes of a TalkError.
const (
	TalkNoControl   = "no_control"  // this session may not control the host
	TalkOff         = "off"         // the host's owner switched talking off
	TalkUnsupported = "unsupported" // an older host, or one that cannot play sound
	TalkBusy        = "busy"        // the host already plays as many talks as it takes
	TalkFailed      = "failed"      // anything else; the message says what
)

// TalkError is why a talk could not start or ended: Code is one of the
// Talk* codes, Message the host's words.
type TalkError struct {
	Code    string
	Message string
}

func (e *TalkError) Error() string { return e.Message }

// talkErrorMsg is the 'E' frame of a talk stream.
type talkErrorMsg struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// TalkOptions is the client's request on the talk stream.
type TalkOptions struct {
	// Codec is "opus" (the default and the only one).
	Codec string `json:"codec,omitempty"`
	// SampleRate is the rate of the sender's sound before encoding, for
	// the stream's header; Opus itself always decodes at 48 kHz.
	SampleRate int `json:"sample_rate,omitempty"`
	// Channels is 1 (the default) or 2.
	Channels int `json:"channels,omitempty"`
}

func (o *TalkOptions) normalize() error {
	switch o.Codec {
	case "":
		o.Codec = "opus"
	case "opus":
	default:
		return fmt.Errorf("talk codec %q is not opus", o.Codec)
	}
	if o.SampleRate == 0 {
		o.SampleRate = audioSampleRate
	}
	if o.SampleRate < 8000 || o.SampleRate > 192000 {
		return fmt.Errorf("talk sample rate %d out of range 8000..192000", o.SampleRate)
	}
	switch o.Channels {
	case 0:
		o.Channels = 1
	case 1, 2:
	default:
		return fmt.Errorf("talk channels %d is not 1 or 2", o.Channels)
	}
	return nil
}

// TalkHello says the host plays what the client sends.
type TalkHello struct {
	// Output says where the host plays it, for display.
	Output string `json:"output"`
}

func talkDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(hostTalkEnv))) {
	case "off", "0", "false", "no":
		return true
	}
	return false
}

// talkUnsupported says why this host cannot play what a viewer says ("" if
// it can, as far as it knows without starting a player): Hello.Talk.
func talkUnsupported() string {
	switch {
	case talkDisabled():
		return "the host's owner switched talking off (" + hostTalkEnv + "=off)"
	case inject.ViewOnly():
		return "the host only allows viewing (" + hostViewOnlyEnv + ")"
	}
	if _, err := ffmpegPath(); err != nil {
		return "talking to this host needs ffmpeg on it, to play the sound: " + err.Error()
	}
	return ""
}

// talkers counts the talks this process plays.
var talkers atomic.Int32

// talkPacket is one packet as the host received it.
type talkPacket struct {
	data []byte
	at   time.Time
}

// talkQueueOf is a bounded queue in which the newest packet wins: pushing
// to a full queue drops the oldest. It is safe for one pusher and one
// popper at a time.
type talkQueueOf struct {
	ch      chan talkPacket
	dropped atomic.Uint64
}

func newTalkQueue(n int) *talkQueueOf { return &talkQueueOf{ch: make(chan talkPacket, n)} }

func (q *talkQueueOf) push(p talkPacket) {
	for {
		select {
		case q.ch <- p:
			return
		default:
		}
		select {
		case <-q.ch:
			q.dropped.Add(1)
		default:
		}
	}
}

// readTalkFrame reads one frame of at most limit payload bytes into buf.
func readTalkFrame(r io.Reader, buf []byte, limit int) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	// (Compared before it becomes an int, which a length above 2 GiB
	// would make negative where an int has 32 bits.)
	u := binary.BigEndian.Uint32(hdr[:4])
	if limit < 0 || uint64(u) > uint64(limit) {
		return 0, nil, fmt.Errorf("talk frame of %d bytes is over %d", u, limit)
	}
	n := int(u)
	if cap(buf) < n {
		buf = make([]byte, n)
	}
	buf = buf[:n]
	if _, err := io.ReadFull(r, buf); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return hdr[4], buf, nil
}

func writeTalkFatal(s peer.Stream, code string, err error) {
	s.SetWriteDeadline(time.Now().Add(2 * time.Second))
	body, _ := json.Marshal(talkErrorMsg{Error: err.Error(), Code: code})
	wire.WriteFrame(s, frameError, body)
}

// talkPacer decides, for each packet, whether writing it now keeps the
// player within talkMaxLead of real time: start is when the sound written
// so far began, at the wall clock, and written how long it lasts. Silence
// (nothing sent) starts the timeline again.
type talkPacer struct {
	start   time.Time
	written time.Duration
	lead    time.Duration
}

// admit reports whether a packet of length d may be written at now, and
// accounts for it if so.
func (p *talkPacer) admit(now time.Time, d time.Duration) bool {
	ahead := p.written - now.Sub(p.start)
	if p.start.IsZero() || ahead < 0 {
		// The first packet, or the player ran dry: a new timeline.
		p.start, p.written, ahead = now, 0, 0
	}
	if ahead+d > p.lead {
		return false
	}
	p.written += d
	return true
}

func serveTalk(ctx context.Context, c *peer.Conn, s peer.Stream, raw json.RawMessage) error {
	var o TalkOptions
	err := peer.DecodeReq(raw, &o)
	if err == nil {
		err = o.normalize()
	}
	if err != nil {
		writeTalkFatal(s, TalkFailed, fmt.Errorf("bad request: %w", err))
		return err
	}
	switch {
	case talkDisabled():
		err = errors.New("talking to this computer is switched off on the host (" + hostTalkEnv + "=off)")
		writeTalkFatal(s, TalkOff, err)
		return err
	case inject.ViewOnly():
		err = errors.New("the host only allows viewing (" + hostViewOnlyEnv + ")")
		writeTalkFatal(s, TalkNoControl, err)
		return err
	}
	if talkers.Add(1) > maxTalkers {
		talkers.Add(-1)
		err = fmt.Errorf("the host already plays %d viewers talking", maxTalkers)
		writeTalkFatal(s, TalkBusy, err)
		return err
	}
	defer talkers.Add(-1)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	pl, err := startTalkPlayer(ctx, o)
	if err != nil {
		writeTalkFatal(s, TalkFailed, err)
		return err
	}
	defer pl.stop()

	sess := hostd.SessionOf(c)
	who := c.RemoteID()
	if sess != nil {
		who = sess.Who()
	}
	started := time.Now()
	sess.Audit("talk-start", "output", pl.out.desc)
	sess.Notify(hostd.NoticeTalk, true)
	slog.Info("desktop: a viewer is talking through this computer's speakers", "client", who, "output", pl.out.desc)

	q := newTalkQueue(talkQueue)
	var received, played, late, bad, lost atomic.Uint64
	defer func() {
		sess.Notify(hostd.NoticeTalk, false)
		secs := strconv.FormatFloat(time.Since(started).Seconds(), 'f', 1, 64)
		dropped := q.dropped.Load() + late.Load()
		sess.Audit("talk-end", "seconds", secs, "packets", strconv.FormatUint(played.Load(), 10),
			"dropped", strconv.FormatUint(dropped, 10), "lost", strconv.FormatUint(lost.Load(), 10))
		slog.Info("desktop: the viewer stopped talking", "client", who, "seconds", secs,
			"received", received.Load(), "played", played.Load(), "dropped", dropped, "lost", lost.Load(), "bad", bad.Load())
	}()

	body, _ := json.Marshal(TalkHello{Output: pl.out.desc})
	s.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := wire.WriteFrame(s, frameHello, body); err != nil {
		return err
	}
	s.SetWriteDeadline(time.Time{})

	// The client's packets: read as they come, queued without blocking,
	// so a slow player never holds the stream (or memory) up.
	readDone := make(chan error, 1)
	go func() {
		var buf []byte
		var lastSeq uint32
		for {
			typ, payload, err := readTalkFrame(s, buf, talkHeaderLen+maxAudioPacket)
			if err != nil {
				readDone <- err
				return
			}
			buf = payload[:0]
			if typ != frameTalk || len(payload) <= talkHeaderLen {
				continue
			}
			received.Add(1)
			seq := binary.BigEndian.Uint32(payload)
			if seq > lastSeq+1 && lastSeq != 0 {
				lost.Add(uint64(seq - lastSeq - 1))
			}
			if seq > lastSeq {
				lastSeq = seq
			}
			q.push(talkPacket{data: append([]byte(nil), payload[talkHeaderLen:]...), at: time.Now()})
		}
	}()

	pacer := talkPacer{lead: talkMaxLead}
	for {
		select {
		case <-ctx.Done():
			if w, ok := perm.Withdrawn(context.Cause(ctx)); ok {
				writeTalkFatal(s, TalkNoControl, w)
			}
			return nil
		case err := <-readDone:
			// The client closed the stream (the normal end) or it broke:
			// let the player finish what it has.
			drainTalk(q, pl, &pacer, &played, &late, &bad)
			pl.finish()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case <-pl.done:
			err := pl.failure()
			writeTalkFatal(s, TalkFailed, fmt.Errorf("playing on the host stopped: %w", err))
			return err
		case p := <-q.ch:
			playTalkPacket(p, pl, &pacer, &played, &late, &bad)
		}
	}
}

// playTalkPacket writes p to the player unless it is too old, not Opus, or
// would put the player too far ahead of real time.
func playTalkPacket(p talkPacket, pl *talkPlayer, pacer *talkPacer, played, late, bad *atomic.Uint64) {
	n := opusSamples(p.data)
	if n == 0 {
		bad.Add(1)
		return
	}
	now := time.Now()
	if now.Sub(p.at) > talkMaxAge || !pacer.admit(now, time.Duration(n)*time.Second/audioSampleRate) {
		late.Add(1)
		return
	}
	if pl.write(p.data, n) == nil {
		played.Add(1)
	}
}

// drainTalk plays what is still queued once the client stopped sending.
func drainTalk(q *talkQueueOf, pl *talkPlayer, pacer *talkPacer, played, late, bad *atomic.Uint64) {
	for {
		select {
		case p := <-q.ch:
			playTalkPacket(p, pl, pacer, played, late, bad)
		default:
			return
		}
	}
}
