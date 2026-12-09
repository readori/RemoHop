package mobile

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/signal"
)

// The rendezvous server choice the apps offer, as the desktop app does:
// the official server, the user's own, or none (connect by address only).
const (
	ServerOfficial = "official"
	ServerCustom   = "custom"
	ServerNone     = "none"
	// ServerUnset: nothing was chosen yet (no server set, and "none" not
	// chosen either). The app asks.
	ServerUnset = "unset"
)

// OfficialServer is the official rendezvous server's address, the one the
// desktop app and Quick Support offer.
func OfficialServer() string { return signal.OfficialAddr }

// serverChoice reads the choice from the settings.
func serverChoice() (mode, addr string) {
	v, _ := config.Get(signal.SettingAddr)
	v = strings.TrimSpace(v)
	if v == "" {
		if none, _ := config.Get(signal.SettingNone); none == "on" {
			return ServerNone, ""
		}
		return ServerUnset, ""
	}
	if isOfficial(v) {
		return ServerOfficial, v
	}
	return ServerCustom, v
}

func isOfficial(v string) bool {
	host, port, err := signal.SplitAddr(v)
	return err == nil && strings.EqualFold(host, signal.OfficialAddr) && port == strconv.Itoa(signal.DefaultPort)
}

// ServerChoiceJSON reports the choice as {"mode","addr","official"}: mode
// is official, custom, none or unset; addr the server's address (empty for
// none and unset); official the official server's address.
func ServerChoiceJSON() (string, error) {
	if _, err := configDir(); err != nil {
		return "", err
	}
	mode, addr := serverChoice()
	b, err := json.Marshal(map[string]string{"mode": mode, "addr": addr, "official": signal.OfficialAddr})
	return string(b), err
}

// SetServerJSON makes the choice: "official", "custom" with addr (HOST or
// HOST:PORT), or "none". The outcome is {"ok":true,"mode","addr"} or
// {"ok":false,"code","error"}, where code is
//
//	no_address   custom without an address
//	bad_address  addr is not HOST or HOST:PORT
//	bad_mode     mode is none of the three
//	error        anything else (the text says what)
//
// Choosing a different server drops the key pinned for the previous one;
// choosing the same one again keeps it. The returned error is reserved for
// calling it before Init.
func SetServerJSON(mode, addr string) (string, error) {
	if _, err := configDir(); err != nil {
		return "", err
	}
	fail := func(code, msg string) (string, error) {
		b, err := json.Marshal(map[string]any{"ok": false, "code": code, "error": cli.Sanitize(msg)})
		return string(b), err
	}
	addr = strings.TrimSpace(addr)
	switch mode {
	case ServerOfficial:
		addr = signal.OfficialAddr
		// The official server written another way (with its port) is the
		// same server: keep it, and its pinned key.
		if cur, _ := config.Get(signal.SettingAddr); isOfficial(strings.TrimSpace(cur)) {
			addr = strings.TrimSpace(cur)
		}
	case ServerCustom:
		if addr == "" {
			return fail("no_address", "enter the server's address")
		}
		if err := checkRendezvous(addr); err != nil {
			return fail("bad_address", err.Error())
		}
	case ServerNone:
		addr = ""
	default:
		return fail("bad_mode", "the server choice is official, custom or none")
	}
	if err := SetSetting(signal.SettingAddr, addr); err != nil {
		return fail("error", err.Error())
	}
	if addr == "" {
		// No server: its key goes too.
		if err := config.Set(signal.SettingPin, ""); err != nil {
			return fail("error", err.Error())
		}
	}
	none := ""
	if mode == ServerNone {
		none = "on"
	}
	if err := config.Set(signal.SettingNone, none); err != nil {
		return fail("error", err.Error())
	}
	m, a := serverChoice()
	b, err := json.Marshal(map[string]any{"ok": true, "mode": m, "addr": a})
	return string(b), err
}
