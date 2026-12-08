package desktop

import "context"

// macOS plays through ffmpeg's AudioToolbox output (darwinTalkOutput). It
// is cross-compiled and unit-tested on Linux, not yet run on a real Mac.
func platformTalkOutput(_ context.Context, ffmpeg string, _ TalkOptions) (talkOutput, error) {
	return darwinTalkOutput(ffmpegHasOutputDevice(ffmpeg, "audiotoolbox"))
}
