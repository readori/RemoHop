package desktop

import (
	"context"
	"os"
)

// Windows records what the default output plays with WASAPI loopback,
// itself (audio_wasapi_windows.go), and pipes the sound into ffmpeg; this
// needs nothing installed and no "Stereo Mix" device. Only when that fails
// are DirectShow loopback devices tried, as before: "virtual-audio-capturer"
// from the screen-capture-recorder project, or the sound card's "Stereo
// Mix" when its driver offers one and the user enabled it. Each candidate
// is test-run before use, so a failure falls through to the next one.
//
// The capture runs in the process that serves the session. For the Windows
// service with unattended access that is session 0. The default output is
// a machine-wide device, so loopback there should record what the console
// session plays; this is not verified on a real machine yet
// (TestWinAudioListen, run as LocalSystem, checks it).
func platformAudioSources(ctx context.Context, ffmpeg string) ([]audioSource, string) {
	if want := os.Getenv(audioSourceEnv); want != "" {
		return []audioSource{{desc: "DirectShow device " + want, args: []string{"-f", "dshow", "-i", "audio=" + want}}}, ""
	}
	desc := "WASAPI loopback of the default output"
	if n := wasapiDefaultName(); n != "" {
		desc += " (" + n + ")"
	}
	srcs := []audioSource{{desc: desc, args: loopbackInputArgs(), feed: wasapiFeed}}
	if ffmpegHasInputDevice(ffmpeg, "dshow") {
		names := parseDshowAudio(ffmpegOutput(ffmpeg, "-hide_banner", "-list_devices", "true", "-f", "dshow", "-i", "dummy"))
		for _, n := range names {
			if isLoopbackName(n) {
				srcs = append(srcs, audioSource{desc: "DirectShow loopback device " + n, args: []string{"-f", "dshow", "-i", "audio=" + n}})
			}
		}
	}
	return srcs, ""
}

func audioHelp() string {
	return "Windows audio forwarding records the default output with WASAPI loopback: it needs the Windows Audio service running " +
		"and an enabled output device (speakers or headphones; Sound settings > Output). When that fails, a DirectShow loopback " +
		"device is used if there is one (\"Stereo Mix\", or the free virtual-audio-capturer driver). " +
		"Set " + audioSourceEnv + " to a DirectShow audio device name to record that device instead"
}
