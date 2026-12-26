package webview

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/nativeui"
)

// testApp is the running native application in a run with
// REMOHOP_WEBVIEW_E2E=1, which opens real windows on this computer's screen.
var testApp App

// The native loop needs the process's main thread, which is TestMain's.
func TestMain(m *testing.M) {
	if os.Getenv("REMOHOP_WEBVIEW_E2E") != "1" {
		os.Exit(m.Run())
	}
	code := 1
	err := Run(Config{AppID: "remohop", DataDir: selfTestDataDir()}, func(a App) {
		testApp = a
		go func() {
			code = m.Run()
			a.Quit()
		}()
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "webview:", err)
		code = 1
	}
	os.Exit(code)
}

// A closed window's page is gone, with its connections. On macOS it went on
// running: every "being controlled" banner left one behind that held its
// event stream, and as a web engine opens six connections to one server at
// most, the seventh or so could not load its page and stayed white.
func TestClosedWindowsLetGo(t *testing.T) {
	if testApp == nil {
		t.Skip("set REMOHOP_WEBVIEW_E2E=1 to open windows on this computer")
	}
	var mu sync.Mutex
	live, shown := 0, map[string]bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /page", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<!doctype html><title>x</title><body>window<script>
new EventSource('events' + location.search).onmessage = () => fetch('shown' + location.search, {method: 'POST'});
</script>`)
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		live++
		mu.Unlock()
		defer func() {
			mu.Lock()
			live--
			mu.Unlock()
		}()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("POST /shown", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		shown[r.URL.RawQuery] = true
		mu.Unlock()
	})
	srv := httptest.NewServer(mux)
	defer srv.CloseClientConnections()
	wait := func(ok func() bool) bool {
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			mu.Lock()
			done := ok()
			mu.Unlock()
			if done {
				return true
			}
		}
		return false
	}
	start := time.Now()
	const windows = 10
	for i := range windows {
		q := fmt.Sprint("n=", i)
		opened := make(chan Window, 1)
		testApp.Dispatch(func() {
			w, err := testApp.NewWindow(Options{Title: "RemoHop test", URL: srv.URL + "/page?" + q, Width: 412, Height: 64, Overlay: true})
			if err != nil {
				t.Errorf("window %d: %v", i, err)
			}
			opened <- w
		})
		w := <-opened
		if t.Failed() {
			return
		}
		if !wait(func() bool { return shown[q] }) {
			t.Errorf("window %d does not show its page", i)
			return
		}
		testApp.Dispatch(func() {
			if p, ok := w.(nativeui.Placer); ok {
				p.Place(nativeui.TopLeft, 24, 64)
			}
			w.Close()
			// None of these reaches a window that is gone.
			w.Close()
			w.SetTitle("closed")
			w.Hide()
		})
		if !wait(func() bool { return live == 0 }) {
			t.Errorf("the page of window %d runs on after it was closed", i)
			return
		}
	}
	t.Logf("RESULT %d windows opened and closed in %v; none left a page behind", windows, time.Since(start).Round(time.Millisecond))
}
