package wayland

import (
	"strings"
	"testing"
)

// TestUSKeysyms: every printable ASCII character, Return and Tab are on
// the US keyboard, on the keys of the evdev codes.
func TestUSKeysyms(t *testing.T) {
	m := usKeysyms()
	for r := rune(0x20); r <= 0x7e; r++ {
		if _, ok := m[uint32(r)]; !ok {
			t.Errorf("%q is not on the US keyboard", r)
		}
	}
	for sym, want := range map[uint32]usKey{'a': {30, false}, 'A': {30, true}, '1': {2, false}, '!': {2, true}, '|': {43, true},
		'/': {53, false}, '~': {41, true}, ' ': {57, false}, 0xff0d: {28, false}, 0xff09: {15, false}} {
		if got := m[sym]; got != want {
			t.Errorf("%#x on %+v, want %+v", sym, got, want)
		}
	}
	if len(m) != 95+2 {
		t.Errorf("%d keysyms", len(m))
	}
}

// TestKeymapWith binds keysyms to spare keys: keys the US keymap names but
// binds nothing to, up to keycode 255.
func TestKeymapWith(t *testing.T) {
	spare := spareKeys()
	if len(spare) < 8 {
		t.Fatalf("%d spare keys", len(spare))
	}
	for _, k := range spare {
		if k.code < 8 || k.code > 255 || strings.Contains(usKeymap, "key <"+k.name+">") {
			t.Errorf("spare key %+v", k)
		}
	}
	km, err := keymapWith([]uint32{0xe9, 0x10020ac})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"key <" + spare[0].name + "> { [ 0xe9 ] };", "key <" + spare[1].name + "> { [ 0x10020ac ] };"} {
		i := strings.Index(km, want)
		if i < 0 || i < strings.Index(km, "xkb_symbols") {
			t.Errorf("no %q in the symbols", want)
		}
	}
	if !strings.HasSuffix(km, "};\n\n};\n") || len(km) <= len(usKeymap) {
		t.Errorf("the keymap ends %q", km[len(km)-20:])
	}
	if _, err := keymapWith(make([]uint32, len(spare)+1)); err == nil {
		t.Error("bound more keysyms than there are spare keys")
	}
	if _, err := keymapWith([]uint32{5}); err == nil {
		t.Error("bound a keysym XKB reads as a digit")
	}
}
