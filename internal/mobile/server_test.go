package mobile

import (
	"crypto/ed25519"
	"encoding/json"
	"testing"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/signal"
)

func TestServerChoice(t *testing.T) {
	codesInit(t)
	choice := func() (mode, addr string) {
		t.Helper()
		js, err := ServerChoiceJSON()
		if err != nil {
			t.Fatal(err)
		}
		var c struct{ Mode, Addr, Official string }
		if err := json.Unmarshal([]byte(js), &c); err != nil || c.Official != signal.OfficialAddr {
			t.Fatalf("ServerChoiceJSON: %s %v", js, err)
		}
		return c.Mode, c.Addr
	}
	set := func(mode, addr, wantCode string) {
		t.Helper()
		js, err := SetServerJSON(mode, addr)
		if err != nil {
			t.Fatal(err)
		}
		ok, code, _ := outcome(t, js)
		if wantCode == "" && !ok || wantCode != "" && (ok || code != wantCode) {
			t.Fatalf("SetServerJSON(%q, %q) = %s, want code %q", mode, addr, js, wantCode)
		}
	}
	get := func(k string) string { v, _ := config.Get(k); return v }

	// Nothing chosen yet: the app asks.
	if m, _ := choice(); m != ServerUnset {
		t.Fatalf("a new install: %s", m)
	}
	if OfficialServer() != signal.OfficialAddr {
		t.Fatal("OfficialServer")
	}

	set(ServerOfficial, "ignored.example.net", "")
	if m, a := choice(); m != ServerOfficial || a != signal.OfficialAddr || get(signal.SettingAddr) != signal.OfficialAddr {
		t.Fatalf("official: %s %s", m, a)
	}
	// Its key, pinned, survives choosing it again (even written with its port).
	key := auth.EncodeKey(make(ed25519.PublicKey, ed25519.PublicKeySize))
	if err := config.Set(signal.SettingPin, key); err != nil {
		t.Fatal(err)
	}
	set(ServerOfficial, "", "")
	if get(signal.SettingPin) != key {
		t.Fatal("choosing the official server again dropped its key")
	}

	// The user's own server: its address is checked; the old key goes.
	set(ServerCustom, "", "no_address")
	set(ServerCustom, "a b", "bad_address")
	set(ServerCustom, "rv.example.com:99999", "bad_address")
	if m, _ := choice(); m != ServerOfficial {
		t.Fatalf("a refused choice changed it: %s", m)
	}
	set(ServerCustom, " rv.example.com:21200 ", "")
	if m, a := choice(); m != ServerCustom || a != "rv.example.com:21200" || get(signal.SettingPin) != "" {
		t.Fatalf("custom: %s %s, key %q", m, a, get(signal.SettingPin))
	}
	// The official server typed by hand, with its port, is the official one.
	if err := SetSetting(signal.SettingAddr, signal.OfficialAddr+":21116"); err != nil {
		t.Fatal(err)
	}
	if m, _ := choice(); m != ServerOfficial {
		t.Fatalf("the official server with its port: %s", m)
	}

	// None: no address, no key, and remembered as chosen.
	if err := config.Set(signal.SettingPin, key); err != nil {
		t.Fatal(err)
	}
	set(ServerNone, "rv.example.com", "")
	if m, a := choice(); m != ServerNone || a != "" || get(signal.SettingAddr) != "" || get(signal.SettingPin) != "" || get(signal.SettingNone) != "on" {
		t.Fatalf("none: %s %q", m, a)
	}
	set("sometimes", "", "bad_mode")
	set(ServerCustom, "rv.example.com", "")
	if m, _ := choice(); m != ServerCustom || get(signal.SettingNone) != "" {
		t.Fatalf("custom after none: %s, none %q", m, get(signal.SettingNone))
	}
	// Clearing the address by hand, as older app versions do, without
	// choosing none: unset again.
	if err := SetSetting(signal.SettingAddr, ""); err != nil {
		t.Fatal(err)
	}
	if m, _ := choice(); m != ServerUnset {
		t.Fatalf("an address cleared by hand: %s", m)
	}
}
