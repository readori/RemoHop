package desktop

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/localui"
)

// The settings page's two-step check: on only after a right code, never in
// the broadcast state, off again at once.
func TestTOTPSettings(t *testing.T) {
	a, _ := startApp(t, "")
	if a.State().Incoming.TOTP != "off" {
		t.Fatalf("on by default: %q", a.State().Incoming.TOTP)
	}
	if e, ok := errors.AsType[*localui.Error](a.ConfirmTOTP("123456")); !ok || e.Code != "totp_no_setup" {
		t.Fatalf("confirm without a setup: %v", e)
	}
	s, err := a.StartTOTP()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.URI, "otpauth://totp/RemoHop:") || len(s.QR) < 21 || len(s.QR[0]) != len(s.QR) {
		t.Fatalf("setup %+v", s)
	}
	secret, err := auth.DecodeTOTPSecret(s.Secret)
	if err != nil {
		t.Fatal(err)
	}
	right := auth.TOTPCode(secret, time.Now())
	wrong := "000000"
	if wrong == right {
		wrong = "111111"
	}
	if e, ok := errors.AsType[*localui.Error](a.ConfirmTOTP(wrong)); !ok || e.Code != "totp_bad_code" {
		t.Fatalf("wrong code: %v", e)
	}
	if a.State().Incoming.TOTP != "off" {
		t.Fatal("on after a wrong code")
	}
	if err := a.ConfirmTOTP(right); err != nil {
		t.Fatal(err)
	}
	st := a.State()
	if st.Incoming.TOTP != "on" {
		t.Fatalf("after setup: %q", st.Incoming.TOTP)
	}
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), strings.ReplaceAll(s.Secret, " ", "")) || strings.Contains(string(b), "otpauth") {
		t.Fatal("the secret is in the page state")
	}
	// The setup is spent.
	if e, ok := errors.AsType[*localui.Error](a.ConfirmTOTP(right)); !ok || e.Code != "totp_no_setup" {
		t.Fatalf("second confirm: %v", e)
	}
	// While it is on, a new setup is refused rather than replacing it.
	if _, err := a.StartTOTP(); err == nil {
		t.Fatal("a new setup started while the check is on")
	} else if e, ok := errors.AsType[*localui.Error](err); !ok || e.Code != "totp_already_on" {
		t.Fatalf("setup while on: %v", err)
	}
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the host", func() bool { h, err := a.running(); return err == nil && h.Status().TOTP })
	if err := a.DisableTOTP(); err != nil {
		t.Fatal(err)
	}
	h, _ := a.running()
	if a.State().Incoming.TOTP != "off" || h.Status().TOTP {
		t.Fatal("still on after off")
	}
}
