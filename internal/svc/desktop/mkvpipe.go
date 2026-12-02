package desktop

import (
	"encoding/binary"
	"time"
)

// The capture hub can hand a session its frames as a Matroska stream
// instead of bare raw video. The frames are the same raw NV12; what the
// container adds is a timestamp per frame, chosen here, and the frame rate
// (DefaultDuration), which ffmpeg passes to the encoder's rate control as
// -framerate did for raw video.
//
// Choosing the timestamps is what gives key frames on demand without
// ffmpeg's zmq filter (keyforce.go): the encoder runs with the same
// -force_key_frames expression, which makes a key frame of every frame
// whose timestamp in milliseconds has another parity than the last forced
// one's, and the hub writes even timestamps until a key frame is asked for,
// then odd ones (and so on). On macOS that matters: the ffmpeg RemoHop
// installs there (Martin Riedl's builds) has no libzmq.
//
// The stream is the least ffmpeg's Matroska demuxer reads: an EBML header,
// a Segment of unknown size with Info (1 ms timestamps) and one video track
// (V_UNCOMPRESSED, colour space NV12), then a Cluster per frame with its
// timestamp and one SimpleBlock. Measured with ffmpeg 6.1, each frame
// leaves the demuxer 1-3 ms after its Cluster is written: one Cluster per
// frame adds no waiting.

// mkvHeader is the stream's start, for frames of w x h pixels at fps.
func mkvHeader(w, h, fps int) []byte {
	ebml := mkvElem(0x1A45DFA3, cat(
		mkvUint(0x4286, 1),                  // EBMLVersion
		mkvUint(0x42F7, 1),                  // EBMLReadVersion
		mkvUint(0x42F2, 4),                  // EBMLMaxIDLength
		mkvUint(0x42F3, 8),                  // EBMLMaxSizeLength
		mkvElem(0x4282, []byte("matroska")), // DocType
		mkvUint(0x4287, 4),                  // DocTypeVersion
		mkvUint(0x4285, 2),                  // DocTypeReadVersion
	))
	info := mkvElem(0x1549A966, cat(
		mkvUint(0x2AD7B1, 1_000_000), // TimestampScale: 1 ms
		mkvElem(0x4D80, []byte("remohop")),
		mkvElem(0x5741, []byte("remohop")),
	))
	video := mkvElem(0xE0, cat(
		mkvUint(0xB0, uint64(w)),          // PixelWidth
		mkvUint(0xBA, uint64(h)),          // PixelHeight
		mkvElem(0x2EB524, []byte("NV12")), // ColourSpace (a FourCC)
	))
	track := mkvElem(0xAE, cat(
		mkvUint(0xD7, 1),   // TrackNumber
		mkvUint(0x73C5, 1), // TrackUID
		mkvUint(0x83, 1),   // TrackType: video
		mkvElem(0x86, []byte("V_UNCOMPRESSED")),
		mkvUint(0x23E383, uint64(time.Second/time.Duration(max(fps, 1)))), // DefaultDuration, ns
		video,
	))
	tracks := mkvElem(0x1654AE6B, track)
	// A Segment of unknown size: the stream ends when the pipe does.
	segment := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	return cat(ebml, segment, info, tracks)
}

// mkvFrameHead is what goes before a frame of n bytes with timestamp ms
// (milliseconds): a Cluster with that timestamp holding one SimpleBlock of
// track 1, a key frame, whose data the frame is.
func mkvFrameHead(ms int64, n int) []byte {
	ts := mkvUint(0xE7, uint64(ms)) // Timestamp
	// SimpleBlock: track number 1 (as an EBML size), a 0 timestamp
	// relative to the Cluster's, flags 0x80 (key frame), then the frame.
	block := []byte{0x81, 0, 0, 0x80}
	blockHead := cat(mkvID(0xA3), mkvSize(len(block)+n), block)
	cluster := cat(mkvID(0x1F43B675), mkvSize(len(ts)+len(blockHead)+n), ts, blockHead)
	return cluster
}

// mkvID is an element ID as written: its bytes, the marker bits included.
func mkvID(id uint32) []byte {
	switch {
	case id >= 1<<24:
		return []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
	case id >= 1<<16:
		return []byte{byte(id >> 16), byte(id >> 8), byte(id)}
	case id >= 1<<8:
		return []byte{byte(id >> 8), byte(id)}
	}
	return []byte{byte(id)}
}

// mkvSize is a data size as an EBML variable-length integer, in the fewest
// bytes that hold it (all ones is reserved for "unknown").
func mkvSize(n int) []byte {
	v := uint64(n)
	for l := 1; l <= 8; l++ {
		if v < 1<<(7*l)-1 {
			b := make([]byte, l)
			for i := l - 1; i >= 0; i-- {
				b[i] = byte(v)
				v >>= 8
			}
			b[0] |= 0x80 >> (l - 1)
			return b
		}
	}
	panic("mkvSize: too large")
}

func mkvElem(id uint32, data []byte) []byte { return cat(mkvID(id), mkvSize(len(data)), data) }

// mkvUint is an unsigned integer element, in the fewest bytes.
func mkvUint(id uint32, v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	i := 0
	for i < 7 && b[i] == 0 {
		i++
	}
	return mkvElem(id, b[i:])
}

func cat(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// mkvStamp is the timestamp a hub reader gives a frame that arrived at ms
// (Unix milliseconds): even, or odd if odd, and later than last (the
// reader's previous one), so that the encoder never sees time stand still
// or go back.
func mkvStamp(ms, last int64, odd bool) int64 {
	p := int64(0)
	if odd {
		p = 1
	}
	t := ms&^1 | p
	if t <= last {
		t = last&^1 | p
		if t <= last {
			t += 2
		}
	}
	return t
}
