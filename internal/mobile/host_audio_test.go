package mobile

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/svc/desktop"
	"github.com/readori/RemoHop/internal/wire"
)

type fakeAudio struct{ starts, stops atomic.Int32 }

func (f *fakeAudio) StartAudio(channels, frameMS int) error { f.starts.Add(1); return nil }
func (f *fakeAudio) StopAudio()                             { f.stops.Add(1) }

func TestHostMicrophone(t *testing.T) {
	fa := &fakeAudio{}
	SetAudioSource(fa)
	SetHostMicrophone(true)
	t.Cleanup(func() { SetHostMicrophone(true); SetAudioSource(nil) })
	state := func() bool {
		s, err := HostStateJSON()
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			Microphone bool `json:"microphone"`
		}
		if err := json.Unmarshal([]byte(s), &d); err != nil {
			t.Fatal(err)
		}
		return d.Microphone
	}
	if !state() {
		t.Fatal("microphone should be true")
	}
	client, _ := peertest.PairWith(t, phoneServices(desktop.NewScreen(desktop.ScreenConfig{})))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := client.Open(ctx, desktop.AudioServiceName, desktop.AudioOptions{})
	if err != nil {
		t.Fatal(err)
	}
	typ, _, err := wire.ReadFrame(s, nil)
	if err != nil || typ != 'H' {
		t.Fatalf("hello: %q %v", typ, err)
	}
	if fa.starts.Load() != 1 {
		t.Fatalf("starts = %d", fa.starts.Load())
	}
	if err := PushAudioPacket([]byte{1, 2, 3}, time.Now().UnixMicro()); err != nil {
		t.Fatal(err)
	}
	if typ, _, err = wire.ReadFrame(s, nil); err != nil || typ != 'A' {
		t.Fatalf("audio: %q %v", typ, err)
	}
	SetHostMicrophone(false)
	typ, body, err := wire.ReadFrame(s, nil)
	if err != nil || typ != 'E' || !strings.Contains(string(body), "the phone's owner turned the microphone off") {
		t.Fatalf("end: %q %s %v", typ, body, err)
	}
	if state() {
		t.Fatal("microphone should be false")
	}
	s2, err := client.Open(ctx, desktop.AudioServiceName, desktop.AudioOptions{})
	if err == nil {
		typ, body, err = wire.ReadFrame(s2, nil)
		if err != nil || typ != 'E' || !strings.Contains(string(body), "turned the microphone off") {
			t.Fatalf("new request: %q %s %v", typ, body, err)
		}
	} else if !strings.Contains(err.Error(), "microphone") {
		t.Fatal(err)
	}
	if PushAudioPacket([]byte{1}, 0) == nil {
		t.Fatal("push accepted while off")
	}
}

// The microphone is on by default; a phone whose app set no AudioSource
// says so to a probe instead of offering audio it cannot capture.
func TestHostMicrophoneDefaultAndProbe(t *testing.T) {
	if !microphoneOn.Load() {
		t.Fatal("the microphone should be on by default")
	}
	client, _ := peertest.PairWith(t, phoneServices(desktop.NewScreen(desktop.ScreenConfig{})))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	probe := func() (byte, string) {
		t.Helper()
		s, err := client.Open(ctx, desktop.AudioServiceName, desktop.AudioOptions{Probe: true})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		typ, body, err := wire.ReadFrame(s, nil)
		if err != nil {
			t.Fatal(err)
		}
		return typ, string(body)
	}
	SetAudioSource(nil)
	if typ, body := probe(); typ != 'E' || !strings.Contains(body, "no microphone capture") {
		t.Fatalf("probe without a source: %q %s", typ, body)
	}
	SetAudioSource(&fakeAudio{})
	t.Cleanup(func() { SetAudioSource(nil) })
	if typ, body := probe(); typ != 'H' {
		t.Fatalf("probe with a source: %q %s", typ, body)
	}
}

// A capture time that is not on this clock is replaced, so that packets are
// not all dropped as too old.
func TestPushAudioPacketCaptureClock(t *testing.T) {
	fa := &fakeAudio{}
	SetAudioSource(fa)
	t.Cleanup(func() { SetAudioSource(nil) })
	client, _ := peertest.PairWith(t, phoneServices(desktop.NewScreen(desktop.ScreenConfig{})))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := client.Open(ctx, desktop.AudioServiceName, desktop.AudioOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if typ, _, err := wire.ReadFrame(s, nil); err != nil || typ != 'H' {
		t.Fatalf("hello: %q %v", typ, err)
	}
	// Seconds since boot, as a native clock might give.
	if err := PushAudioPacket([]byte{7, 8}, 123_456_789); err != nil {
		t.Fatal(err)
	}
	if typ, _, err := wire.ReadFrame(s, nil); err != nil || typ != 'A' {
		t.Fatalf("audio: %q %v", typ, err)
	}
}
