package desktop

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
)

// Real-time mode.
//
// On the reliable stream, one lost packet holds back every frame behind it
// until QUIC has resent it, a round trip or more later: on a lossy link
// (Wi-Fi, a phone's radio, a long path) the picture stutters although the
// link has bandwidth to spare. In real-time mode the video frames travel as
// QUIC datagrams (RFC 9221) instead, in the same connection, so they are
// encrypted and authenticated the same way, but never resent and never
// held back by one another. Every frame is cut into datagram-sized shards
// with Reed-Solomon parity (fec.go), so that a few lost shards cost
// nothing; a frame that cannot be rebuilt is dropped, and the client asks
// for a key frame (keyforce.go serves it from the running encoder) and
// shows the frames before it until then. Everything else (Hello, stats,
// pointer, replies, the client's acks, input and controls) stays on the
// stream, as does audio (its own stream; its packets are small).
//
// Negotiation. A client that can receive datagrams on the session (both
// ends enabled them; peer.QUICConfig does) picks a stream ID, registers it
// for the session's desktop datagrams and sends it in Options.RealtimeID,
// with its choice in Options.Transport: "auto" (the default), "realtime"
// or "stream". The host sends video as datagrams when the client offered
// an ID, the choice is not "stream", the session has datagrams, and with
// "auto" the path carries datagrams as datagrams: every UDP path does,
// relays included (a relay passes the session's UDP packets as they are),
// but over the websocket bridge they ride on TCP, where real-time mode
// gains nothing, so "auto" keeps the stream there. REMOHOP_DESKTOP_TRANSPORT
// =stream on the host keeps every session on the stream. Hello.Transport
// says which transport the host chose; a host that predates real-time mode
// does not set it, ignores the two options and streams as before, and a
// client that predates it sends no ID and gets the stream. The "transport"
// control (answered with a Reply) switches a running session either way;
// HostStats.Transport follows.
//
// The shards. Each datagram is the peer layer's tag (peer.DatagramDesktop)
// and then, big-endian:
//
//	[0]      kind: rtKindVideo (others are ignored, for later use)
//	[1:5]    stream ID (Options.RealtimeID)
//	[5:9]    frame sequence number, as in the frame header
//	[9:11]   generation (Hello.Generation, its low 16 bits)
//	[11]     flags (bit 0: key frame)
//	[12:14]  shard index: the data shards first, then the parity shards of
//	         group 0, group 1, ...
//	[14:16]  data shards (k)
//	[16:18]  FEC groups
//	[18]     parity shards per group
//	[19:23]  frame length: the frame header (frameHeaderLen bytes, as on
//	         the stream) and the frame, which the data shards carry, the
//	         last one padded with zeros
//	[23:]    the shard
//
// All shards of a frame have the same size. The host cuts frames to fit
// the path: QUIC says how large a datagram may be (it grows as QUIC
// discovers the path's MTU), and a frame larger than rtMaxFrame goes on
// the stream. Sequence numbers are shared by both transports, so the
// client puts frames from either back in order (rtrecv.go). A frame is
// sent after the Hello of its generation, but a datagram can overtake the
// stream: the client holds frames of a generation whose Hello it has not
// read yet.
//
// Flow control works as on the stream: the client acknowledges frames it
// has consumed, and frames lost on the way are acknowledged with the next
// one. The host paces the shards (rtsend.go) and drops frames when they
// queue up in front of QUIC's congestion control, which then lowers the
// bitrate. The client reports what arrived (the "rt_report" control, about
// twice a second) and the host sets the parity from the loss it reports:
// enough that a group of shards is lost about once in a thousand on that
// link, between 10 % and 50 % of the data.
//
// Both ends bound what the other side can make them hold: a frame is at
// most rtMaxFrame bytes, a shard rtMaxShard, a group 32 data and 32
// parity shards, and a client keeps at most rtMaxPartial frames in
// reassembly (rtMaxPending bytes) and rtMaxReady complete ones in order.
// The host does not read desktop datagrams; what a client sends there is
// discarded.

// Transports, for Options.Transport and Hello.Transport.
const (
	TransportAuto     = "auto"
	TransportRealtime = "realtime"
	TransportStream   = "stream"
)

const (
	rtKindVideo = 1
	rtHeaderLen = 23
	rtFlagKey   = 1
	// rtMaxFrame is the largest frame sent as datagrams; a larger one
	// (a key frame of a very detailed 4K picture) goes on the stream.
	rtMaxFrame = 4 << 20
	// rtMaxShard bounds a shard: QUIC's packets are at most about 1450
	// bytes (it does not send jumbo frames).
	rtMaxShard = 1500
	// rtMinShard: a path whose datagrams cannot carry this much goes
	// back to the stream.
	rtMinShard = 256
	// rtMaxPartial bounds the frames a client reassembles at once,
	// rtMaxPending their memory, rtMaxReady the complete frames waiting
	// for an earlier one or for their Hello.
	rtMaxPartial = 48
	rtMaxPending = 24 << 20
	rtMaxReady   = 64
	// rtSeqAhead: shards of a frame further ahead of the next one due
	// than this are not accepted.
	rtSeqAhead = 1024
)

// hostTransportEnv set to "stream" on the host keeps every session's
// video on the stream.
const hostTransportEnv = "REMOHOP_DESKTOP_TRANSPORT"

func validTransport(t string) bool {
	return t == "" || t == TransportAuto || t == TransportRealtime || t == TransportStream
}

// rtShard is one parsed shard header and its bytes.
type rtShard struct {
	id     uint32
	seq    uint32
	gen    uint16
	key    bool
	index  int
	layout shardLayout
	length int
	data   []byte
}

func (s rtShard) put(b []byte) {
	b[0] = rtKindVideo
	binary.BigEndian.PutUint32(b[1:5], s.id)
	binary.BigEndian.PutUint32(b[5:9], s.seq)
	binary.BigEndian.PutUint16(b[9:11], s.gen)
	b[11] = 0
	if s.key {
		b[11] = rtFlagKey
	}
	binary.BigEndian.PutUint16(b[12:14], uint16(s.index))
	binary.BigEndian.PutUint16(b[14:16], uint16(s.layout.data))
	binary.BigEndian.PutUint16(b[16:18], uint16(s.layout.groups))
	b[18] = byte(s.layout.parity)
	binary.BigEndian.PutUint32(b[19:23], uint32(s.length))
}

var errBadShard = errors.New("desktop: bad video shard")

// parseShard reads one datagram from the host; nothing in it is trusted.
// The shard's bytes alias b.
func parseShard(b []byte) (rtShard, error) {
	if len(b) <= rtHeaderLen || b[0] != rtKindVideo {
		return rtShard{}, errBadShard
	}
	s := rtShard{
		id:     binary.BigEndian.Uint32(b[1:5]),
		seq:    binary.BigEndian.Uint32(b[5:9]),
		gen:    binary.BigEndian.Uint16(b[9:11]),
		key:    b[11]&rtFlagKey != 0,
		index:  int(binary.BigEndian.Uint16(b[12:14])),
		length: int(binary.BigEndian.Uint32(b[19:23])),
		data:   b[rtHeaderLen:],
	}
	s.layout = shardLayout{
		size:   len(s.data),
		data:   int(binary.BigEndian.Uint16(b[14:16])),
		groups: int(binary.BigEndian.Uint16(b[16:18])),
		parity: int(b[18]),
	}
	l := s.layout
	if !l.valid() || s.index >= l.total() || s.length < frameHeaderLen || s.length > rtMaxFrame ||
		s.length > l.data*l.size || s.length <= (l.data-1)*l.size {
		return rtShard{}, errBadShard
	}
	return s, nil
}

// realtimeFor decides whether a session sends its video as datagrams:
// the client offered (opts.RealtimeID) and did not ask for the stream,
// the host allows it, the session carries datagrams and, unless the
// client insists, its path is not the websocket bridge.
func realtimeFor(c *peer.Conn, opts Options) bool {
	if c == nil || opts.RealtimeID == 0 || opts.Transport == TransportStream {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv(hostTransportEnv)), TransportStream) {
		return false
	}
	q := peer.QUICConn(c)
	if q == nil || !q.ConnectionState().SupportsDatagrams.Remote {
		return false
	}
	return opts.Transport == TransportRealtime || datagramPath(c)
}

// datagramPath reports whether the session's datagrams travel as UDP
// datagrams end to end. A variable so tests can choose.
var datagramPath = func(c *peer.Conn) bool {
	s := hostd.SessionOf(c)
	return s == nil || !strings.Contains(s.Path(), "websocket")
}

// rtDemux shares a session's desktop datagrams among the desktop streams
// on it: each client stream registers its ID. One per peer.Conn.
type rtDemux struct {
	ch   *peer.DatagramChannel
	once sync.Once
	mu   sync.Mutex
	subs map[uint32]chan []byte
}

type rtDemuxKey struct{}

// rtQueue is how many shards may wait for a stream's reassembly; more are
// dropped, as a full network queue would.
const rtQueue = 2048

// rtDemuxOf returns the session's demultiplexer, starting it on first use;
// it fails when the session carries no datagrams.
func rtDemuxOf(c *peer.Conn) (*rtDemux, error) {
	ch, err := c.Datagrams(peer.DatagramDesktop)
	if err != nil {
		return nil, err
	}
	v, _ := c.LoadOrStoreValue(rtDemuxKey{}, &rtDemux{ch: ch, subs: map[uint32]chan []byte{}})
	d := v.(*rtDemux)
	d.once.Do(func() { go d.loop(c.Context()) })
	return d, nil
}

// loop hands each datagram to the stream it names; the rest (a host
// receives none) are dropped.
func (d *rtDemux) loop(ctx context.Context) {
	for {
		p, err := d.ch.Receive(ctx)
		if err != nil {
			return
		}
		if len(p) < 5 {
			continue
		}
		id := binary.BigEndian.Uint32(p[1:5])
		d.mu.Lock()
		in := d.subs[id]
		d.mu.Unlock()
		if in == nil {
			continue
		}
		select {
		case in <- p:
		default:
		}
	}
}

// register reserves a fresh stream ID and the queue its shards arrive on.
func (d *rtDemux) register() (uint32, chan []byte) {
	in := make(chan []byte, rtQueue)
	d.mu.Lock()
	defer d.mu.Unlock()
	for {
		var b [4]byte
		rand.Read(b[:])
		id := binary.BigEndian.Uint32(b[:])
		if id != 0 && d.subs[id] == nil {
			d.subs[id] = in
			return id, in
		}
	}
}

func (d *rtDemux) unregister(id uint32) {
	d.mu.Lock()
	delete(d.subs, id)
	d.mu.Unlock()
}

// send sends one shard.
func (d *rtDemux) send(p []byte) error { return d.ch.Send(p) }

// RealtimeStats is what the client saw of real-time video.
type RealtimeStats struct {
	// Transport is the one the host uses now: TransportRealtime or
	// TransportStream ("" for a host that predates real-time mode).
	Transport string `json:"transport,omitempty"`
	// Frames that came as datagrams, and of those the ones parity had to
	// rebuild; frames lost on the way; shards received and expected (of
	// frames that are complete or given up).
	Frames    uint64 `json:"frames"`
	Recovered uint64 `json:"recovered"`
	Lost      uint64 `json:"lost"`
	Shards    uint64 `json:"shards"`
	Expected  uint64 `json:"expected"`
}

// LossPct is the share of shards lost, in percent.
func (r RealtimeStats) LossPct() float64 {
	if r.Expected == 0 || r.Shards >= r.Expected {
		return 0
	}
	return 100 * float64(r.Expected-r.Shards) / float64(r.Expected)
}

// rtReport is the client's report of what arrived ("rt_report"): counts
// since the previous one, and the newest frame of which any shard came
// (Seen), which tells the host a client that is slow to acknowledge from
// one that the frames do not reach.
type rtReport struct {
	Shards    uint32 `json:"shards"`
	Expected  uint32 `json:"expected"`
	Recovered uint32 `json:"recovered,omitempty"`
	Lost      uint32 `json:"lost,omitempty"`
	Seen      uint32 `json:"seen,omitempty"`
}

// rtReportEvery is how often the client reports.
const rtReportEvery = 500 * time.Millisecond
