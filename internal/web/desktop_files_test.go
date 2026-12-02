package web

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// The Desktop tab's files in a real browser (see testdata/desktop_files.js).
func TestDesktopTabFiles(t *testing.T) {
	j := runDesktopScript(t, "desktop_files.js")
	t.Logf("%s", j)
	type panel struct {
		Shown         bool
		Title, Msg    string
		Rows, Buttons []string
	}
	type upload struct {
		Dir, Name string
		Size      int
	}
	var res struct {
		Fatal  string
		Errors []string
		Asked  []struct {
			Type string
			On   bool
		}
		Drop struct {
			panel
			Hint, HintAfter, Prevented bool
			API                        []string
		}
		Drag struct {
			Shown, StillShown, GoneAfterLeave bool
			Toggles                           int
		}
		DropUploads []upload
		Opened      []string
		Paste       struct {
			panel
			Keys []string
			API  []struct {
				Path  string
				Paths []string
			}
		}
		PasteUploads []upload
		TextPaste    struct {
			Keys []string
			API  int
		}
		FeatureOff panel
		Off        panel
		OffAsked   struct {
			panel
			API []struct {
				Path string
				Body struct {
					C        string
					Features []string
				}
			}
		}
		OffUploads []upload
		ViewOnly   struct {
			Toast string
			API   int
		}
		Offer struct {
			Button bool
			Text   string
			Panel  bool
			Clicks int
		}
		OfferOpen struct {
			Panel  bool
			Rows   []string
			Italic int
			All    bool
		}
		Downloads []string
		OpenedDir string
		OfferGone struct{ Button, Panel bool }
		OfferOff  bool
		Hidden    struct{ Button, Panel bool }
		OffWords  map[string]map[string]string
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	if len(res.Asked) == 0 || !res.Asked[len(res.Asked)-1].On {
		t.Errorf("the page did not ask for the host's copied files: %+v", res.Asked)
	}

	if g := res.Drag; !g.Shown || g.Toggles != 1 || !g.StillShown || !g.GoneAfterLeave {
		t.Errorf("dragging over the picture: %+v (want the hint shown once, kept while crossing children, gone after leaving)", g)
	}
	d := res.Drop
	if !d.Hint || d.HintAfter || !d.Prevented {
		t.Errorf("drop hint %v, after the drop %v, drop handled %v", d.Hint, d.HintAfter, d.Prevented)
	}
	wantAPI := "files/dest,files/mkdir /home/u/Downloads/photos,files/mkdir /home/u/Downloads/photos (2),files/mkdir /home/u/Downloads/photos (2)/raw"
	if got := strings.Join(d.API, ","); got != wantAPI {
		t.Errorf("drop API calls:\n %s\nwant\n %s", got, wantAPI)
	}
	gotUp := ""
	for _, u := range res.DropUploads {
		gotUp += u.Dir + "|" + u.Name + ";"
	}
	if want := "/home/u/Downloads|notes.txt;/home/u/Downloads/photos (2)|a.jpg;/home/u/Downloads/photos (2)/raw|b.raw;"; gotUp != want {
		t.Errorf("drop uploads %s, want %s", gotUp, want)
	}
	if !d.Shown || !strings.Contains(d.Title, "/home/u/Downloads") || !strings.HasPrefix(d.Msg, "d.x.dropped ") || len(d.Rows) != 3 ||
		strings.Join(d.Buttons, ",") != "d.x.show" {
		t.Errorf("drop panel: %+v", d.panel)
	}
	if strings.Join(res.Opened, ",") != "/home/u/Downloads" {
		t.Errorf("Show in Files opened %v", res.Opened)
	}

	p := res.Paste
	for _, k := range p.Keys {
		if strings.HasPrefix(k, "KeyV") {
			t.Errorf("a paste of files sent V to the host: %v", p.Keys)
		}
	}
	if len(p.API) != 2 || p.API[0].Path != "files/clip/stage" || p.API[1].Path != "files/clip/set" ||
		strings.Join(p.API[1].Paths, ",") != "/tmp/remohop-paste/p1/one.txt,/tmp/remohop-paste/p1/two.txt" {
		t.Errorf("paste API calls: %+v", p.API)
	}
	if len(res.PasteUploads) != 2 || res.PasteUploads[0].Dir != "/tmp/remohop-paste/p1" || res.PasteUploads[1].Size != 2 {
		t.Errorf("paste uploads: %+v", res.PasteUploads)
	}
	if !strings.HasPrefix(p.Msg, "d.x.pasted ") {
		t.Errorf("paste panel: %+v", p.panel)
	}
	if k := strings.Join(res.TextPaste.Keys, ","); !strings.Contains(k, "KeyV+") || !strings.Contains(k, "KeyV-") ||
		strings.Index(k, "ControlLeft+") > strings.Index(k, "KeyV+") || res.TextPaste.API != 0 {
		t.Errorf("Ctrl+V with text: keys %s, API calls %d (want Ctrl and V to reach the host, nothing sent)", k, res.TextPaste.API)
	}

	if o := res.FeatureOff; o.Msg != "off.file" || len(o.Buttons) != 0 {
		t.Errorf("the file feature switched off on the host: %+v (want its own message and nothing to ask for)", o)
	}
	if o := res.Off; o.Msg != "d.x.notallowed" || strings.Join(o.Buttons, ",") != "d.x.askfiles" {
		t.Errorf("files not given to this session: %+v (want its own message and Request file access)", o)
	}
	if len(res.OffUploads) != 0 {
		t.Errorf("uploads without the file feature: %+v", res.OffUploads)
	}
	if a := res.OffAsked; len(a.API) == 0 || a.API[len(a.API)-1].Path != "access" || strings.Join(a.API[len(a.API)-1].Body.Features, ",") != "file" ||
		a.API[len(a.API)-1].Body.C != "P" || a.Msg != "d.x.allowed" {
		t.Errorf("Request file access: %+v", a)
	}
	if v := res.ViewOnly; v.Toast != "d.x.viewonly" || v.API != 0 {
		t.Errorf("view only: %+v", v)
	}

	if o := res.Offer; !o.Button || o.Text != `d.hf.btn {"n":3}` || o.Panel || o.Clicks != 0 {
		t.Errorf("files copied on the host: %+v (want a button, no list and no download until asked)", o)
	}
	if o := res.OfferOpen; !o.Panel || len(o.Rows) != 3 || o.Italic != 0 || !o.All || !strings.Contains(o.Rows[1], "b <i>.txt") {
		t.Errorf("the list: %+v", o)
	}
	if got := strings.Join(res.Downloads, ","); got != "/api/files/download /h/a.pdf P,/api/files/download /h/b <i>.txt P" {
		t.Errorf("Download all: %s", got)
	}
	if res.OpenedDir != "/h/dir" {
		t.Errorf("a folder's Show in Files opened %q", res.OpenedDir)
	}
	if res.OfferGone.Button || res.OfferGone.Panel || res.OfferOff {
		t.Errorf("the offer stays without files: %+v, after an error %v", res.OfferGone, res.OfferOff)
	}
	en, zh := res.OffWords["en"], res.OffWords["zh"]
	if zh["clip"] != "被控端的主人关闭了剪贴板共享。只有主人能在被控端上重新开启。" ||
		en["clip"] != "The host\u2019s owner has switched clipboard sharing off on the host. Only they can switch it back on, there." ||
		zh["file"] != "被控端的主人关闭了文件传输。只有主人能在被控端上重新开启。" || !strings.Contains(zh["shell"], "终端") ||
		!strings.Contains(en["usb"], "switched USB devices off") {
		t.Errorf("a feature switched off on the host, in the page's words: %q", res.OffWords)
	}
	for f, s := range zh {
		if regexp.MustCompile(`[A-Za-z]{3,}`).MatchString(strings.NewReplacer("USB", "", "VPN", "").Replace(s)) {
			t.Errorf("English in the Chinese words for %s switched off: %q", f, s)
		}
	}
	if res.Hidden.Button || res.Hidden.Panel {
		t.Errorf("after hide: %+v", res.Hidden)
	}
}

// The transfer box open in a narrow window (testdata/desktop_xfer_layout.js):
// the picture's size settles instead of changing many times a second.
func TestDesktopTabXferLayout(t *testing.T) {
	j := runDesktopScript(t, "desktop_xfer_layout.js")
	var res struct {
		Fatal   string
		Errors  []string
		Open    int
		Changes struct{ N, ScrollH, ClientH, ScrollW, ClientW, OffsetW, OffsetH int }
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	if res.Open < 1 {
		t.Fatalf("the transfer box is not open with a button: %s", j)
	}
	if c := res.Changes; c.N != 0 {
		t.Errorf("the picture changed size %d times in 1.5 s with the transfer box open (stage %+v)", c.N, c)
	}
	if c := res.Changes; c.ClientW != c.OffsetW || c.ClientH != c.OffsetH {
		t.Errorf("the fitted stage has a scrollbar: client %dx%d, box %dx%d", c.ClientW, c.ClientH, c.OffsetW, c.OffsetH)
	}
}
