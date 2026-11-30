package mobile

import (
	"slices"
	"testing"
)

func TestSetScreenCodecs(t *testing.T) {
	t.Cleanup(func() { SetScreenCodecs("") })
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"", []string{"h264"}},
		{"h264", []string{"h264"}},
		{"hevc,h264", []string{"hevc", "h264"}},
		{" HEVC , vp9, h264,hevc", []string{"hevc", "h264"}},
		{"vp9,av1", []string{"h264"}},
	} {
		SetScreenCodecs(c.in)
		hostMu.Lock()
		got := slices.Clone(screenCodecs)
		hostMu.Unlock()
		if !slices.Equal(got, c.want) {
			t.Errorf("SetScreenCodecs(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestHostScreenCodecAndState(t *testing.T) {
	if HostScreenCodec() != "h264" {
		t.Fatalf("default %q", HostScreenCodec())
	}
	if d := hostDocNow(t); d.Codec != "h264" {
		t.Fatalf("state codec %q", d.Codec)
	}
	t.Cleanup(func() { (screenProxy{}).SetScreenCodec("h264") })
	(screenProxy{}).SetScreenCodec("hevc")
	if HostScreenCodec() != "hevc" {
		t.Fatalf("codec %q", HostScreenCodec())
	}
	if d := hostDocNow(t); d.Codec != "hevc" {
		t.Fatalf("state codec %q", d.Codec)
	}
}

// HEVC chosen in one run of host mode does not carry over to the next,
// whose hub starts in H.264 without telling the source.
func TestHostScreenCodecResetOnStart(t *testing.T) {
	startPhoneHost(t)
	(screenProxy{}).SetScreenCodec("hevc")
	t.Cleanup(func() { (screenProxy{}).SetScreenCodec("h264") })
	StopHost()
	if err := StartHost(); err != nil {
		t.Fatal(err)
	}
	if c := HostScreenCodec(); c != "h264" {
		t.Fatalf("codec after a restart %q", c)
	}
}
