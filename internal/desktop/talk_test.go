package desktop

import (
	"strings"
	"testing"

	"github.com/readori/RemoHop/internal/hostd"
)

// A viewer talking through the speakers: the host's notice reaches the
// shell when it starts (not when it ends, nor for other notices), and the
// tray's words name who talks, in both languages.
func TestTalkNotice(t *testing.T) {
	a, _ := startApp(t, "")
	var told []string
	a.SetHooks(Hooks{Talk: func(name string) { told = append(told, name) }})
	a.onNotice(hostd.Notice{Kind: hostd.NoticeTalk, On: true, Session: 1, Who: "helper"})
	a.onNotice(hostd.Notice{Kind: hostd.NoticeTalk, On: false, Session: 1, Who: "helper"})
	a.onNotice(hostd.Notice{Kind: "something else", On: true, Session: 1, Who: "helper"})
	if len(told) != 1 || told[0] != "helper" {
		t.Fatalf("the shell was told %q", told)
	}
	if n := talkNote(a, "helper"); !strings.Contains(n, "helper") || !strings.Contains(n, "speakers") {
		t.Fatalf("notice %q", n)
	}
	if n := talkNote(a, ""); !strings.Contains(n, "A viewer") {
		t.Fatalf("notice without a name %q", n)
	}
	for _, lang := range []string{"en", "zh"} {
		if shellText[lang]["talk"] == "" || shellText[lang]["talkanon"] == "" {
			t.Fatalf("no %s text for the talk notice", lang)
		}
	}
}
