//go:build darwin

// Command bannercheck opens the "being controlled" banner of the desktop app
// (internal/desktop/assets/overlay.html) in the app's own kind of window and
// photographs it at each step. A test program for one bug, not for a release.
//
//	bannercheck -assets internal/desktop/assets -out DIR
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/ebitengine/purego/objc"

	"github.com/readori/RemoHop/internal/nativeui"
	_ "github.com/readori/RemoHop/internal/webview"
)

var (
	assets = flag.String("assets", "internal/desktop/assets", "the page's files")
	out    = flag.String("out", ".", "where the pictures go")
)

type page struct {
	mu   sync.Mutex
	who  string
	mini bool
	c    nativeui.Corner
	subs map[chan struct{}]bool
	ui   nativeui.App
	win  nativeui.Window
	n    int
}

func (p *page) state() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{"lang": "zh", "incoming": map[string]any{"sessions": []any{},
		"service_sessions": []any{map[string]any{"id": p.who, "label": p.who}}}}
}

func size(mini bool) (int, int) {
	if mini {
		return 24, 64
	}
	return 412, 64
}

func (p *page) place() {
	p.mu.Lock()
	c, mini := p.c, p.mini
	p.mu.Unlock()
	w, h := size(mini)
	p.ui.Dispatch(func() {
		if pl, ok := p.win.(nativeui.Placer); ok {
			pl.Place(c, w, h)
		}
	})
}

func (p *page) handler() http.Handler {
	m := http.NewServeMux()
	m.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.Dir(*assets))))
	m.HandleFunc("GET /overlay.html", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(*assets, "overlay.html"))
	})
	m.HandleFunc("GET /blank", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<!doctype html><title>x</title>main") })
	m.HandleFunc("POST /api/hello", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"csrf": "x", "state": p.state()})
	})
	m.HandleFunc("POST /api/banner", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Mode string
			On   bool
		}
		json.NewDecoder(r.Body).Decode(&b)
		p.mu.Lock()
		p.mini = b.On
		p.mu.Unlock()
		fmt.Printf("  the page asks: folded=%v\n", b.On)
		p.place()
		w.Write([]byte(`{"ok":true}`))
	})
	m.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		ch := make(chan struct{}, 1)
		p.mu.Lock()
		p.subs[ch] = true
		p.mu.Unlock()
		for {
			b, _ := json.Marshal(p.state())
			fmt.Fprintf(w, "data: %s\n\n", b)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-ch:
			}
		}
	})
	return m
}

func (p *page) connect(who string) {
	p.mu.Lock()
	p.who = who
	for ch := range p.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	p.mu.Unlock()
}

type rect struct{ X, Y, W, H float64 }

// shot photographs the banner's window and says how much is drawn on it.
func (p *page) shot(step string) {
	type info struct {
		num     int
		visible bool
		f, v    rect
		occ     uint
	}
	ch := make(chan info, 1)
	p.ui.Dispatch(func() {
		var in info
		wins := objc.ID(objc.GetClass("NSApplication")).Send(objc.RegisterName("sharedApplication")).Send(objc.RegisterName("windows"))
		for i := range objc.Send[uint](wins, objc.RegisterName("count")) {
			w := wins.Send(objc.RegisterName("objectAtIndex:"), i)
			if objc.Send[bool](w, objc.RegisterName("isKindOfClass:"), objc.GetClass("RemoHopOverlayWindow")) && objc.Send[bool](w, objc.RegisterName("isVisible")) {
				in = info{objc.Send[int](w, objc.RegisterName("windowNumber")), true, objc.Send[rect](w, objc.RegisterName("frame")),
					objc.Send[rect](w.Send(objc.RegisterName("contentView")), objc.RegisterName("frame")), objc.Send[uint](w, objc.RegisterName("occlusionState"))}
			}
		}
		ch <- in
	})
	in := <-ch
	p.n++
	if in.num <= 0 {
		fmt.Printf("RESULT %-28s no banner window\n", step)
		return
	}
	f := filepath.Join(*out, fmt.Sprintf("%02d-%s.png", p.n, step))
	err := exec.Command("screencapture", "-x", "-o", fmt.Sprintf("-l%d", in.num), f).Run()
	drawn := "no picture"
	if b, e := os.Open(f); e == nil {
		if img, e := png.Decode(b); e == nil {
			r := img.Bounds()
			r0, g0, b0, _ := img.At(r.Min.X+r.Dx()/2, r.Min.Y+3).RGBA()
			n := 0
			for y := r.Min.Y; y < r.Max.Y; y++ {
				for x := r.Min.X; x < r.Max.X; x++ {
					if r1, g1, b1, _ := img.At(x, y).RGBA(); r1 != r0 || g1 != g0 || b1 != b0 {
						n++
					}
				}
			}
			drawn = fmt.Sprintf("picture %dx%d, background %02x%02x%02x, %.1f %% of it drawn on", r.Dx(), r.Dy(), r0>>8, g0>>8, b0>>8, 100*float64(n)/float64(r.Dx()*r.Dy()))
		}
		b.Close()
	}
	fmt.Printf("RESULT %-28s window %.0fx%.0f, view %.0fx%.0f, visible bit %v; %s (%v)\n", step, in.f.W, in.f.H, in.v.W, in.v.H, in.occ&2 != 0, drawn, err)
}

func (p *page) open(url string) {
	p.mu.Lock()
	w, h := size(p.mini)
	c := p.c
	u := url + "/overlay.html?corner=" + c.String()
	if p.mini {
		u += "&mini=1"
	}
	p.mu.Unlock()
	p.ui.Dispatch(func() {
		win, err := p.ui.NewWindow(nativeui.Options{Title: "banner", URL: u, Width: w, Height: h, Overlay: true, Corner: c, OnClose: func() bool { return false }})
		if err != nil {
			fmt.Println("RESULT no window:", err)
			return
		}
		p.win = win
	})
}

func (p *page) steps(url string) {
	defer p.ui.Quit()
	for _, back := range []bool{false, true} {
		where := "front"
		if back { // as when somebody works in another program
			where = "back"
			exec.Command("open", "-a", "Finder").Run()
			time.Sleep(time.Second)
		}
		for _, mini := range []bool{false, true} {
			start := "card"
			if mini { // folded when the last session ended
				start = "folded"
			}
			p.mu.Lock()
			p.mini, p.who = mini, "Device A"
			p.mu.Unlock()
			name := func(s string) string { return where + "-" + start + "-" + s }
			p.open(url)
			time.Sleep(300 * time.Millisecond)
			p.shot(name("0.3s"))
			time.Sleep(1700 * time.Millisecond)
			p.shot(name("2s"))
			time.Sleep(3 * time.Second)
			p.shot(name("5s"))
			time.Sleep(5 * time.Second)
			p.shot(name("10s-tab"))
			p.connect("Device B")
			time.Sleep(time.Second)
			p.shot(name("again-1s"))
			time.Sleep(3 * time.Second)
			p.shot(name("again-4s"))
			p.ui.Dispatch(func() { p.win.Close() })
			time.Sleep(500 * time.Millisecond)
		}
	}
}

func main() {
	runtime.LockOSThread()
	flag.Parse()
	c, _ := nativeui.ParseCorner("br")
	p := &page{c: c, subs: map[chan struct{}]bool{}}
	srv := httptest.NewServer(p.handler())
	err := nativeui.Run(nativeui.Config{AppID: "bannercheck"}, func(ui nativeui.App) {
		p.ui = ui
		ui.NewWindow(nativeui.Options{Title: "bannercheck", URL: srv.URL + "/blank", Width: 500, Height: 300})
		go p.steps(srv.URL)
	})
	fmt.Println("done", err)
}
