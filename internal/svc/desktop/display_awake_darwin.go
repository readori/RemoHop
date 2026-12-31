package desktop

import (
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/ebitengine/purego"

	"github.com/readori/RemoHop/internal/inject"
)

// macOS reports no active display while the displays sleep ("turn display
// off when inactive"), so a viewer who connects to a Mac whose screen has
// gone dark would get no picture. The host wakes the displays the way a
// local key press does (IOPMAssertionDeclareUserActivity) and waits for
// them, and keeps them on while a remote desktop session runs
// (PreventUserIdleDisplaySleep), as Screen Sharing does. The system's own
// sleep settings decide the rest; neither wakes a Mac that is asleep.

var (
	pwOnce sync.Once
	pwErr  error

	pwDeclareUserActivity func(name uintptr, typ uint32, id *uint32) int32
	pwAssertionCreate     func(typ uintptr, level uint32, name uintptr, id *uint32) int32
	pwAssertionRelease    func(id uint32) int32
	pwCFString            func(alloc uintptr, s string, enc uint32) uintptr

	pwName, pwPreventDisplaySleep uintptr
)

func pwLoad() error {
	pwOnce.Do(func() {
		iokit, err := purego.Dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			pwErr = err
			return
		}
		cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			pwErr = err
			return
		}
		for _, f := range []struct {
			lib  uintptr
			name string
			fptr any
		}{
			{iokit, "IOPMAssertionDeclareUserActivity", &pwDeclareUserActivity},
			{iokit, "IOPMAssertionCreateWithName", &pwAssertionCreate},
			{iokit, "IOPMAssertionRelease", &pwAssertionRelease},
			{cf, "CFStringCreateWithCString", &pwCFString},
		} {
			sym, err := purego.Dlsym(f.lib, f.name)
			if err != nil {
				pwErr = err
				return
			}
			purego.RegisterFunc(f.fptr, sym)
		}
		// Kept for the life of the process.
		pwName = pwCFString(0, "RemoHop remote desktop", cfStringEncodingUTF8)
		pwPreventDisplaySleep = pwCFString(0, "PreventUserIdleDisplaySleep", cfStringEncodingUTF8)
		if pwName == 0 || pwPreventDisplaySleep == 0 {
			pwErr = errors.New("cannot make the power assertion's strings")
		}
	})
	return pwErr
}

// macDisplayWake is how long the host waits for the displays to wake.
var macDisplayWake = 5 * time.Second

// macListedWake is how long it waits for a display that macOS lists as
// active and asleep at once. The capture is tried anyway after that.
const macListedWake = 2 * time.Second

// mainAsleep reports whether the main display is listed and asleep.
func mainAsleep(ds []inject.DisplayGeometry) bool {
	for _, d := range ds {
		if d.Main {
			return d.Asleep
		}
	}
	return false
}

// macDisplaysAwake is inject.MacDisplays, but when the displays are asleep
// it wakes them and waits up to macDisplayWake for them. A Mac may also go
// on listing a sleeping display as active; a capture of it delivers no
// picture, so it is woken as well.
func macDisplaysAwake() ([]inject.DisplayGeometry, error) {
	ds, err := inject.MacDisplays()
	none := errors.Is(err, inject.ErrNoDisplay)
	if !none && (err != nil || !mainAsleep(ds)) || pwLoad() != nil {
		return ds, err
	}
	var id uint32
	if r := pwDeclareUserActivity(pwName, 0 /* kIOPMUserActiveLocal */, &id); r != 0 {
		slog.Warn("desktop: cannot wake the displays", "ioreturn", r)
		return ds, err
	}
	defer pwAssertionRelease(id)
	t0, wait := time.Now(), macDisplayWake
	if !none {
		wait = macListedWake
	}
	for time.Since(t0) < wait {
		time.Sleep(100 * time.Millisecond)
		if ds, err = inject.MacDisplays(); err == nil && !mainAsleep(ds) {
			slog.Info("desktop: woke the displays for a remote desktop", "after", time.Since(t0).Round(10*time.Millisecond))
			return ds, nil
		}
	}
	if err == nil {
		slog.Warn("desktop: macOS still reports the display asleep", "after", wait)
		return ds, nil
	}
	return nil, errors.New("no display available on the host: macOS reports no active display, and the displays did not wake within " +
		macDisplayWake.String() + " (is a user logged in to the desktop?)")
}

var (
	pwMu    sync.Mutex
	pwUsers int
	pwID    uint32
)

// keepDisplayOn keeps the displays from sleeping while a remote desktop
// session runs; the returned function lets go.
func keepDisplayOn() func() {
	if pwLoad() != nil {
		return func() {}
	}
	pwMu.Lock()
	defer pwMu.Unlock()
	if pwUsers == 0 {
		var id uint32
		if r := pwAssertionCreate(pwPreventDisplaySleep, 255 /* kIOPMAssertionLevelOn */, pwName, &id); r != 0 {
			slog.Warn("desktop: cannot keep the displays on", "ioreturn", r)
			return func() {}
		}
		pwID = id
	}
	pwUsers++
	var once sync.Once
	return func() {
		once.Do(func() {
			pwMu.Lock()
			defer pwMu.Unlock()
			if pwUsers--; pwUsers == 0 {
				pwAssertionRelease(pwID)
				pwID = 0
			}
		})
	}
}
