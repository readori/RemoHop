package desktop

import (
	"strings"
	"testing"

	"github.com/readori/RemoHop/internal/hostd"
)

// The host recording a remote desktop session: its notice reaches the
// shell when the recording starts (not when it ends), and the tray's
// words say whose session is recorded, in both languages.
func TestRecordingNotice(t *testing.T) {
	a, _ := startApp(t, "")
	var told, talked []string
	a.SetHooks(Hooks{
		Recording: func(name string) { told = append(told, name) },
		Talk:      func(name string) { talked = append(talked, name) },
	})
	a.onNotice(hostd.Notice{Kind: hostd.NoticeRecording, On: true, Session: 1, Who: "helper"})
	a.onNotice(hostd.Notice{Kind: hostd.NoticeRecording, On: false, Session: 1, Who: "helper"})
	if len(told) != 1 || told[0] != "helper" || len(talked) != 0 {
		t.Fatalf("the shell was told %q (talk: %q)", told, talked)
	}
	if n := recordingNote(a, "helper"); !strings.Contains(n, "helper") || !strings.Contains(n, "recorded") {
		t.Fatalf("notice %q", n)
	}
	if n := recordingNote(a, ""); !strings.Contains(n, "recorded") {
		t.Fatalf("notice without a name %q", n)
	}
	for _, lang := range []string{"en", "zh"} {
		if shellText[lang]["rec"] == "" || shellText[lang]["recanon"] == "" {
			t.Fatalf("no %s text for the recording notice", lang)
		}
	}
}
