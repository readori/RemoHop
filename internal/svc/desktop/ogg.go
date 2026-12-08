package desktop

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// oggReader splits an Ogg stream into packets. ffmpeg's ogg muxer is how
// the host gets Opus packets out of an ffmpeg process: it writes one page
// per packet (-page_duration 1) and flushes each, so a packet arrives as
// soon as the encoder has produced it. Pages are not CRC-checked: the
// stream comes from a child process over a pipe, not from the network.
type oggReader struct {
	r       *bufio.Reader
	partial []byte
	queue   [][]byte
}

// maxOggPacket bounds one packet; an Opus packet is at most a few
// kilobytes.
const maxOggPacket = 64 << 10

func newOggReader(r io.Reader) *oggReader { return &oggReader{r: bufio.NewReaderSize(r, 16<<10)} }

var errBadOgg = errors.New("desktop: malformed Ogg stream from ffmpeg")

// next returns the next complete packet.
func (o *oggReader) next() ([]byte, error) {
	for len(o.queue) == 0 {
		if err := o.page(); err != nil {
			return nil, err
		}
	}
	p := o.queue[0]
	o.queue = o.queue[1:]
	return p, nil
}

// page reads one page and queues the packets it completes.
func (o *oggReader) page() error {
	var hdr [27]byte
	if _, err := io.ReadFull(o.r, hdr[:]); err != nil {
		return err
	}
	if string(hdr[:4]) != "OggS" || hdr[4] != 0 {
		return errBadOgg
	}
	continued := hdr[5]&1 != 0
	segs := make([]byte, hdr[26])
	if _, err := io.ReadFull(o.r, segs); err != nil {
		return err
	}
	if !continued && len(o.partial) > 0 {
		o.partial = o.partial[:0] // the stream skipped the rest of a packet
	}
	for _, n := range segs {
		seg := make([]byte, n)
		if _, err := io.ReadFull(o.r, seg); err != nil {
			return err
		}
		o.partial = append(o.partial, seg...)
		if len(o.partial) > maxOggPacket {
			return fmt.Errorf("%w: packet over %d bytes", errBadOgg, maxOggPacket)
		}
		if n < 255 { // a segment shorter than 255 ends the packet
			o.queue = append(o.queue, append([]byte(nil), o.partial...))
			o.partial = o.partial[:0]
		}
	}
	return nil
}

// oggWriter wraps Opus packets in an Ogg Opus stream (RFC 7845), which is
// how the host hands a viewer's voice to ffmpeg for playback (talk.go):
// one page per packet, so ffmpeg can decode each one as soon as it is
// written.
type oggWriter struct {
	w       io.Writer
	serial  uint32
	seq     uint32
	granule uint64
	buf     []byte
}

// newOggWriter writes the two header pages: OpusHead for channels and the
// sender's input rate, and an empty OpusTags.
func newOggWriter(w io.Writer, channels, inputRate int, serial uint32) (*oggWriter, error) {
	o := &oggWriter{w: w, serial: serial}
	head := make([]byte, 19)
	copy(head, "OpusHead")
	head[8] = 1 // version
	head[9] = byte(channels)
	// Pre-skip 0: the sender's encoder delay is not known here, and a few
	// milliseconds of its start-up do no harm to speech.
	binary.LittleEndian.PutUint32(head[12:], uint32(inputRate))
	// Output gain 0, channel mapping family 0 (mono or stereo).
	if err := o.page(2, head); err != nil {
		return nil, err
	}
	tags := append([]byte("OpusTags"), 7, 0, 0, 0)
	tags = append(tags, "RemoHop"...)
	tags = append(tags, 0, 0, 0, 0)
	if err := o.page(0, tags); err != nil {
		return nil, err
	}
	return o, nil
}

// write adds one Opus packet lasting samples (at 48 kHz).
func (o *oggWriter) write(pkt []byte, samples int) error {
	o.granule += uint64(samples)
	return o.page(0, pkt)
}

// page writes pkt as a page of its own; typ is the header type (2 starts
// the stream).
func (o *oggWriter) page(typ byte, pkt []byte) error {
	nseg := len(pkt)/255 + 1
	if nseg > 255 {
		return fmt.Errorf("desktop: Ogg packet of %d bytes is too long for one page", len(pkt))
	}
	n := 27 + nseg + len(pkt)
	if cap(o.buf) < n {
		o.buf = make([]byte, n)
	}
	b := o.buf[:n]
	clear(b[:27])
	copy(b, "OggS")
	b[5] = typ
	binary.LittleEndian.PutUint64(b[6:], o.granule) // 0 on the header pages
	binary.LittleEndian.PutUint32(b[14:], o.serial)
	binary.LittleEndian.PutUint32(b[18:], o.seq)
	o.seq++
	b[26] = byte(nseg)
	for i := 0; i < nseg-1; i++ {
		b[27+i] = 255
	}
	b[27+nseg-1] = byte(len(pkt) % 255)
	copy(b[27+nseg:], pkt)
	binary.LittleEndian.PutUint32(b[22:], oggCRC(b))
	_, err := o.w.Write(b)
	return err
}

var oggCRCTable = func() (t [256]uint32) {
	for i := range t {
		r := uint32(i) << 24
		for range 8 {
			if r&0x80000000 != 0 {
				r = r<<1 ^ 0x04c11db7
			} else {
				r <<= 1
			}
		}
		t[i] = r
	}
	return t
}()

// oggCRC is the page checksum (the CRC field itself counted as zero).
func oggCRC(b []byte) uint32 {
	var crc uint32
	for _, c := range b {
		crc = crc<<8 ^ oggCRCTable[byte(crc>>24)^c]
	}
	return crc
}

// opusSamples is how long an Opus packet lasts, in samples at 48 kHz, from
// its table-of-contents byte and frame count (RFC 6716 section 3.1); 0
// for a packet that is not valid Opus or lasts over 120 ms.
func opusSamples(pkt []byte) int {
	if len(pkt) == 0 {
		return 0
	}
	toc := pkt[0]
	config := int(toc >> 3)
	var frame int // in 1/400 s, so that 2.5 ms is whole
	switch {
	case config < 12: // SILK: 10, 20, 40, 60 ms
		frame = []int{4, 8, 16, 24}[config%4]
	case config < 16: // hybrid: 10, 20 ms
		frame = []int{4, 8}[config%2]
	default: // CELT: 2.5, 5, 10, 20 ms
		frame = []int{1, 2, 4, 8}[config%4]
	}
	var frames int
	switch toc & 3 {
	case 0:
		frames = 1
	case 1, 2:
		frames = 2
	default:
		if len(pkt) < 2 {
			return 0
		}
		frames = int(pkt[1] & 0x3f)
	}
	n := frames * frame * 120 // 48000 / 400
	if n == 0 || n > 5760 {
		return 0
	}
	return n
}
