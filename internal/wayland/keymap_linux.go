package wayland

import (
	_ "embed"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// A virtual keyboard brings its own keymap (zwp_virtual_keyboard_v1.keymap),
// and the compositor reads its key codes through it, not through the
// desktop's layout. RemoHop uploads a US keyboard: the viewer's key codes
// are physical positions (domToEvdev in the desktop service), so a key
// types what it would on a US keyboard, and shortcuts work as on any
// layout that has the key.
//
// A character the US keyboard cannot type is typed the way wtype does it:
// a keymap with that character's keysym bound to a key nothing else uses is
// uploaded, the key is pressed and released, and the US keymap is put back.

// usKeymap is the US keymap, compiled by libxkbcommon (see the comment at
// the top of the file; xkeyboard-config is MIT licensed).
//
//go:embed keymap_us.xkb
var usKeymap string

// usRows are the keys of a US keyboard that type characters: from an evdev
// code on, the characters each key types alone and with Shift.
var usRows = []struct {
	code     uint32
	lo, high string
}{
	{2, "1234567890-=", "!@#$%^&*()_+"},
	{16, "qwertyuiop[]", "QWERTYUIOP{}"},
	{30, "asdfghjkl;'`", "ASDFGHJKL:\"~"},
	{43, `\zxcvbnm,./`, "|ZXCVBNM<>?"},
	{57, " ", " "},
}

// Evdev codes of keys the keymap code needs (linux/input-event-codes.h).
const (
	evdevEnter      = 28
	evdevTab        = 15
	evdevLeftShift  = 42
	xkbKeycodeShift = 8 // an XKB keycode is the evdev code + 8
)

// usKey is how a US keyboard types a keysym.
type usKey struct {
	code  uint32 // evdev
	shift bool
}

// usKeysyms maps the keysyms a US keyboard types to their keys: the
// printable ASCII characters (their keysyms are their code points),
// Return and Tab.
var usKeysyms = sync.OnceValue(func() map[uint32]usKey {
	m := map[uint32]usKey{0xff0d: {code: evdevEnter}, 0xff09: {code: evdevTab}}
	for _, r := range usRows {
		lo, hi := []rune(r.lo), []rune(r.high)
		for i := range lo {
			code := r.code + uint32(i)
			if _, ok := m[uint32(lo[i])]; !ok {
				m[uint32(lo[i])] = usKey{code: code}
			}
			if _, ok := m[uint32(hi[i])]; !ok {
				m[uint32(hi[i])] = usKey{code: code, shift: true}
			}
		}
	}
	return m
})

// spareKey is a key the US keymap names but binds to nothing.
type spareKey struct {
	name string
	code uint32 // XKB keycode
}

var (
	keycodeLine = regexp.MustCompile(`(?m)^\s*<([^>]+)>\s*=\s*(\d+);`)
	symbolsLine = regexp.MustCompile(`(?m)^\s*key\s+<([^>]+)>`)
)

// spareKeys are the keys of the US keymap without symbols, up to keycode
// 255: an X11 program (through XWayland) knows no higher keycode.
var spareKeys = sync.OnceValue(func() []spareKey {
	bound := map[string]bool{}
	for _, m := range symbolsLine.FindAllStringSubmatch(usKeymap, -1) {
		bound[m[1]] = true
	}
	var out []spareKey
	for _, m := range keycodeLine.FindAllStringSubmatch(usKeymap, -1) {
		code, err := strconv.Atoi(m[2])
		if err != nil || code > 255 || bound[m[1]] {
			continue
		}
		out = append(out, spareKey{name: m[1], code: uint32(code)})
	}
	return out
})

// keymapWith is the US keymap with each of syms bound to a spare key, in
// order: syms[i] on spareKeys()[i]. There must not be more syms than spare
// keys, and each must be at least 10 (XKB reads the numbers 0 to 9 as the
// digit keys' keysyms).
func keymapWith(syms []uint32) (string, error) {
	spare := spareKeys()
	if len(syms) > len(spare) {
		return "", fmt.Errorf("%d characters to bind and %d spare keys", len(syms), len(spare))
	}
	start := strings.Index(usKeymap, "xkb_symbols")
	end := -1
	if start >= 0 {
		end = strings.Index(usKeymap[start:], "\n};")
	}
	if end < 0 {
		return "", fmt.Errorf("the US keymap has no symbols section")
	}
	end += start + 1
	var b strings.Builder
	b.WriteString(usKeymap[:end])
	for i, sym := range syms {
		if sym < 10 {
			return "", fmt.Errorf("keysym %#x cannot be bound", sym)
		}
		fmt.Fprintf(&b, "\tkey <%s> { [ %#x ] };\n", spare[i].name, sym)
	}
	b.WriteString(usKeymap[end:])
	return b.String(), nil
}
