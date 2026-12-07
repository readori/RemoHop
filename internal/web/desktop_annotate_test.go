package web

import (
	"encoding/json"
	"strings"
	"testing"
)

// Drawing on the host's screen from the Desktop tab (desktop_annotate.js):
// offered only by a host that says it can, to a session with input; the
// tool bar works from the keyboard; a drag in draw mode draws on the
// page and goes to the host as an annotate stroke, not as input; Undo and
// Clear are sent; a refusal is said; view only takes it away.
func TestDesktopTabAnnotate(t *testing.T) {
	j := runDesktopScript(t, "desktop_annotate.js")
	type ann struct {
		Op, Tool, Color string
		ID              uint32
		Width           float64
		Pts             [][2]float64
		Final           bool
	}
	type look struct {
		Shown, Pressed, Bar, Canvas bool
		Inked, Input                int
		Toast, Focus                string
		Tools                       []string
		Sent                        []struct{ Ann ann }
	}
	var res struct {
		Fatal                                     string
		Errors                                    []string
		Older, Offered, On, Arrow, Drawing, Drawn look
		Faded, Refused, Escaped, ViewOnly         look
		UndoClear                                 []struct{ Ann ann }
		Zh                                        []string
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	if res.Older.Shown {
		t.Errorf("offered by a host that did not say it can: %+v", res.Older)
	}
	if o := res.Offered; !o.Shown || o.Pressed || o.Bar {
		t.Errorf("offered: %+v", o)
	}
	if o := res.On; !o.Pressed || !o.Bar || !o.Canvas {
		t.Errorf("draw mode on from the keyboard: %+v", o)
	}
	if a := res.Arrow; len(a.Tools) != 1 || a.Tools[0] != "arrow" || a.Focus != "arrow" {
		t.Errorf("arrow chosen with the arrow keys: %+v", a)
	}
	if d := res.Drawing; d.Inked == 0 {
		t.Errorf("nothing drawn on the page while drawing: %+v", d)
	}
	d := res.Drawn
	if d.Input != 0 {
		t.Errorf("draw mode sent %d input events", d.Input)
	}
	if len(d.Sent) == 0 {
		t.Fatalf("no stroke sent: %+v", d)
	}
	var pts int
	for i, m := range d.Sent {
		a := m.Ann
		if a.Op != "stroke" || a.Tool != "arrow" || a.Color != "#e53935" || a.ID != d.Sent[0].Ann.ID || a.ID == 0 {
			t.Errorf("piece %d: %+v", i, a)
		}
		// 4 host pixels on a 1080-line screen, as the page draws it.
		if a.Width != 4 {
			t.Errorf("piece %d width %v", i, a.Width)
		}
		if a.Final != (i == len(d.Sent)-1) {
			t.Errorf("piece %d of %d final %v", i, len(d.Sent), a.Final)
		}
		for _, p := range a.Pts {
			if p[0] < 0.15 || p[0] > 0.85 || p[1] < 0.45 || p[1] > 0.55 {
				t.Errorf("point %v off the line drawn", p)
			}
		}
		pts += len(a.Pts)
	}
	if pts < 10 {
		t.Errorf("%d points sent for a drag of 30 moves", pts)
	}
	if f := res.Faded; f.Inked != 0 {
		t.Errorf("the page's copy did not fade: %+v", f)
	}
	if u := res.UndoClear; len(u) != 2 || u[0].Ann.Op != "undo" || u[1].Ann.Op != "clear" {
		t.Errorf("undo and clear: %+v", u)
	}
	if r := res.Refused; !strings.Contains(r.Toast, "d.ann.fail") || !strings.Contains(r.Toast, "200 strokes") {
		t.Errorf("refused: %+v", r)
	}
	if e := res.Escaped; e.Pressed || e.Bar || e.Focus != "d-draw" {
		t.Errorf("Esc: %+v", e)
	}
	if v := res.ViewOnly; v.Shown || v.Pressed || v.Bar {
		t.Errorf("view only: %+v", v)
	}
	if strings.Join(res.Zh, "|") != "标注|标注工具" {
		t.Errorf("zh: %q", res.Zh)
	}
}
