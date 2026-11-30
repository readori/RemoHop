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
	t.Cleanup(func() { SetHostMicrophone(false); SetAudioSource(nil) })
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
