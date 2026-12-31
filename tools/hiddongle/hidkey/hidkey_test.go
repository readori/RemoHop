package hidkey

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

var update = flag.Bool("update", false, "rewrite spec/keycodes.json from the table")

var keycodesPath = filepath.Join("..", "..", "..", "hardware", "hid-dongle", "spec", "keycodes.json")

func TestFromCode(t *testing.T) {
	cases := []struct {
		code string
		want Key
	}{
		// Spot checks against the HID Usage Tables (keyboard page 0x07).
		{"KeyA", Key{PageKeyboard, 0x04}},
		{"KeyZ", Key{PageKeyboard, 0x1D}},
		{"Digit1", Key{PageKeyboard, 0x1E}},
		{"Digit0", Key{PageKeyboard, 0x27}},
		{"Enter", Key{PageKeyboard, 0x28}},
		{"Space", Key{PageKeyboard, 0x2C}},
		{"Backquote", Key{PageKeyboard, 0x35}},
		{"F1", Key{PageKeyboard, 0x3A}},
		{"F12", Key{PageKeyboard, 0x45}},
		{"F13", Key{PageKeyboard, 0x68}},
		{"F24", Key{PageKeyboard, 0x73}},
		{"ArrowUp", Key{PageKeyboard, 0x52}},
		{"Numpad1", Key{PageKeyboard, 0x59}},
		{"Numpad9", Key{PageKeyboard, 0x61}},
		{"Numpad0", Key{PageKeyboard, 0x62}},
		{"IntlBackslash", Key{PageKeyboard, 0x64}},
		{"ControlLeft", Key{PageKeyboard, 0xE0}},
		{"MetaRight", Key{PageKeyboard, 0xE7}},
		{"OSLeft", Key{PageKeyboard, 0xE3}},
		{"AudioVolumeUp", Key{PageConsumer, 0xE9}},
		{"BrowserHome", Key{PageConsumer, 0x223}},
	}
	for _, c := range cases {
		got, ok := FromCode(c.code)
		if !ok || got != c.want {
			t.Errorf("FromCode(%q) = %#v, %v; want %#v", c.code, got, ok, c.want)
		}
	}
	if _, ok := FromCode("Fn"); ok {
		t.Error("Fn has no HID usage on the keyboard page")
	}
	if !IsModifier(Key{PageKeyboard, 0xE1}) || IsModifier(Key{PageKeyboard, 0x04}) || IsModifier(Key{PageConsumer, 0xE2}) {
		t.Error("IsModifier")
	}
}

func TestTableIsUnique(t *testing.T) {
	// Each usage belongs to one code, apart from the old OS names.
	seen := map[Key]string{}
	for _, code := range Codes() {
		if code == "OSLeft" || code == "OSRight" {
			continue
		}
		k, _ := FromCode(code)
		if k.Usage == 0 || (k.Page == PageKeyboard && k.Usage > keyboardUsageMaxValue) {
			t.Errorf("%s: usage %#x", code, k.Usage)
		}
		if prev, dup := seen[k]; dup {
			t.Errorf("%s and %s both map to %#v", prev, code, k)
		}
		seen[k] = code
	}
	if n := len(Codes()); n < 130 {
		t.Errorf("only %d codes", n)
	}
}

func TestParseCombo(t *testing.T) {
	cases := []struct {
		in   string
		want Combo
	}{
		{"cmd+h", Combo{Mods: ModLeftGUI, Key: Key{PageKeyboard, 0x0B}}},
		{"Cmd+Space", Combo{Mods: ModLeftGUI, Key: Key{PageKeyboard, 0x2C}}},
		{"cmd+shift+3", Combo{Mods: ModLeftGUI | ModLeftShift, Key: Key{PageKeyboard, 0x20}}},
		{"ctrl+alt+delete", Combo{Mods: ModLeftCtrl | ModLeftAlt, Key: Key{PageKeyboard, 0x4C}}},
		{"globe+up", Combo{Globe: true, Key: Key{PageKeyboard, 0x52}}},
		{"fn+h", Combo{Globe: true, Key: Key{PageKeyboard, 0x0B}}},
		{"option+f5", Combo{Mods: ModLeftAlt, Key: Key{PageKeyboard, 0x3E}}},
		{"cmd+tab", Combo{Mods: ModLeftGUI, Key: Key{PageKeyboard, 0x2B}}},
		{"cmd++", Combo{Mods: ModLeftGUI | ModLeftShift, Key: Key{PageKeyboard, 0x2E}}},
		{"shift", Combo{Mods: ModLeftShift}},
		{"esc", Combo{Key: Key{PageKeyboard, 0x29}}},
		{"KeyQ", Combo{Key: Key{PageKeyboard, 0x14}}},
		{"AudioVolumeDown", Combo{Key: Key{PageConsumer, 0xEA}}},
	}
	for _, c := range cases {
		got, err := ParseCombo(c.in)
		if err != nil || got != c.want {
			t.Errorf("ParseCombo(%q) = %#v, %v; want %#v", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"cmd+", "h+cmd", "cmd+nosuchkey", "super+h"} {
		if _, err := ParseCombo(bad); err == nil {
			t.Errorf("ParseCombo(%q): no error", bad)
		}
	}
}

func TestKeycodesJSON(t *testing.T) {
	want, err := json.MarshalIndent(Table(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if *update {
		if err := os.WriteFile(keycodesPath, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(keycodesPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s is out of date: run go test ./hidkey -update", keycodesPath)
	}
}
