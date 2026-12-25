package desktop

import "github.com/readori/RemoHop/internal/peer"

// What one connection may have open at a time. Each remote desktop stream
// runs a capture and an encoder of its own, and each sound stream a
// capture: without a bound, a client that may only watch could start
// hundreds of them (a connection takes a thousand streams) and take the
// host's processor and memory. A viewer uses one of each per window; the
// probe before a session is a stream of the desktop service too.
const (
	maxDesktopStreams = 8
	maxAudioStreams   = 8
)

func init() {
	peer.Limit(ServiceName, maxDesktopStreams)
	peer.Limit(AudioServiceName, maxAudioStreams)
}
