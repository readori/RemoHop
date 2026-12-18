// Package hidkey maps DOM KeyboardEvent.code values, which the RemoHop
// console sends for each key, to USB HID usages for the dongle: keys of the
// keyboard page (0x07) and media and system keys of the consumer page
// (0x0C). Both name physical key positions, so the mapping is fixed; the
// phone's hardware keyboard layout decides what a position types.
//
// The iOS app carries the same table, generated from
// hardware/hid-dongle/spec/keycodes.json, which the tests here check
// against the table (go test ./hidkey -update rewrites it).
package hidkey

import (
	"fmt"
	"sort"
	"strings"
)

// Usage pages.
const (
	PageKeyboard = 0x07
	PageConsumer = 0x0C
)

// Key is a HID usage on a page.
type Key struct {
	Page  uint16
	Usage uint16
}

// Modifier bits of the keyboard report (and of a chord record).
const (
	ModLeftCtrl   = 0x01
	ModLeftShift  = 0x02
	ModLeftAlt    = 0x04
	ModLeftGUI    = 0x08
	ModRightCtrl  = 0x10
	ModRightShift = 0x20
	ModRightAlt   = 0x40
	ModRightGUI   = 0x80
)

// Consumer usages the console and the test tool use for iOS.
const (
	ConsumerPower         = 0x0030
	ConsumerBrightnessUp  = 0x006F
	ConsumerBrightnessDn  = 0x0070
	ConsumerNextTrack     = 0x00B5
	ConsumerPrevTrack     = 0x00B6
	ConsumerStop          = 0x00B7
	ConsumerPlayPause     = 0x00CD
	ConsumerMute          = 0x00E2
	ConsumerVolumeUp      = 0x00E9
	ConsumerVolumeDown    = 0x00EA
	ConsumerKeyboardShow  = 0x01AE // AL Keyboard Layout: shows or hides the on-screen keyboard on iOS
	ConsumerSearch        = 0x0221 // AC Search: Spotlight on iOS
	ConsumerHome          = 0x0223 // AC Home: the Home screen on iOS
	ConsumerBack          = 0x0224
	ConsumerLockScreen    = ConsumerPower
	firstModifierUsage    = 0xE0
	lastModifierUsage     = 0xE7
	keyboardUsageMaxValue = 0xFF
)

var keyboard = map[string]uint16{
	"Enter": 0x28, "Escape": 0x29, "Backspace": 0x2A, "Tab": 0x2B, "Space": 0x2C,
	"Minus": 0x2D, "Equal": 0x2E, "BracketLeft": 0x2F, "BracketRight": 0x30, "Backslash": 0x31,
	"IntlHash": 0x32, "Semicolon": 0x33, "Quote": 0x34, "Backquote": 0x35, "Comma": 0x36,
	"Period": 0x37, "Slash": 0x38, "CapsLock": 0x39,
	"PrintScreen": 0x46, "ScrollLock": 0x47, "Pause": 0x48, "Insert": 0x49, "Home": 0x4A,
	"PageUp": 0x4B, "Delete": 0x4C, "End": 0x4D, "PageDown": 0x4E,
	"ArrowRight": 0x4F, "ArrowLeft": 0x50, "ArrowDown": 0x51, "ArrowUp": 0x52,
	"NumLock": 0x53, "NumpadDivide": 0x54, "NumpadMultiply": 0x55, "NumpadSubtract": 0x56,
	"NumpadAdd": 0x57, "NumpadEnter": 0x58, "Numpad0": 0x62, "NumpadDecimal": 0x63,
	"IntlBackslash": 0x64, "ContextMenu": 0x65, "Power": 0x66, "NumpadEqual": 0x67,
	"Help": 0x75, "Undo": 0x7A, "Cut": 0x7B, "Copy": 0x7C, "Paste": 0x7D, "Find": 0x7E,
	"NumpadComma": 0x85, "IntlRo": 0x87, "KanaMode": 0x88, "IntlYen": 0x89,
	"Convert": 0x8A, "NonConvert": 0x8B, "Lang1": 0x90, "Lang2": 0x91,
	"ControlLeft": 0xE0, "ShiftLeft": 0xE1, "AltLeft": 0xE2, "MetaLeft": 0xE3,
	"ControlRight": 0xE4, "ShiftRight": 0xE5, "AltRight": 0xE6, "MetaRight": 0xE7,
	// Older names some browsers still send.
	"OSLeft": 0xE3, "OSRight": 0xE7,
}

// Media and system keys: iOS acts on the consumer page versions.
var consumer = map[string]uint16{
	"AudioVolumeMute": ConsumerMute, "AudioVolumeUp": ConsumerVolumeUp, "AudioVolumeDown": ConsumerVolumeDown,
	"MediaPlayPause": ConsumerPlayPause, "MediaStop": ConsumerStop,
	"MediaTrackNext": ConsumerNextTrack, "MediaTrackPrevious": ConsumerPrevTrack,
	"BrowserHome": ConsumerHome, "BrowserSearch": ConsumerSearch, "BrowserBack": ConsumerBack,
}

func init() {
	for i := 0; i < 26; i++ {
		keyboard["Key"+string(rune('A'+i))] = uint16(0x04 + i)
	}
	for i := 1; i <= 9; i++ {
		keyboard[fmt.Sprintf("Digit%d", i)] = uint16(0x1E + i - 1)
		keyboard[fmt.Sprintf("Numpad%d", i)] = uint16(0x59 + i - 1)
	}
	keyboard["Digit0"] = 0x27
	for i := 1; i <= 12; i++ {
		keyboard[fmt.Sprintf("F%d", i)] = uint16(0x3A + i - 1)
	}
	for i := 13; i <= 24; i++ {
		keyboard[fmt.Sprintf("F%d", i)] = uint16(0x68 + i - 13)
	}
}

// FromCode maps a DOM KeyboardEvent.code value.
func FromCode(code string) (Key, bool) {
	if u, ok := keyboard[code]; ok {
		return Key{PageKeyboard, u}, true
	}
	if u, ok := consumer[code]; ok {
		return Key{PageConsumer, u}, true
	}
	return Key{}, false
}

// IsModifier says whether a keyboard usage is a modifier key.
func IsModifier(k Key) bool {
	return k.Page == PageKeyboard && k.Usage >= firstModifierUsage && k.Usage <= lastModifierUsage
}

// Table returns the whole mapping by page, for spec/keycodes.json.
func Table() map[string]map[string]uint16 {
	cp := func(m map[string]uint16) map[string]uint16 {
		out := make(map[string]uint16, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	return map[string]map[string]uint16{"keyboard": cp(keyboard), "consumer": cp(consumer)}
}

// Combo is a parsed key combination such as "cmd+shift+3" or "globe+h".
type Combo struct {
	Mods  byte
	Globe bool
	Key   Key // zero when the combination is modifiers only
}

var modNames = map[string]byte{
	"cmd": ModLeftGUI, "command": ModLeftGUI, "meta": ModLeftGUI, "gui": ModLeftGUI, "win": ModLeftGUI,
	"ctrl": ModLeftCtrl, "control": ModLeftCtrl,
	"alt": ModLeftAlt, "opt": ModLeftAlt, "option": ModLeftAlt,
	"shift": ModLeftShift,
}

var shortNames = map[string]string{
	"enter": "Enter", "return": "Enter", "esc": "Escape", "escape": "Escape", "tab": "Tab",
	"space": "Space", "backspace": "Backspace", "delete": "Delete", "del": "Delete",
	"up": "ArrowUp", "down": "ArrowDown", "left": "ArrowLeft", "right": "ArrowRight",
	"home": "Home", "end": "End", "pgup": "PageUp", "pageup": "PageUp", "pgdn": "PageDown", "pagedown": "PageDown",
	"-": "Minus", "=": "Equal", "[": "BracketLeft", "]": "BracketRight", "\\": "Backslash",
	";": "Semicolon", "'": "Quote", "`": "Backquote", ",": "Comma", ".": "Period", "/": "Slash",
}

// ParseCombo parses modifiers and one key joined by "+": modifier names
// (cmd, ctrl, alt/option, shift, globe/fn), then a letter, a digit, a short
// name (enter, esc, up, f5…) or a DOM code (KeyH, ArrowUp, AudioVolumeUp).
func ParseCombo(s string) (Combo, error) {
	var c Combo
	parts := strings.Split(s, "+")
	if strings.HasSuffix(s, "++") { // "cmd++": the + key is Shift+Equal
		parts = append(parts[:len(parts)-2], "=")
		c.Mods |= ModLeftShift
	}
	for i, p := range parts {
		lp := strings.ToLower(strings.TrimSpace(p))
		if m, ok := modNames[lp]; ok {
			c.Mods |= m
			continue
		}
		if lp == "globe" || lp == "fn" {
			c.Globe = true
			continue
		}
		if i != len(parts)-1 {
			return Combo{}, fmt.Errorf("hidkey: %q: %q is not a modifier", s, p)
		}
		k, err := parseKey(strings.TrimSpace(p))
		if err != nil {
			return Combo{}, fmt.Errorf("hidkey: %q: %w", s, err)
		}
		c.Key = k
	}
	return c, nil
}

func parseKey(p string) (Key, error) {
	if k, ok := FromCode(p); ok {
		return k, nil
	}
	lp := strings.ToLower(p)
	if len(lp) == 1 && lp[0] >= 'a' && lp[0] <= 'z' {
		return Key{PageKeyboard, uint16(0x04 + lp[0] - 'a')}, nil
	}
	if len(lp) == 1 && lp[0] >= '0' && lp[0] <= '9' {
		k, _ := FromCode("Digit" + lp)
		return k, nil
	}
	if code, ok := shortNames[lp]; ok {
		k, _ := FromCode(code)
		return k, nil
	}
	if strings.HasPrefix(lp, "f") {
		if k, ok := FromCode("F" + lp[1:]); ok {
			return k, nil
		}
	}
	return Key{}, fmt.Errorf("unknown key %q", p)
}

// Codes lists the DOM codes in the table, sorted.
func Codes() []string {
	var out []string
	for k := range keyboard {
		out = append(out, k)
	}
	for k := range consumer {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
