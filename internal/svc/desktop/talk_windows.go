package desktop

import (
	"context"
	"io"
)

// Windows: ffmpeg has no output device there, so it decodes to PCM on its
// standard output and this process plays that with waveOut on the default
// output (talk_waveout_windows.go). This is cross-compiled and its logic
// unit-tested on Linux (talk_wave.go); it has not yet run on a real
// Windows machine. In the unattended-access service (session 0), whether
// the sound reaches the console user's speakers is not verified either.
func platformTalkOutput(_ context.Context, _ string, o TalkOptions) (talkOutput, error) {
	sink := func(ctx context.Context, r io.Reader) error {
		size := waveSlotBytes(o.Channels)
		d, err := openWaveOut(o.Channels, waveSlots, size)
		if err != nil {
			return err
		}
		defer d.close()
		return playPCM(ctx, r, d, waveSlots, size, 2*o.Channels, wavePoll)
	}
	return windowsTalkOutput(o, "default Windows output (waveOut)", sink), nil
}
