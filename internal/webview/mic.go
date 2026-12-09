package webview

import "strings"

// The kinds of capture a page can ask for (WKMediaCaptureType on macOS).
const (
	captureCamera       = 0
	captureMicrophone   = 1
	captureCameraAndMic = 2
)

// micAllowed says whether a page in an app window may have what it asked
// for: the microphone alone (Talk), never the camera, and only for pages
// the app serves itself over loopback HTTP: its own window page and the
// console in that page's frame. A page elsewhere, say one a link opened in
// the window, is refused. The system still asks the user the first time.
func micAllowed(topProto, topHost, frameProto, frameHost string, kind int) bool {
	return kind == captureMicrophone && loopbackHTTP(topProto, topHost) && loopbackHTTP(frameProto, frameHost)
}

func loopbackHTTP(proto, host string) bool {
	if !strings.EqualFold(proto, "http") {
		return false
	}
	switch strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}
