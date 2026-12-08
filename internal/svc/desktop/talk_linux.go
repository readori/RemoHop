package desktop

import "context"

// Linux plays through the sound server, else ALSA (linuxTalkOutput).
func platformTalkOutput(_ context.Context, ffmpeg string, _ TalkOptions) (talkOutput, error) {
	env := pulseEnv()
	return linuxTalkOutput(ffmpegHasOutputDevice(ffmpeg, "pulse"), pulseReachable(env), ffmpegHasOutputDevice(ffmpeg, "alsa"), env)
}
