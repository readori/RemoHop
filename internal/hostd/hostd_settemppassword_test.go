package hostd_test

import (
	"testing"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/hostd"
)

func TestSetTempPassword(t *testing.T) {
	h := startHost(t, hostd.Config{})
	for _, in := range []string{"abcdefgh", auth.FormatPassword("abcdefgh")} {
		if err := h.SetTempPassword(in); err != nil {
			t.Fatalf("SetTempPassword(%q): %v", in, err)
		}
		pw, _ := h.TempPassword()
		if pw != "abcd-efgh" {
			t.Fatalf("TempPassword = %q, want abcd-efgh", pw)
		}
		if h.Password() != "abcdefgh" {
			t.Fatalf("Password = %q", h.Password())
		}
	}
}

func TestSetTempPasswordRejectsBadTempPassword(t *testing.T) {
	h := startHost(t, hostd.Config{})
	if err := h.SetTempPassword("kmnp-qrst"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", " - ", "abc"} {
		if err := h.SetTempPassword(bad); err == nil {
			t.Fatalf("SetTempPassword(%q) accepted", bad)
		}
		if pw, _ := h.TempPassword(); pw != "kmnp-qrst" {
			t.Fatalf("TempPassword after %q = %q, want old", bad, pw)
		}
	}
}
