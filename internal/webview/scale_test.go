package webview

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// scaleStep changes a window in a way that a user can; do runs on the UI
// thread.
type scaleStep struct {
	name string
	do   func(Window)
}

// scaleSteps are the system's own steps of TestPageScales, and contentSize
// is the size of a window's content in logical pixels (nil: not known).
var (
	scaleSteps  []scaleStep
	contentSize func(Window) (w, h float64)
)

// The page is drawn larger and smaller with its window (Options.ScaleWidth),
// so that it has the same room at every size: real windows, and the size
// that the page in them says it has.
func TestPageScales(t *testing.T) {
	if testApp == nil {
		t.Skip("set REMOHOP_WEBVIEW_E2E=1 to open windows on this computer")
	}
	type size struct{ W, H float64 }
	sizes := make(chan size, 1000)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<!doctype html><title>x</title><style>html{overflow:hidden}</style><body>window<script>
setInterval(() => fetch('size', {method: 'POST', body: JSON.stringify({W: innerWidth, H: innerHeight})}), 100);
</script>`)
	})
	mux.HandleFunc("POST /size", func(w http.ResponseWriter, r *http.Request) {
		var s size
		if json.NewDecoder(r.Body).Decode(&s) == nil {
			select {
			case sizes <- s:
			default:
			}
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.CloseClientConnections()

	// Small, so that windows twice as large fit a test computer's screen.
	const pageW, pageH = 480, 300
	// check waits until the page has the size that the window's content
	// asks for.
	check := func(name string, w Window, width, height float64) {
		t.Helper()
		var got, want size
		var zoom float64
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); {
			if contentSize != nil {
				done := make(chan size, 1)
				testApp.Dispatch(func() { cw, ch := contentSize(w); done <- size{cw, ch} })
				s := <-done
				width, height = s.W, s.H
			}
			o := Options{ScaleWidth: pageW, ScaleHeight: pageH}
			zoom, _ = o.PageZoom(width, height)
			want = size{width / zoom, height / zoom}
			select {
			case got = <-sizes:
			case <-time.After(5 * time.Second):
			}
			// Whole pixels of the window and of the page.
			if math.Abs(got.W-want.W) <= 2 && math.Abs(got.H-want.H) <= 2 {
				t.Logf("RESULT %s: content %.0fx%.0f, zoom %.2f, page %.0fx%.0f", name, width, height, zoom, got.W, got.H)
				return
			}
		}
		t.Errorf("%s: content %.0fx%.0f, zoom %.2f: the page is %.0fx%.0f, want %.0fx%.0f", name, width, height, zoom, got.W, got.H, want.W, want.H)
	}
	open := func(width, height int) Window {
		opened := make(chan Window, 1)
		testApp.Dispatch(func() {
			w, err := testApp.NewWindow(Options{Title: "RemoHop test", URL: srv.URL, Width: width, Height: height, ScaleWidth: pageW, ScaleHeight: pageH})
			if err != nil {
				t.Errorf("window: %v", err)
			}
			opened <- w
		})
		return <-opened
	}
	for _, s := range []struct {
		name          string
		width, height int
	}{{"as laid out", pageW, pageH}, {"larger", 720, 450}, {"smaller", 400, 250}} {
		w := open(s.width, s.height)
		if t.Failed() {
			return
		}
		check(s.name, w, float64(s.width), float64(s.height))
		if s.name == "as laid out" {
			if contentSize != nil {
				done := make(chan size, 1)
				testApp.Dispatch(func() { cw, ch := contentSize(w); done <- size{cw, ch} })
				if c := <-done; math.Abs(c.W-pageW) > 1 || math.Abs(c.H-pageH) > 1 {
					t.Errorf("a window opened for a page of %dx%d has a content of %.0fx%.0f", pageW, pageH, c.W, c.H)
				}
			}
			for _, st := range scaleSteps {
				testApp.Dispatch(func() { st.do(w) })
				check(st.name, w, 0, 0)
			}
		}
		testApp.Dispatch(w.Close)
	}
}
