// Package proto encodes and decodes the frames of the RemoHop HID dongle's
// control service, described in docs/design/hid-dongle.md ("Control
// protocol"). The firmware's C implementation (hardware/hid-dongle/main/
// proto.c) and this package are both tested against
// hardware/hid-dongle/spec/vectors.txt.
package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// Version is the frame format version.
const Version = 1

// HeaderLen is the length of a frame's header: version and sequence number.
const HeaderLen = 3

// Record types from the app.
const (
	TypeHello         = 0x01
	TypeAuth          = 0x02
	TypeClaim         = 0x03
	TypePing          = 0x04
	TypeKey           = 0x10
	TypeConsumer      = 0x11
	TypeReleaseAll    = 0x12
	TypeText          = 0x13
	TypeChord         = 0x14
	TypeGlobe         = 0x15
	TypeMove          = 0x20
	TypeButtons       = 0x21
	TypeWheel         = 0x22
	TypeHome          = 0x23
	TypeMoveTo        = 0x24
	TypeAbsolute      = 0x25
	TypePointerConfig = 0x30
)

// Record types from the dongle.
const (
	TypeChallenge   = 0x81
	TypeAuthResult  = 0x82
	TypeAck         = 0x83
	TypeError       = 0x84
	TypePong        = 0x85
	TypeClaimResult = 0x86
)

// Error codes in error records.
const (
	ErrCodeFrame         = 1
	ErrCodeVersion       = 2
	ErrCodeRecord        = 3
	ErrCodeUnsupported   = 4
	ErrCodeNotAuthorised = 5
	ErrCodeBusy          = 6
	ErrCodeNotPairing    = 7
)

// Sizes and limits.
const (
	NonceLen          = 16
	KeyLen            = 16
	ProofLen          = 16
	PingMax           = 32
	TextMax           = 200
	pointerConfigLen  = 14
	challengeLen      = 21
	SeqNone           = 0xFFFF // the ack's sequence number before any frame completed
	StatePairing      = 0x01
	StateClaimed      = 0x02
	FeatureGlobe      = 0x0001
	FeatureAbsolute   = 0x0002
	MoveToHome        = 0x01
	MoveToPrecise     = 0x02
	ButtonLeft        = 0x01
	ButtonRight       = 0x02
	ButtonMiddle      = 0x04
	ButtonBack        = 0x08
	ButtonForward     = 0x10
	CornerTopLeft     = 0
	CornerTopRight    = 1
	CornerBottomLeft  = 2
	CornerBottomRight = 3
)

// Frame-level errors.
var (
	ErrShort     = errors.New("proto: frame shorter than its header")
	ErrVersion   = errors.New("proto: unknown frame version")
	ErrTruncated = errors.New("proto: a record runs past the end of the frame")
)

// Record is one record: a type and its payload.
type Record struct {
	Type byte
	Data []byte
}

// Frame is a sequence number and its records.
type Frame struct {
	Seq     uint16
	Records []Record
}

// Len is the encoded length of the frame.
func (f Frame) Len() int {
	n := HeaderLen
	for _, r := range f.Records {
		n += 2 + len(r.Data)
	}
	return n
}

// Encode returns the frame's bytes. It panics on a record longer than 255
// bytes, which the constructors never build.
func (f Frame) Encode() []byte {
	b := make([]byte, 0, f.Len())
	b = append(b, Version, byte(f.Seq), byte(f.Seq>>8))
	for _, r := range f.Records {
		if len(r.Data) > 255 {
			panic("proto: record too long")
		}
		b = append(b, r.Type, byte(len(r.Data)))
		b = append(b, r.Data...)
	}
	return b
}

// Decode splits a frame into records. On ErrTruncated it returns the
// records before the bad one.
func Decode(b []byte) (Frame, error) {
	if len(b) < HeaderLen {
		return Frame{}, ErrShort
	}
	if b[0] != Version {
		return Frame{}, ErrVersion
	}
	f := Frame{Seq: binary.LittleEndian.Uint16(b[1:])}
	p := b[HeaderLen:]
	for len(p) > 0 {
		if len(p) < 2 || int(p[1])+2 > len(p) {
			return f, ErrTruncated
		}
		n := int(p[1])
		f.Records = append(f.Records, Record{Type: p[0], Data: p[2 : 2+n]})
		p = p[2+n:]
	}
	return f, nil
}

// Constructors for records from the app.

// Hello starts a session with the app's nonce.
func Hello(nonce [NonceLen]byte) Record { return Record{TypeHello, nonce[:]} }

// Auth answers the dongle's challenge.
func Auth(proof [ProofLen]byte) Record { return Record{TypeAuth, proof[:]} }

// Claim gives the dongle its key; only in pairing mode.
func Claim(key [KeyLen]byte) Record { return Record{TypeClaim, key[:]} }

// Ping asks for a pong with the same bytes (at most PingMax).
func Ping(data []byte) Record { return Record{TypePing, data} }

// Key presses (down) or releases a key of the keyboard page (0x07).
func Key(usage byte, down bool) Record { return Record{TypeKey, []byte{usage, b2u(down)}} }

// Consumer presses or releases a consumer control (page 0x0C).
func Consumer(usage uint16, down bool) Record {
	return Record{TypeConsumer, []byte{byte(usage), byte(usage >> 8), b2u(down)}}
}

// ReleaseAll releases every key and button.
func ReleaseAll() Record { return Record{TypeReleaseAll, nil} }

// Text types ASCII text (1 to TextMax bytes) with a US layout; see
// TextRecords for longer text.
func Text(s string) Record { return Record{TypeText, []byte(s)} }

// Chord presses the modifiers, then the key, then releases them all.
func Chord(mods, usage byte) Record { return Record{TypeChord, []byte{mods, usage}} }

// Globe presses or releases the Globe (fn) key.
func Globe(down bool) Record { return Record{TypeGlobe, []byte{b2u(down)}} }

// Move moves the pointer by raw counts.
func Move(dx, dy int16) Record {
	return Record{TypeMove, le16(uint16(dx), uint16(dy))}
}

// Buttons sets the mouse buttons held (Button* bits).
func Buttons(mask byte) Record { return Record{TypeButtons, []byte{mask}} }

// Wheel scrolls by notches; positive is down and right.
func Wheel(v, h int8) Record { return Record{TypeWheel, []byte{byte(v), byte(h)}} }

// Home pins the pointer in a corner (Corner*).
func Home(corner byte) Record { return Record{TypeHome, []byte{corner}} }

// MoveTo places the pointer at x, y (0 to 65535 across the screen).
func MoveTo(x, y uint16, flags byte) Record {
	return Record{TypeMoveTo, append(le16(x, y), flags)}
}

// Absolute sends the experimental absolute pointer report.
func Absolute(x, y uint16, buttons byte) Record {
	return Record{TypeAbsolute, append(le16(x, y), buttons)}
}

// PointerConfig describes the screen and the pointer's response; see
// "Pointer strategy" in the design note.
type PointerConfig struct {
	Width, Height uint16 // points
	GainX, GainY  uint16 // thousandths of a point per count
	Step          uint8  // counts per report, 1 to 127
	IntervalMS    uint8  // between reports, 1 to 100
	HomeCounts    uint16
	Tolerance     uint8 // tenths of a point
	ErrorPermille uint8
}

// DefaultPointerConfig matches the firmware's defaults.
var DefaultPointerConfig = PointerConfig{
	Width: 393, Height: 852, GainX: 1000, GainY: 1000, Step: 8, IntervalMS: 15,
	HomeCounts: 3000, Tolerance: 30, ErrorPermille: 20,
}

// Record encodes the configuration.
func (c PointerConfig) Record() Record {
	d := le16(c.Width, c.Height, c.GainX, c.GainY)
	d = append(d, c.Step, c.IntervalMS)
	d = append(d, le16(c.HomeCounts)...)
	d = append(d, c.Tolerance, c.ErrorPermille)
	return Record{TypePointerConfig, d}
}

// TextRecords splits ASCII text into text records of at most TextMax
// bytes. It returns an error for characters the dongle cannot type.
func TextRecords(s string) ([]Record, error) {
	for i := 0; i < len(s); i++ {
		if !textByteOK(s[i]) {
			return nil, fmt.Errorf("proto: cannot type %q at byte %d: only printable ASCII, tab and newline", s[i], i)
		}
	}
	var out []Record
	for len(s) > 0 {
		n := min(len(s), TextMax)
		out = append(out, Text(s[:n]))
		s = s[n:]
	}
	return out, nil
}

func textByteOK(c byte) bool { return (c >= 0x20 && c <= 0x7e) || c == '\n' || c == '\t' }

func b2u(b bool) byte {
	if b {
		return 1
	}
	return 0
}

func le16(v ...uint16) []byte {
	b := make([]byte, 0, 2*len(v))
	for _, x := range v {
		b = binary.LittleEndian.AppendUint16(b, x)
	}
	return b
}

// Check validates a record from the app with the firmware's rules. It
// returns 0, ErrCodeRecord or ErrCodeUnsupported.
func Check(r Record) int {
	d, n := r.Data, len(r.Data)
	var ok bool
	switch r.Type {
	case TypeHello, TypeAuth, TypeClaim:
		ok = n == 16
	case TypePing:
		ok = n <= PingMax
	case TypeKey:
		ok = n == 2 && d[0] != 0 && d[1] <= 1
	case TypeConsumer:
		ok = n == 3 && binary.LittleEndian.Uint16(d) != 0 && d[2] <= 1
	case TypeReleaseAll:
		ok = n == 0
	case TypeText:
		ok = n >= 1 && n <= TextMax
		for i := 0; ok && i < n; i++ {
			ok = textByteOK(d[i])
		}
	case TypeChord:
		ok = n == 2 && d[1] != 0
	case TypeGlobe:
		ok = n == 1 && d[0] <= 1
	case TypeMove:
		ok = n == 4
	case TypeButtons:
		ok = n == 1 && d[0] <= 0x1f
	case TypeWheel:
		ok = n == 2
	case TypeHome:
		ok = n == 1 && d[0] <= 3
	case TypeMoveTo:
		ok = n == 5 && d[4] <= 3
	case TypeAbsolute:
		ok = n == 5 && d[4] <= 0x1f
	case TypePointerConfig:
		ok = n == pointerConfigLen && pointerConfigOK(d)
	default:
		return ErrCodeUnsupported
	}
	if ok {
		return 0
	}
	return ErrCodeRecord
}

func pointerConfigOK(d []byte) bool {
	u := func(i int) uint16 { return binary.LittleEndian.Uint16(d[i:]) }
	return u(0) > 0 && u(2) > 0 && u(4) > 0 && u(6) > 0 && d[8] >= 1 && d[8] <= 127 &&
		d[9] >= 1 && d[9] <= 100 && u(10) > 0
}

func eventOK(r Record) bool {
	n := len(r.Data)
	switch r.Type {
	case TypeChallenge:
		return n == challengeLen
	case TypeAuthResult:
		return (n == 1 && r.Data[0] == 0) || (n == 17 && r.Data[0] == 1)
	case TypeAck:
		return n == 3
	case TypeError:
		return n == 4
	case TypePong:
		return n <= PingMax
	case TypeClaimResult:
		return n == 1 && r.Data[0] <= 1
	}
	return false
}

// Describe returns the canonical text form of a frame in either
// direction, as spec/vectors.txt writes it. The firmware's rhd_describe
// gives the same text.
func Describe(b []byte) string {
	f, err := Decode(b)
	switch err {
	case ErrShort:
		return "!frame"
	case ErrVersion:
		return "!version"
	}
	var s strings.Builder
	fmt.Fprintf(&s, "v1 seq=%d", f.Seq)
	for _, r := range f.Records {
		s.WriteString("; ")
		s.WriteString(DescribeRecord(r))
	}
	if err == ErrTruncated {
		s.WriteString("; !truncated")
	}
	return s.String()
}

// DescribeRecord returns the canonical text form of one record.
func DescribeRecord(r Record) string {
	d := r.Data
	var known, valid bool
	if r.Type&0x80 != 0 {
		known = r.Type >= TypeChallenge && r.Type <= TypeClaimResult
		valid = eventOK(r)
	} else {
		c := Check(r)
		known, valid = c != ErrCodeUnsupported, c == 0
	}
	switch {
	case !known:
		return fmt.Sprintf("unknown type=0x%02x data=%x", r.Type, d)
	case !valid:
		return fmt.Sprintf("bad type=0x%02x data=%x", r.Type, d)
	}
	u16 := func(i int) uint16 { return binary.LittleEndian.Uint16(d[i:]) }
	switch r.Type {
	case TypeHello:
		return fmt.Sprintf("hello nonce=%x", d)
	case TypeAuth:
		return fmt.Sprintf("auth proof=%x", d)
	case TypeClaim:
		return fmt.Sprintf("claim key=%x", d)
	case TypePing:
		return fmt.Sprintf("ping data=%x", d)
	case TypeKey:
		return fmt.Sprintf("key usage=0x%02x down=%d", d[0], d[1])
	case TypeConsumer:
		return fmt.Sprintf("consumer usage=0x%04x down=%d", u16(0), d[2])
	case TypeReleaseAll:
		return "release_all"
	case TypeText:
		var s strings.Builder
		s.WriteString(`text "`)
		for _, c := range d {
			switch c {
			case '"':
				s.WriteString(`\"`)
			case '\\':
				s.WriteString(`\\`)
			case '\n':
				s.WriteString(`\n`)
			case '\t':
				s.WriteString(`\t`)
			default:
				s.WriteByte(c)
			}
		}
		s.WriteString(`"`)
		return s.String()
	case TypeChord:
		return fmt.Sprintf("chord mods=0x%02x usage=0x%02x", d[0], d[1])
	case TypeGlobe:
		return fmt.Sprintf("globe down=%d", d[0])
	case TypeMove:
		return fmt.Sprintf("move dx=%d dy=%d", int16(u16(0)), int16(u16(2)))
	case TypeButtons:
		return fmt.Sprintf("buttons mask=0x%02x", d[0])
	case TypeWheel:
		return fmt.Sprintf("wheel v=%d h=%d", int8(d[0]), int8(d[1]))
	case TypeHome:
		return fmt.Sprintf("home corner=%d", d[0])
	case TypeMoveTo:
		return fmt.Sprintf("move_to x=%d y=%d flags=0x%02x", u16(0), u16(2), d[4])
	case TypeAbsolute:
		return fmt.Sprintf("absolute x=%d y=%d buttons=0x%02x", u16(0), u16(2), d[4])
	case TypePointerConfig:
		return fmt.Sprintf("pointer_config w=%d h=%d gx=%d gy=%d step=%d interval=%d home=%d tol=%d err=%d",
			u16(0), u16(2), u16(4), u16(6), d[8], d[9], u16(10), d[12], d[13])
	case TypeChallenge:
		return fmt.Sprintf("challenge nonce=%x fw=%d.%d features=0x%04x state=0x%02x", d[:16], d[16], d[17], u16(18), d[20])
	case TypeAuthResult:
		if d[0] == 1 {
			return fmt.Sprintf("auth_result ok=1 proof=%x", d[1:])
		}
		return "auth_result ok=0"
	case TypeAck:
		return fmt.Sprintf("ack seq=%d credits=%d", u16(0), d[2])
	case TypeError:
		return fmt.Sprintf("error seq=%d index=%d code=%d", u16(0), d[2], d[3])
	case TypePong:
		return fmt.Sprintf("pong data=%x", d)
	case TypeClaimResult:
		return fmt.Sprintf("claim_result ok=%d", d[0])
	}
	return ""
}
