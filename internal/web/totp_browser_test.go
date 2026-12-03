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

// The two-step code prompt in a real browser (see testdata/totp_prompt.js):
// in the browser's layout and, when the phone apps' script is in the
// checkout, in theirs, in English and Chinese.
func TestTOTPPromptBrowser(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if err := exec.Command("node", "-e", "require('playwright')").Run(); err != nil {
		t.Skip("the playwright module is not available to node (NODE_PATH)")
	}
	mobileJS, _ := filepath.Abs(filepath.Join("..", "..", "mobile", "shared", "remohop-mobile.js"))
	if _, err := os.Stat(mobileJS); err != nil {
		mobileJS = ""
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
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", filepath.Join("testdata", "totp_prompt.js"))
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
	min := 40
	if mobileJS != "" {
		min = 120
	}
	if res.Checked < min {
		t.Errorf("only %d checks ran", res.Checked)
	}
}
