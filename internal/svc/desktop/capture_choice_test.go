package desktop

import (
	"context"
	"testing"
	"time"
)

func TestOptionsCapture(t *testing.T) {
	for in, want := range map[string]string{"": "", CaptureAuto: "", CaptureCompatible: CaptureCompatible} {
		o := Options{Capture: in}
		if err := o.normalize(); err != nil || o.Capture != want {
			t.Errorf("%q: %q, %v", in, o.Capture, err)
		}
	}
	o := Options{Capture: "gdi"}
	if err := o.normalize(); err == nil {
		t.Error("unknown capture accepted")
	}
	for in, want := range map[string]string{"": "", CaptureAuto: CaptureAuto, CaptureCompatible: CaptureCompatible, "magic": ""} {
		h := Hello{Width: 10, Height: 10, Codec: "av01.0.04M.08", CaptureMode: in}
		if err := validateHello(&h); err != nil || h.CaptureMode != want {
			t.Errorf("hello capture_mode %q: %q, %v", in, h.CaptureMode, err)
		}
	}
}

// TestConfigCapture: a config control with Capture captures the screen the
// other way and restarts the encoder, on a host that offers the choice;
// elsewhere it changes nothing but the option.
func TestConfigCapture(t *testing.T) {
	type call struct {
		capture string
		choice  bool
	}
	var calls []call
	defer func(old func(int, int, string, bool) (captureSpec, error)) { discoverCaptureFor = old }(discoverCaptureFor)
	discoverCaptureFor = func(display, fps int, capture string, choice bool) (captureSpec, error) {
		calls = append(calls, call{capture, choice})
		backend := "ddagrab (console session)"
		if choice && capture == CaptureCompatible {
			backend = "console-session helper (GDI)"
		}
		return captureSpec{width: 1920, height: 1080, backend: backend}, nil
	}
	session := func(choice bool) *hostSession {
		h := &hostSession{ctx: context.Background(), enc: lookupEncoder("libx264"), fps: 30, gen: 1, helloGen: 1, capChoice: choice}
		h.opts = Options{FPS: 30, Scale: 1}
		h.spec = captureSpec{width: 1920, height: 1080, backend: "ddagrab (console session)"}
		return h
	}

	h := session(true)
	if m := h.captureMode(); m != CaptureAuto {
		t.Fatalf("capture mode %q, want auto", m)
	}
	h.onControl(Control{Type: ctlConfig, Capture: CaptureCompatible})
	if len(calls) != 1 || calls[0] != (call{CaptureCompatible, true}) {
		t.Fatalf("discovered %+v", calls)
	}
	if h.opts.Capture != CaptureCompatible || h.captureMode() != CaptureCompatible || h.spec.backend != "console-session helper (GDI)" {
		t.Fatalf("capture %q, mode %q, backend %q", h.opts.Capture, h.captureMode(), h.spec.backend)
	}
	if h.restartAt.IsZero() {
		t.Fatal("no restart for the new capture")
	}
	h.restartAt = time.Time{}
	h.onControl(Control{Type: ctlConfig, Capture: CaptureAuto})
	if len(calls) != 2 || calls[1] != (call{"", true}) || h.opts.Capture != "" || h.captureMode() != CaptureAuto {
		t.Fatalf("back to auto: %+v, capture %q, mode %q", calls, h.opts.Capture, h.captureMode())
	}
	calls = nil
	h.onControl(Control{Type: ctlConfig, Capture: "gdi"})
	if len(calls) != 0 || h.opts.Capture != "" {
		t.Fatalf("unknown capture: %+v, capture %q", calls, h.opts.Capture)
	}

	h = session(false)
	h.onControl(Control{Type: ctlConfig, Capture: CaptureCompatible})
	if len(calls) != 0 || h.captureMode() != "" {
		t.Fatalf("host without a choice: %+v, mode %q", calls, h.captureMode())
	}
}
