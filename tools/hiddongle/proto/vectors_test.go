package proto

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// specDir holds the vectors shared with the firmware's tests.
var specDir = filepath.Join("..", "..", "..", "hardware", "hid-dongle", "spec")

type vector struct {
	name string
	hex  string
	desc string
}

// readVectors reads name|hex|description lines; # starts a comment.
func readVectors(t *testing.T, file string) []vector {
	t.Helper()
	f, err := os.Open(filepath.Join(specDir, file))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []vector
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		parts := strings.SplitN(s, "|", 3)
		if len(parts) != 3 {
			t.Fatalf("%s:%d: want name|hex|description", file, line)
		}
		out = append(out, vector{parts[0], parts[1], parts[2]})
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func nonce(start byte) (n [16]byte) {
	for i := range n {
		n[i] = start + byte(i)
	}
	return
}

func frame(seq uint16, recs ...Record) Frame { return Frame{Seq: seq, Records: recs} }

// built gives, for the vectors that the constructors can build, the frame
// they must encode to.
var built = map[string]Frame{
	"hello":          frame(0, Hello(nonce(0x00))),
	"auth":           frame(1, Auth([16]byte{0x37, 0x31, 0x3d, 0x5e, 0x6f, 0x46, 0x94, 0xc0, 0x90, 0x0e, 0xc0, 0xbb, 0xe9, 0x0e, 0x51, 0x3a})),
	"claim":          frame(2, Claim(nonce(0x00))),
	"ping_empty":     frame(3, Ping(nil)),
	"ping_data":      frame(3, Ping([]byte{1, 2, 3, 4})),
	"key_a_down":     frame(4, Key(0x04, true)),
	"key_shift_a":    frame(5, Key(0xE1, true), Key(0x04, true), Key(0x04, false), Key(0xE1, false)),
	"consumer_home":  frame(6, Consumer(0x0223, true), Consumer(0x0223, false)),
	"release_all":    frame(7, ReleaseAll()),
	"text_escapes":   frame(8, Text("Hi, \"you\"\\\n\t!")),
	"chord_cmd_h":    frame(9, Chord(0x08, 0x0b)),
	"globe":          frame(10, Globe(true), Globe(false)),
	"move_negative":  frame(0x0102, Move(5, -5), Move(-300, 1000)),
	"buttons":        frame(11, Buttons(ButtonLeft), Buttons(0)),
	"wheel":          frame(12, Wheel(-3, 2)),
	"home":           frame(13, Home(CornerBottomRight)),
	"move_to":        frame(14, MoveTo(32768, 65535, MoveToPrecise)),
	"absolute":       frame(15, Absolute(100, 200, ButtonLeft)),
	"pointer_config": frame(16, DefaultPointerConfig.Record()),
	"seq_max_empty":  frame(65535),
	"empty":          frame(0),
}

func TestVectors(t *testing.T) {
	seen := map[string]bool{}
	for _, v := range readVectors(t, "vectors.txt") {
		seen[v.name] = true
		b, err := hex.DecodeString(strings.ReplaceAll(v.hex, " ", ""))
		if err != nil {
			t.Errorf("%s: bad hex: %v", v.name, err)
			continue
		}
		if got := Describe(b); got != v.desc {
			t.Errorf("%s: Describe\n got %s\nwant %s", v.name, got, v.desc)
		}
		if f, ok := built[v.name]; ok {
			if got := f.Encode(); !bytes.Equal(got, b) {
				t.Errorf("%s: Encode\n got %x\nwant %x", v.name, got, b)
			}
		}
		// A valid frame decodes and encodes back to the same bytes.
		if f, err := Decode(b); err == nil {
			if got := f.Encode(); !bytes.Equal(got, b) {
				t.Errorf("%s: round trip %x", v.name, got)
			}
		}
	}
	for name := range built {
		if !seen[name] {
			t.Errorf("vector %q missing from vectors.txt", name)
		}
	}
}

func TestAuthVectors(t *testing.T) {
	vs := readVectors(t, "auth_vectors.txt")
	if len(vs) == 0 {
		t.Fatal("no auth vectors")
	}
	for _, v := range vs {
		// name|key dongle-nonce app-nonce|app-proof dongle-proof
		in, out := strings.Fields(v.hex), strings.Fields(v.desc)
		if len(in) != 3 || len(out) != 2 {
			t.Fatalf("%s: malformed", v.name)
		}
		var key, dn, an [16]byte
		for i, dst := range []*[16]byte{&key, &dn, &an} {
			b, _ := hex.DecodeString(in[i])
			copy(dst[:], b)
		}
		if got := AppProof(key, dn, an); hex.EncodeToString(got[:]) != out[0] {
			t.Errorf("%s: app proof %x, want %s", v.name, got, out[0])
		}
		if got := DongleProof(key, dn, an); hex.EncodeToString(got[:]) != out[1] {
			t.Errorf("%s: dongle proof %x, want %s", v.name, got, out[1])
		}
	}
}
