package mobile

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestShareCarryRoundTrip(t *testing.T) {
	d := codesInit(t)
	want := shareCarry{
		Password: "abcdefgh",
		Stopped:  time.Unix(1700000000, 0).UTC(),
		Devices:  []carriedDevice{{Fingerprint: "fp1", Name: "phone", LastSeen: time.Unix(1700000100, 0).UTC()}},
	}
	if err := saveShareCarry(want); err != nil {
		t.Fatal(err)
	}
	got, ok := loadShareCarry()
	if !ok || got.Password != want.Password || !got.Stopped.Equal(want.Stopped) ||
		len(got.Devices) != 1 || got.Devices[0].Fingerprint != "fp1" || got.Devices[0].Name != "phone" {
		t.Fatalf("got %+v ok=%v", got, ok)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(filepath.Join(d, hostShareCarryFile))
		if err != nil {
			t.Fatal(err)
		}
		if m := st.Mode().Perm(); m != 0o600 {
			t.Fatalf("mode %o, want 600", m)
		}
	}
}

func TestShareCarryMissing(t *testing.T) {
	codesInit(t)
	if _, ok := loadShareCarry(); ok {
		t.Fatal("missing file loaded")
	}
	if err := deleteShareCarry(); err != nil {
		t.Fatal(err)
	}
}

func TestShareCarryCorruptDeleted(t *testing.T) {
	d := codesInit(t)
	p := filepath.Join(d, hostShareCarryFile)
	if err := os.WriteFile(p, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadShareCarry(); ok {
		t.Fatal("corrupt file loaded")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("corrupt file kept: %v", err)
	}
}

func TestShareCarryFresh(t *testing.T) {
	now := time.Now()
	c := shareCarry{Password: "abcdefgh", Stopped: now.Add(-5 * time.Minute)}
	if !c.fresh(now, 10*time.Minute) {
		t.Fatal("inside window not fresh")
	}
	if c.fresh(now, time.Minute) {
		t.Fatal("outside window fresh")
	}
	if !c.fresh(now, -1) {
		t.Fatal("negative window not always fresh")
	}
	if f := (shareCarry{Password: "abcdefgh", Stopped: now.Add(time.Hour)}); f.fresh(now, 10*time.Minute) {
		t.Fatal("a stop in the future fresh")
	}
	e := shareCarry{Stopped: now}
	if e.fresh(now, time.Hour) || e.fresh(now, -1) {
		t.Fatal("empty password fresh")
	}
}

func TestKeepAcrossShares(t *testing.T) {
	d := codesInit(t)
	if !keepAcrossShares() {
		t.Fatal("keep not on by default")
	}
	if err := setKeepAcrossShares(true); err != nil {
		t.Fatal(err)
	}
	if !keepAcrossShares() {
		t.Fatal("keep not on")
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(filepath.Join(d, hostKeepSharesFile))
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("flag file: %v %v", st, err)
		}
	}
	if err := saveShareCarry(shareCarry{Password: "abcdefgh", Stopped: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := setKeepAcrossShares(false); err != nil {
		t.Fatal(err)
	}
	if keepAcrossShares() {
		t.Fatal("keep still on")
	}
	if _, ok := loadShareCarry(); ok {
		t.Fatal("carry survived off")
	}
	if err := setKeepAcrossShares(false); err != nil {
		t.Fatal(err)
	}
}
