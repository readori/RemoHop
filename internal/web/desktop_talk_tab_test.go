package web

import (
	"encoding/json"
	"strings"
	"testing"
)

// Talk in a real browser with Chromium's fake microphone
// (testdata/desktop_talk.js; docs/design/talk.md): offered only for a host
// whose hello sets talk and a session with input (not in the phone apps);
// the microphone opens with echo cancellation and noise suppression;
// nothing goes before the gateway answers, then Opus packets of 20 ms go as
// binary 'T' messages; every way Talk ends stops the microphone's tracks;
// a browser without an Opus encoder says so and opens no microphone.
func TestDesktopTabTalk(t *testing.T) {
	j := runDesktopScript(t, "desktop_talk.js")
	type talkMsg struct {
		Type       string
		On         bool
		SampleRate int `json:"sample_rate"`
		Channels   int
	}
	type look struct {
		Shown, Pressed bool
		Text, Toast    string
		Sent           []talkMsg
		Live, Mics     int
		State          struct {
			On, Busy, Mic bool
			Sent, Dropped int
		}
	}
	var res struct {
		Fatal                                            string
		Errors                                           []string
		Older, NoInput, Offered, Asking, On, Off         look
		HostEnded, Refused, ViewOnly, InputOff, Ended    look
		OtherHost, BeforeDrop, Dropped, NoEncoder, InApp look
		Embedded, EmbeddedMac                            look
		Asked                                            struct{ Audio map[string]any }
		BinBefore, Packets, BinAfterOff, NoEncoderMics   int
		AllOpus                                          bool
		ZH                                               []string
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	if res.Older.Shown || res.NoInput.Shown {
		t.Errorf("offered by a host that did not say it can (%+v) or without input (%+v)", res.Older, res.NoInput)
	}
	if o := res.Offered; !o.Shown || o.Pressed || o.Text != "d.talk" || o.Mics != 0 {
		t.Errorf("offered: %+v", o)
	}
	if a := res.Asking; !a.Pressed || a.Text != "d.talk.starting" || a.Live != 1 || len(a.Sent) != 1 ||
		a.Sent[0] != (talkMsg{Type: "talk", On: true, SampleRate: 48000, Channels: 1}) {
		t.Errorf("asking: %+v", a)
	}
	for _, k := range []string{"echoCancellation", "noiseSuppression"} {
		if res.Asked.Audio[k] != true {
			t.Errorf("the microphone was asked for without %s: %v", k, res.Asked.Audio)
		}
	}
	if res.BinBefore != 0 {
		t.Errorf("%d packets went before the gateway answered", res.BinBefore)
	}
	if o := res.On; !o.Pressed || o.Text != "d.talk.on" || o.Toast != "d.talk.started" || o.Live != 1 {
		t.Errorf("on: %+v", o)
	}
	// A second of speech is 50 packets of 20 ms; allow for the start.
	if res.Packets < 20 || !res.AllOpus {
		t.Errorf("%d packets in a second, all Opus of 20 ms: %v", res.Packets, res.AllOpus)
	}
	if o := res.Off; o.Pressed || o.Live != 0 || o.State.Mic || len(o.Sent) != 2 || o.Sent[1].On {
		t.Errorf("clicked off: %+v", o)
	}
	if res.BinAfterOff != 0 {
		t.Errorf("%d packets after Talk was off", res.BinAfterOff)
	}
	if e := res.HostEnded; e.Pressed || e.Live != 0 || !strings.HasPrefix(e.Toast, "d.talk.off") {
		t.Errorf("ended by the host: %+v", e)
	}
	if r := res.Refused; r.Pressed || r.Live != 0 || !strings.HasPrefix(r.Toast, "d.talk.nocontrol") {
		t.Errorf("refused: %+v", r)
	}
	if v := res.ViewOnly; v.Shown || v.Live != 0 || v.Sent[len(v.Sent)-1].On {
		t.Errorf("view only: %+v", v)
	}
	if v := res.InputOff; v.Shown || v.Live != 0 || v.Sent[len(v.Sent)-1].On {
		t.Errorf("input switched off: %+v", v)
	}
	if e := res.Ended; e.Shown || e.Live != 0 || e.State.Mic {
		t.Errorf("the session ended: %+v", e)
	}
	if o := res.OtherHost; !o.Shown || o.Pressed {
		t.Errorf("another host: %+v", o)
	}
	if b, d := res.BeforeDrop, res.Dropped; !b.State.On || b.Live != 1 || d.Live != 0 || d.Pressed {
		t.Errorf("the socket dropped: before %+v, after %+v", b, d)
	}
	if n := res.NoEncoder; n.Toast != "d.talk.noencoder" || n.Pressed || res.NoEncoderMics != 0 {
		t.Errorf("no Opus encoder: %+v, %d microphones opened", n, res.NoEncoderMics)
	}
	if res.InApp.Shown {
		t.Errorf("offered in the phone app: %+v", res.InApp)
	}
	if res.Embedded.Shown {
		t.Errorf("offered in the desktop app on Linux: %+v", res.Embedded)
	}
	if !res.EmbeddedMac.Shown {
		t.Errorf("not offered in the desktop app on macOS: %+v", res.EmbeddedMac)
	}
	if strings.Join(res.ZH, "|") != "对讲|无法对讲：此会话不能控制远程电脑。" {
		t.Errorf("zh: %q", res.ZH)
	}
}
