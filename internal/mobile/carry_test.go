package mobile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func carryPath(t *testing.T) string {
	t.Helper()
	d, err := configDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(d, hostShareCarryFile)
}

// restartHost stops host mode and starts it again, returning the new state.
func restartHost(t *testing.T) hostDoc {
	t.Helper()
	StopHost()
	if err := StartHost(); err != nil {
		t.Fatal(err)
	}
	return waitDoc(t, "the host again", func(d hostDoc) bool { return d.On && d.Password != "" })
}

func TestShareCarrySamePassword(t *testing.T) {
	u := startUnattended(t)
	if err := SetHostReadmit(5); err != nil {
		t.Fatal(err)
	}
	_, c := u.allow(u.device, true)
	c.conn.Close()
	StopHost()
	if _, err := os.Stat(carryPath(t)); err != nil {
		t.Fatalf("no carry saved: %v", err)
	}
	if err := StartHost(); err != nil {
		t.Fatal(err)
	}
	d := waitDoc(t, "the host again", func(d hostDoc) bool { return d.On && d.Password != "" })
	if d.Password != u.pw {
		t.Fatal("the password changed across shares")
	}
	if _, err := os.Stat(carryPath(t)); err == nil {
		t.Fatal("carry file not deleted at start")
	}
	if len(d.Allowed) != 1 || !d.Allowed[0].Control {
		t.Fatalf("allowed %+v", d.Allowed)
	}
	u.addr = func() string { run, _ := runningHost(); return run.h.Addr().String() }()
	c2 := u.quick()
	if c2.err != nil {
		t.Fatal(c2.err)
	}
	defer c2.conn.Close()
	u.noRequest()
}

func TestShareCarryStale(t *testing.T) {
	u := startUnattended(t)
	if err := SetHostReadmit(1); err != nil {
		t.Fatal(err)
	}
	_, c := u.allow(u.device, true)
	c.conn.Close()
	StopHost()
	// Pretend it stopped well before the window.
	cr, ok := loadShareCarry()
	if !ok {
		t.Fatal("no carry")
	}
	cr.Stopped = time.Now().Add(-time.Hour)
	for i := range cr.Devices {
		cr.Devices[i].LastSeen = cr.Stopped
	}
	if err := saveShareCarry(cr); err != nil {
		t.Fatal(err)
	}
	d := restartHostNoStop(t)
	if d.Password == u.pw {
		t.Fatal("stale carry kept the password")
	}
	if len(d.Allowed) != 0 {
		t.Fatalf("stale devices allowed: %+v", d.Allowed)
	}
	if _, err := os.Stat(carryPath(t)); err == nil {
		t.Fatal("stale carry file not deleted")
	}
	u.pw = d.Password
	run, _ := runningHost()
	u.addr = run.h.Addr().String()
	_, c3 := u.allow(u.device, false) // asked again
	c3.conn.Close()
}

func restartHostNoStop(t *testing.T) hostDoc {
	t.Helper()
	if err := StartHost(); err != nil {
		t.Fatal(err)
	}
	return waitDoc(t, "the host again", func(d hostDoc) bool { return d.On && d.Password != "" })
}

func TestShareCarryRegenerate(t *testing.T) {
	u := startUnattended(t)
	if err := RegenerateHostPassword(); err != nil {
		t.Fatal(err)
	}
	d := waitDoc(t, "new password", func(d hostDoc) bool { return d.Password != "" && d.Password != u.pw })
	d2 := restartHost(t)
	if d2.Password != d.Password {
		t.Fatalf("regenerated password not kept: %q vs %q", d2.Password, d.Password)
	}
	if err := saveShareCarry(shareCarry{Password: u.pw, Stopped: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := RegenerateHostPassword(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(carryPath(t)); err == nil {
		t.Fatal("regenerate left the carry")
	}
}

func TestKeepAcrossSharesOff(t *testing.T) {
	u := startUnattended(t)
	if !KeepAcrossShares() {
		t.Fatal("not on by default")
	}
	if d := hostDocNow(t); !d.KeepAcrossShares {
		t.Fatal("keep_across_shares not reported")
	}
	StopHost()
	if _, err := os.Stat(carryPath(t)); err != nil {
		t.Fatal("no carry")
	}
	if err := SetKeepAcrossShares(false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(carryPath(t)); err == nil {
		t.Fatal("carry file remains")
	}
	d := restartHostNoStop(t)
	if d.Password == u.pw {
		t.Fatal("password kept while off")
	}
	StopHost()
	if _, err := os.Stat(carryPath(t)); err == nil {
		t.Fatal("carry saved while off")
	}
}

func TestShareCarryDisconnectedNotCarried(t *testing.T) {
	u := startUnattended(t)
	_, c := u.allow(u.device, true)
	defer c.conn.Close()
	d := hostDocNow(t)
	if len(d.Sessions) != 1 {
		t.Fatalf("sessions %+v", d.Sessions)
	}
	if err := DisconnectHostSession(d.Sessions[0].ID); err != nil {
		t.Fatal(err)
	}
	StopHost()
	cr, ok := loadShareCarry()
	if !ok {
		t.Fatal("no carry")
	}
	if len(cr.Devices) != 0 {
		t.Fatalf("disconnected device carried: %+v", cr.Devices)
	}
}

func TestShareCarryNeverOwnPassword(t *testing.T) {
	u := startUnattended(t)
	const own = "Own-secret-42x!"
	if err := SetHostFixedPassword(own); err != nil {
		t.Fatal(err)
	}
	StopHost()
	for _, p := range []string{carryPath(t)} {
		if b, err := os.ReadFile(p); err == nil && (strings.Contains(string(b), own) || strings.Contains(string(b), u.pw)) {
			t.Fatal("carry holds the owner's own or an unused password")
		}
	}
}

// With the owner's own password, the devices the owner allowed still come
// back without asking at the next sharing (an iPhone's sharing ends each
// time it locks), as long as the password stays the same. The carry never
// holds the own password.
func TestShareCarryOwnPasswordDevices(t *testing.T) {
	u := startUnattended(t)
	const own = "Garden-42-Ok"
	if err := SetHostFixedPassword(own); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetHostFixedPassword("") })
	u.pw = own
	_, c := u.allow(u.device, false)
	c.conn.Close()
	StopHostWithReason("locked")
	b, err := os.ReadFile(carryPath(t))
	if err != nil {
		t.Fatalf("no carry saved: %v", err)
	}
	if strings.Contains(string(b), own) || strings.Contains(strings.ToLower(string(b)), strings.ToLower(own)) {
		t.Fatal("carry holds the owner's own password")
	}
	restart := func() hostDoc {
		t.Helper()
		if err := StartHost(); err != nil {
			t.Fatal(err)
		}
		d := waitDoc(t, "the host again", func(d hostDoc) bool { return d.On && d.PasswordMode == "fixed" })
		run, _ := runningHost()
		u.addr = run.h.Addr().String()
		return d
	}
	d := restart()
	if len(d.Allowed) != 1 || d.Allowed[0].Control {
		t.Fatalf("allowed %+v", d.Allowed)
	}
	c2 := u.quick()
	if c2.err != nil {
		t.Fatal(c2.err)
	}
	u.noRequest()
	c2.conn.Close()

	// A changed own password asks every device again.
	StopHostWithReason("locked")
	if _, err := os.Stat(carryPath(t)); err != nil {
		t.Fatalf("no carry saved the second time: %v", err)
	}
	const other = "Orchard-17-Ok"
	if err := SetHostFixedPassword(other); err != nil {
		t.Fatal(err)
	}
	if d := restart(); len(d.Allowed) != 0 {
		t.Fatalf("devices allowed after the own password changed: %+v", d.Allowed)
	}
}

// On Android turning host mode off ends what the owner allowed, and the
// next start has a new temporary password: there is no carry there unless
// the owner chose one (the app has no switch for it). The carry was on for
// every system, so a device allowed before came back unasked, with the
// control it had, when host mode was turned on again.
func TestNoShareCarryByDefaultOnAndroid(t *testing.T) {
	was := carryByDefault.Load()
	carryByDefault.Store(false)
	t.Cleanup(func() { carryByDefault.Store(was) })
	u := startUnattended(t)
	if KeepAcrossShares() {
		t.Fatal("the carry is on though nobody chose it")
	}
	_, c := u.allow(u.device, true)
	c.conn.Close()
	StopHost()
	if _, err := os.Stat(carryPath(t)); err == nil {
		t.Fatal("turning host mode off left a carry")
	}
	if err := StartHost(); err != nil {
		t.Fatal(err)
	}
	d := waitDoc(t, "the host again", func(d hostDoc) bool { return d.On && d.Password != "" })
	if d.Password == u.pw {
		t.Fatal("the temporary password of the last run is back")
	}
	if len(d.Allowed) != 0 {
		t.Fatalf("devices allowed in the last run are allowed again: %+v", d.Allowed)
	}
	// The device is asked about again, like a new one.
	u.pw = d.Password
	u.addr = func() string { run, _ := runningHost(); return run.h.Addr().String() }()
	u.deny(u.device)

	// A carry left by a version that kept one is not used, and goes.
	StopHost()
	if err := saveShareCarry(shareCarry{Password: "left-over-1", Stopped: time.Now(),
		Devices: []carriedDevice{{Fingerprint: "ab:cd", Name: "old", Control: true, LastSeen: time.Now()}}}); err != nil {
		t.Fatal(err)
	}
	if err := StartHost(); err != nil {
		t.Fatal(err)
	}
	d = waitDoc(t, "the host a third time", func(d hostDoc) bool { return d.On && d.Password != "" })
	if d.Password == "left-over-1" || len(d.Allowed) != 0 {
		t.Fatalf("a carry that was left over was used: %+v", d.Allowed)
	}
	if _, err := os.Stat(carryPath(t)); err == nil {
		t.Fatal("the carry that was left over is still there")
	}

	// The owner's choice counts on every system.
	if err := SetKeepAcrossShares(true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetKeepAcrossShares(false) })
	if !KeepAcrossShares() {
		t.Fatal("a chosen carry is not kept")
	}
	StopHost()
	if _, err := os.Stat(carryPath(t)); err != nil {
		t.Fatalf("a chosen carry is not saved: %v", err)
	}
}
