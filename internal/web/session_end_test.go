package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/svc/desktop"
)

// A session the host ends, in a real browser with the phone apps' script
// (see testdata/session_end.js), in English and Chinese: the end is said
// in the page's words with the host's reason ("此会话已结束：the host ended
// the session: disconnected on the phone" before), the status dot is no
// longer green next to "Not connected", the apps' list of open sessions
// says it is over and connects again on a tap (it said "Connected · tap to
// return"), and the first-connection notice goes with the session.
func TestSessionEndBrowser(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if err := exec.Command("node", "-e", "require('playwright')").Run(); err != nil {
		t.Skip("the playwright module is not available to node (NODE_PATH)")
	}
	mobileJS, err := filepath.Abs(filepath.Join("..", "..", "mobile", "shared", "remohop-mobile.js"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mobileJS); err != nil {
		t.Skip("the phone apps' script is not in this checkout")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/assets/", func(w http.ResponseWriter, r *http.Request) {
		switch name := strings.TrimPrefix(r.URL.Path, "/assets/"); name {
		case "pointer.js":
			w.Header().Set("Content-Type", "text/javascript")
			w.Write(desktop.PointerJS)
		case "audio.js":
			w.Header().Set("Content-Type", "text/javascript")
			w.Write(desktop.AudioJS)
		default:
			http.ServeFile(w, r, filepath.Join("assets", filepath.Base(name)))
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join("assets", "index.html"))
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", filepath.Join("testdata", "session_end.js"))
	cmd.Env = append(os.Environ(), "PAGE_URL=http://"+ln.Addr().String()+"/", "MOBILE_JS="+mobileJS)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("browser script: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	_, j, ok := strings.Cut(stdout.String(), "RESULT ")
	if !ok {
		t.Fatalf("no result:\n%s\n%s", stdout.String(), stderr.String())
	}
	var res struct {
		Fatal    string
		Errors   []string
		Problems []string
		Checked  int
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	for _, p := range res.Problems {
		t.Error(p)
	}
	if res.Checked < 40 {
		t.Errorf("only %d checks ran", res.Checked)
	}
}
