package desktop

import "github.com/readori/RemoHop/internal/hostd"

// The two-step check of password logins to this computer
// (docs/design/host-totp.md), as the settings page switches it: on shows a
// QR code and turns on once the user types a code from their app; off
// deletes the secret. It applies to the app's host (and to `remohop host`
// run by the same user: same config directory).

// TOTPSetup is what the page shows to set the check up. It is the answer to
// the request that starts the setup only, never part of the state that is
// broadcast to the page.
type TOTPSetup struct {
	URI    string   `json:"uri"`
	Secret string   `json:"secret"`
	QR     []string `json:"qr"` // rows of '1' (dark) and '0'
}

// StartTOTP makes a new secret to set up, replacing one being set up.
// Nothing changes until ConfirmTOTP. It refuses while the check is on, as
// `remohop config totp on` does: a new phone means switching it off first,
// so that the phone in use is not replaced by accident.
func (a *App) StartTOTP() (*TOTPSetup, error) {
	if a.totpState() == "on" {
		return nil, Errorf("totp_already_on", "the two-step check is already on; turn it off first to set up a new phone")
	}
	s, err := hostd.NewTOTPSetup(a.dir)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.totpSetup = s
	a.mu.Unlock()
	return &TOTPSetup{URI: s.URI, Secret: s.Secret, QR: s.QR}, nil
}

// ConfirmTOTP checks the code typed from the app and, if it is right,
// switches the check on with the secret being set up.
func (a *App) ConfirmTOTP(code string) error {
	a.mu.Lock()
	s := a.totpSetup
	a.mu.Unlock()
	if s == nil {
		return Errorf("totp_no_setup", "start the setup again")
	}
	ok, err := s.Confirm(a.dir, code)
	if err != nil {
		return err
	}
	if !ok {
		return Errorf("totp_bad_code", "that code is not right; check the phone's clock and type the code the app shows now")
	}
	a.mu.Lock()
	if a.totpSetup == s {
		a.totpSetup = nil
	}
	a.mu.Unlock()
	a.log.Info("two-step check for password logins switched on")
	a.wake()
	return nil
}

// CancelTOTP forgets a secret being set up.
func (a *App) CancelTOTP() {
	a.mu.Lock()
	a.totpSetup = nil
	a.mu.Unlock()
}

// DisableTOTP switches the check off and deletes the secret.
func (a *App) DisableTOTP() error {
	a.CancelTOTP()
	if err := hostd.DisableTOTP(a.dir); err != nil {
		return err
	}
	a.log.Info("two-step check for password logins switched off")
	a.wake()
	return nil
}

// totpState is the check's state for the page: "on", "off", or "broken"
// (on, but its file cannot be read: password logins are refused).
func (a *App) totpState() string {
	on, _, err := hostd.TOTPStatus(a.dir)
	switch {
	case err != nil:
		return "broken"
	case on:
		return "on"
	}
	return "off"
}
