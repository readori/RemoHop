package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

// A region is grown about its centre to the stream's aspect ratio and to
// at least the stream's size, kept inside the screen, in even numbers; the
// whole screen is the answer to w 0, nonsense, a stream that is not scaled
// down and a region as large as the screen; a fitted region fits to itself.
func TestFitRegion(t *testing.T) {
	const sw, sh, ow, oh = 3840, 2160, 1920, 1080
	nan := math.NaN()
	for _, c := range []struct {
		name       string
		x, y, w, h float64
		sw, sh     int
		want       Region
	}{
		{"whole", 0, 0, 0, 0, sw, sh, Region{}},
		{"negative", 10, 10, -5, 100, sw, sh, Region{}},
		{"nan", nan, 0, 100, 100, sw, sh, Region{}},
		{"inf", 0, 0, math.Inf(1), 100, sw, sh, Region{}},
		{"huge", -1e300, 1e300, 1e300, 1e300, sw, sh, Region{}},
		{"not scaled", 0, 0, 100, 100, ow, oh, Region{}},
		{"as large as the screen", 0, 0, sw, sh, sw, sh, Region{}},
		// A 4x view grown by a quarter on each side: still smaller than
		// the stream, so the stream's size about its centre.
		{"small", 1200, 675, 1440, 810, sw, sh, Region{X: 960, Y: 540, W: 1920, H: 1080}},
		{"wide", 100, 1000, 2880, 400, sw, sh, Region{X: 100, Y: 390, W: 2880, H: 1620}},
		{"tall", 1000, 100, 400, 1800, sw, sh, Region{X: 0, Y: 100, W: 3200, H: 1800}},
		{"odd numbers", 101, 99, 2001, 1125, sw, sh, Region{X: 100, Y: 98, W: 2002, H: 1126}},
		{"past the right edge", 3500, 2000, 1920, 1080, sw, sh, Region{X: 1920, Y: 1080, W: 1920, H: 1080}},
		{"past the left edge", -500, -500, 1920, 1080, sw, sh, Region{X: 0, Y: 0, W: 1920, H: 1080}},
	} {
		got := fitRegion(c.x, c.y, c.w, c.h, c.sw, c.sh, ow, oh)
		if got != c.want {
			t.Errorf("%s: fitRegion(%v, %v, %v, %v) = %+v, want %+v", c.name, c.x, c.y, c.w, c.h, got, c.want)
			continue
		}
		if got.whole() {
			continue
		}
		if got.X%2 != 0 || got.Y%2 != 0 || got.W%2 != 0 || got.H%2 != 0 || got.X < 0 || got.Y < 0 || got.X+got.W > c.sw || got.Y+got.H > c.sh {
			t.Errorf("%s: %+v is not even or not inside the screen", c.name, got)
		}
		if a := float64(got.W) / float64(got.H); math.Abs(a-float64(ow)/oh) > 0.002 {
			t.Errorf("%s: %+v has aspect ratio %v, the stream's is %v", c.name, got, a, float64(ow)/oh)
		}
		if again := fitRegion(float64(got.X), float64(got.Y), float64(got.W), float64(got.H), c.sw, c.sh, ow, oh); again != got {
			t.Errorf("%s: %+v fits to %+v", c.name, got, again)
		}
	}
	// Every size fits to itself and keeps the aspect ratio.
	for w := 1920.0; w < 3840; w += 7 {
		got := fitRegion(0, 0, w, w*9/16, sw, sh, ow, oh)
		if got.whole() {
			continue
		}
		if again := fitRegion(float64(got.X), float64(got.Y), float64(got.W), float64(got.H), sw, sh, ow, oh); again != got {
			t.Fatalf("width %v: %+v fits to %+v", w, got, again)
		}
		if math.Abs(float64(got.H)-float64(got.W)*9/16) > 1.01 {
			t.Fatalf("width %v: %+v is stretched", w, got)
		}
	}
}

// Negotiation: Hello.ROI and Hello.Region are new fields an older viewer
// ignores; a viewer sends roi only to a host that sets ROI (an older host
// never does); a host checks a region against its screen.
func TestROINegotiation(t *testing.T) {
	old := &Session{}
	if err := old.SetRegion(0, 0, 100, 100); !errors.Is(err, ErrNoROI) {
		t.Errorf("SetRegion to a host without regions: %v, want ErrNoROI", err)
	}
	// What an older viewer reads of a new Hello: the fields it knows.
	var older struct {
		Width, Height int
		Codec         string
	}
	b, _ := json.Marshal(Hello{Width: 1920, Height: 1080, Codec: "avc1.640028", ROI: true, Region: &Region{X: 2, Y: 4, W: 1920, H: 1080}})
	if err := json.Unmarshal(b, &older); err != nil || older.Width != 1920 {
		t.Errorf("an older viewer reads %+v, %v", older, err)
	}
	if s := string(b); !strings.Contains(s, `"roi":true`) || !strings.Contains(s, `"region":{"x":2,"y":4,"w":1920,"h":1080}`) {
		t.Errorf("hello %s", s)
	}
	b, _ = json.Marshal(Hello{Width: 1920, Height: 1080})
	if s := string(b); strings.Contains(s, "roi") || strings.Contains(s, "region") {
		t.Errorf("a hello without regions says %s", s)
	}
	base := Hello{Width: 1920, Height: 1080, Codec: "av01.0.08M.08", ScreenWidth: 3840, ScreenHeight: 2160}
	for _, c := range []struct {
		r  *Region
		ok bool
	}{
		{nil, true},
		{&Region{X: 1920, Y: 1080, W: 1920, H: 1080}, true},
		{&Region{X: 1922, Y: 1080, W: 1920, H: 1080}, false},
		{&Region{X: -2, Y: 0, W: 1920, H: 1080}, false},
		{&Region{W: 0, H: 1080}, false},
	} {
		h := base
		h.Region = c.r
		if err := validateHello(&h); (err == nil) != c.ok {
			t.Errorf("region %+v: %v", c.r, err)
		}
	}
	// A host that cannot offer regions (no screen size) ignores the
	// control.
	h := &hostSession{enc: lookupEncoder("libx264"), opts: Options{Scale: 0.5}, fps: 30}
	h.onROI(time.Now(), Control{Type: ctlROI, X: 0, Y: 0, W: 100, H: 100})
	if !h.roiWant.whole() || !h.restartAt.IsZero() {
		t.Errorf("a host without the screen's size took a region: %+v", h.roiWant)
	}
}

// The host applies at most two changes a second: a request within roiGap
// of the last change waits, and a newer one replaces it; with no encoder
// that takes commands, a change is a restart.
func TestROIRateLimit(t *testing.T) {
	h := &hostSession{ctx: context.Background(), enc: lookupEncoder("libx264"), opts: Options{MaxHeight: 1080, Scale: 1}, fps: 30, gen: 1, helloGen: 1}
	h.spec = captureSpec{width: 3840, height: 2160}
	now := time.Now()
	ask := func(at time.Time, x float64) {
		h.onROI(at, Control{Type: ctlROI, X: x, Y: 500, W: 1920, H: 1080})
	}
	ask(now, 100)
	if want := (Region{X: 100, Y: 500, W: 1920, H: 1080}); h.roiTarget != want || h.restartAt.IsZero() || !h.roiAt.IsZero() {
		t.Fatalf("first request: target %+v, restart %v, waiting %v", h.roiTarget, h.restartAt, h.roiAt)
	}
	if d := h.restartAt.Sub(now); d > roiGap {
		t.Errorf("the restart for a region waits %v", d)
	}
	ask(now.Add(100*time.Millisecond), 200)
	ask(now.Add(200*time.Millisecond), 300)
	if h.roiTarget.X != 100 || h.roiAt != now.Add(roiGap) || h.roiWant.X != 300 {
		t.Fatalf("within roiGap: target %+v, want %+v, due %v", h.roiTarget, h.roiWant, h.roiAt.Sub(now))
	}
	h.applyROI(h.roiAt)
	if h.roiTarget.X != 300 || !h.roiAt.IsZero() {
		t.Fatalf("when due: target %+v, due %v", h.roiTarget, h.roiAt)
	}
	// The same region again changes nothing.
	ask(now.Add(2*time.Second), 300)
	if !h.roiAt.IsZero() || h.roiLast != now.Add(roiGap) {
		t.Errorf("the same region again: due %v, last %v", h.roiAt, h.roiLast)
	}
	// The whole screen.
	h.onROI(now.Add(3*time.Second), Control{Type: ctlROI})
	if !h.roiTarget.whole() {
		t.Errorf("w 0: target %+v", h.roiTarget)
	}
}

// The encoder's chain with a region: on the CPU, the crop before a scale to
// the stream's size in numbers; Quick Sync's GPU chain crops in vpp_qsv;
// NVENC's, which can neither scale nor crop, gives way to the CPU chain.
func TestROIArgs(t *testing.T) {
	gpu := func(e *encoder, w, h int, crop Region) (string, bool) {
		chain, ok := map[string]string{"h264_nvenc": "", "h264_qsv": "hwmap=derive_device=qsv,format=qsv,vpp_qsv=format=nv12"}[e.name]
		if !ok {
			return "", false
		}
		return scaleGPUChain(chain, w, h, crop)
	}
	r := Region{X: 960, Y: 540, W: 1920, H: 1080}
	for _, c := range []struct {
		enc  string
		spec captureSpec
		want []string
	}{
		{"libx264", captureSpec{}, []string{roiFilterName + "=w=1920:h=1080:x=960:y=540:exact=1,null,scale=w=1920:h=1080:flags=bilinear", "format=yuv420p"}},
		{"h264_qsv", captureSpec{filter: "hwdownload,format=bgra", gpu: gpu}, []string{"vpp_qsv=w=1920:h=1080:cx=960:cy=540:cw=1920:ch=1080:format=nv12"}},
		{"h264_nvenc", captureSpec{filter: "hwdownload,format=bgra", gpu: gpu}, []string{"hwdownload,format=bgra", roiFilterName + "=w=1920:h=1080:x=960:y=540", "scale=w=1920:h=1080"}},
	} {
		h := &hostSession{enc: lookupEncoder(c.enc), opts: Options{MaxHeight: 1080, Scale: 1}, fps: 30, bitrate: 20_000_000}
		h.spec = captureSpec{width: 3840, height: 2160}
		c.spec.width, c.spec.height = 3840, 2160
		h.roiTarget = r
		args := strings.Join(h.argsFor(c.spec), " ")
		at := 0
		for _, w := range c.want {
			i := strings.Index(args[at:], w)
			if i < 0 {
				t.Errorf("%s: args %q lack %q (in order)", c.enc, args, w)
				break
			}
			at += i + len(w)
		}
		if h.roiArgs != r {
			t.Errorf("%s: encoder's region %+v", c.enc, h.roiArgs)
		}
		// Without a region: the chain as it was.
		h.roiTarget = Region{}
		if args := strings.Join(h.argsFor(c.spec), " "); strings.Contains(args, roiFilterName) || strings.Contains(args, "cx=") {
			t.Errorf("%s without a region: %q", c.enc, args)
		}
		// Switched off on the host: no region either.
		h.roiTarget, h.roiOff = r, true
		if args := strings.Join(h.argsFor(c.spec), " "); strings.Contains(args, roiFilterName) || strings.Contains(args, "cx=") {
			t.Errorf("%s with regions off: %q", c.enc, args)
		}
	}
	t.Setenv(roiEnv, "0")
	if !roiDisabled() {
		t.Error(roiEnv + "=0 does not turn regions off")
	}
}

// An encoder with a region that delivers nothing sends the session back to
// the whole screen for good, first of all the things to try; Hello.ROI
// then says no.
func TestROIFallback(t *testing.T) {
	h := &hostSession{ctx: context.Background(), enc: lookupEncoder("libx264"), opts: Options{MaxHeight: 1080, Scale: 1}, fps: 30, gen: 1, helloGen: 1}
	h.spec = captureSpec{width: 3840, height: 2160}
	h.roiWant = Region{X: 2, Y: 2, W: 1920, H: 1080}
	h.roiTarget = h.roiWant
	cfg := encConfig{enc: h.enc, fps: 30, kf: true, roi: true}
	if !h.recoverNothing(time.Now(), encExit{gen: 1, err: errors.New("crop failed"), cfg: cfg, kf: true}) {
		t.Fatal("nothing to try after an encoder with a region failed")
	}
	if !h.roiOff || !h.roiTarget.whole() || h.roiOffered() || h.kfOff || h.restartAt.IsZero() {
		t.Errorf("after the failure: regions off %v, target %+v, kf off %v, restart %v", h.roiOff, h.roiTarget, h.kfOff, h.restartAt)
	}
	if !strings.Contains(strings.Join(h.tried, ";"), "whole screen") {
		t.Errorf("tried %q", h.tried)
	}
	// A replacement with a region that fails while the old encoder runs:
	// the same, without stopping the old one first.
	h = &hostSession{ctx: context.Background(), enc: lookupEncoder("libx264"), fps: 30, gen: 1}
	h.spec = captureSpec{width: 3840, height: 2160}
	h.proc = &encProc{gen: 1}
	h.next = &encProc{gen: 2}
	if err := h.onNextExit(encExit{gen: 2, err: errors.New("vpp_qsv: invalid crop"), cfg: cfg}); err != nil {
		t.Fatal(err)
	}
	if !h.roiOff || h.noOverlap || h.restartAt.IsZero() {
		t.Errorf("after a replacement with a region failed: regions off %v, no overlap %v, restart %v", h.roiOff, h.noOverlap, h.restartAt)
	}
}
