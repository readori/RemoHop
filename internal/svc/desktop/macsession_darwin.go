package desktop

import (
	"sync"

	"github.com/ebitengine/purego"
)

// The state of the macOS login session (CGSessionCopyCurrentDictionary):
// whether its screen is locked, and whether it has the console (not
// switched away from with fast user switching). Privacy mode must never be
// up then (docs/design/privacy-mode.md, "Lock and secure screens"). Any
// thread may ask.

var (
	macSessionOnce sync.Once
	macSessionOK   bool

	cgSessionCopyCurrentDictionary func() uintptr
	msCfDictionaryGetValue         func(dict, key uintptr) uintptr
	msCfBooleanGetValue            func(b uintptr) bool
	msCfStringCreateWithCString    func(alloc uintptr, s string, enc uint32) uintptr
	msCFRelease                    func(uintptr)

	macKeyLocked, macKeyOnConsole uintptr
)

const cfStringEncodingUTF8 = 0x08000100

func macSessionLoad() bool {
	macSessionOnce.Do(func() {
		cg, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return
		}
		cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return
		}
		for _, f := range []struct {
			lib  uintptr
			name string
			fptr any
		}{
			{cg, "CGSessionCopyCurrentDictionary", &cgSessionCopyCurrentDictionary},
			{cf, "CFDictionaryGetValue", &msCfDictionaryGetValue},
			{cf, "CFBooleanGetValue", &msCfBooleanGetValue},
			{cf, "CFStringCreateWithCString", &msCfStringCreateWithCString},
			{cf, "CFRelease", &msCFRelease},
		} {
			sym, err := purego.Dlsym(f.lib, f.name)
			if err != nil {
				return
			}
			purego.RegisterFunc(f.fptr, sym)
		}
		// Kept for the life of the process.
		macKeyLocked = msCfStringCreateWithCString(0, "CGSSessionScreenIsLocked", cfStringEncodingUTF8)
		macKeyOnConsole = msCfStringCreateWithCString(0, "kCGSSessionOnConsoleKey", cfStringEncodingUTF8)
		macSessionOK = macKeyLocked != 0 && macKeyOnConsole != 0
	})
	return macSessionOK
}

// macSessionLocked reports whether the session's screen is locked or the
// session does not have the console. A process without a login session
// (started over SSH before anyone logged in) reports false: it shows no
// cover anyway.
func macSessionLocked() (locked, away bool) {
	if !macSessionLoad() {
		return false, false
	}
	d := cgSessionCopyCurrentDictionary()
	if d == 0 {
		return false, false
	}
	defer msCFRelease(d)
	if v := msCfDictionaryGetValue(d, macKeyLocked); v != 0 && msCfBooleanGetValue(v) {
		locked = true
	}
	if v := msCfDictionaryGetValue(d, macKeyOnConsole); v != 0 && !msCfBooleanGetValue(v) {
		away = true
	}
	return locked, away
}

// platformPrivacyBlocked: privacy mode is never on while the screen is
// locked or the session has lost the console.
func platformPrivacyBlocked() (code, why string) {
	switch locked, away := macSessionLocked(); {
	case locked:
		return PrivacyEndedLocked, "the host's screen is locked"
	case away:
		return PrivacyEndedLocked, "the host's session does not have the console (another user is signed in at the screen)"
	}
	return "", ""
}
