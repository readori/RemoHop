package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
)

// One connection has at most so many remote desktop streams and sound
// streams open: each runs a capture, and the desktop's an encoder too.
func TestStreamsAtATime(t *testing.T) {
	hold := func(ctx context.Context, _ *peer.Conn, _ peer.Stream, _ json.RawMessage) error {
		<-ctx.Done()
		return nil
	}
	// The host's services as a host serves them, with handlers that only wait.
	client, _ := peertest.PairWith(t, peer.HostServices.Wrapped(func(string, peer.Handler) peer.Handler { return hold }))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for name, n := range map[string]int{ServiceName: maxDesktopStreams, AudioServiceName: maxAudioStreams} {
		for i := 0; i < n; i++ {
			if _, err := client.Open(ctx, name, nil); err != nil {
				t.Fatalf("%s: stream %d: %v", name, i+1, err)
			}
		}
		_, err := client.Open(ctx, name, nil)
		var re *peer.RemoteError
		if !errors.As(err, &re) || !strings.Contains(re.Message, "streams of the "+name+" service") {
			t.Fatalf("%s: one stream more than the host takes at a time: %v", name, err)
		}
	}
}
