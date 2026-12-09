package webview

import "testing"

func TestMicAllowed(t *testing.T) {
	for _, c := range []struct {
		tp, th, fp, fh string
		kind           int
		want           bool
	}{
		{"http", "127.0.0.1", "http", "127.0.0.1", captureMicrophone, true},
		{"http", "localhost", "http", "[::1]", captureMicrophone, true},
		{"HTTP", "127.0.0.1", "http", "::1", captureMicrophone, true},
		{"http", "127.0.0.1", "http", "127.0.0.1", captureCamera, false},
		{"http", "127.0.0.1", "http", "127.0.0.1", captureCameraAndMic, false},
		{"https", "example.com", "http", "127.0.0.1", captureMicrophone, false},
		{"http", "127.0.0.1", "https", "example.com", captureMicrophone, false},
		{"http", "127.0.0.2", "http", "127.0.0.1", captureMicrophone, false},
		{"https", "127.0.0.1", "http", "127.0.0.1", captureMicrophone, false},
		{"file", "", "file", "", captureMicrophone, false},
	} {
		if got := micAllowed(c.tp, c.th, c.fp, c.fh, c.kind); got != c.want {
			t.Errorf("micAllowed(%q, %q, %q, %q, %d) = %v", c.tp, c.th, c.fp, c.fh, c.kind, got)
		}
	}
}
