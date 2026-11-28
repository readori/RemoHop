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

// layoutGateway answers the page's API calls for a gateway with saved
// hosts and one connected host (none when the page's address has
// noconn=1), whose files have long names.
func layoutGateway(w http.ResponseWriter, r *http.Request) {
	noConn := strings.Contains(r.Referer(), "noconn=1")
	conn := map[string]any{"key": "c1", "target": "123456789", "path": "punched", "auth": "token", "paired": true,
		"host_fingerprint": "SHA256:9b2e771c0aa4d3f1e5b6c7d8a9f0e1d2c3b4a5968778695a4b3c2d1e0f9a8b7c"}
	conns := []any{conn}
	if noConn {
		conns = []any{}
	}
	now := time.Now().UnixMilli()
	long := "Quarterly-financial-report-draft-final-v12-with-reviewer-comments-and-appendices-2026.xlsx"
	var out any
	switch strings.TrimPrefix(r.URL.Path, "/api/v1/") {
	case "session":
		out = map[string]any{"csrf": "x", "mode": "loopback", "version": "v0.0.0-test", "sid": "sidsidsidsidsidsid", "conns": conns, "saved_peers": true}
	case "connections":
		out = map[string]any{"conns": conns}
	case "peers":
		out = map[string]any{"peers": []any{
			map[string]any{"target": "123456789", "alias": "Studio workstation", "paired": true},
			map[string]any{"target": "555666777"},
		}}
	case "ticket":
		out = map[string]any{"ticket": "tk"}
	case "info":
		out = map[string]any{"info": map[string]any{"hostname": "studio", "os": "linux", "arch": "amd64", "load_average": []float64{0.1, 0.2, 0.3},
			"display": true, "remohop_version": "v0.0.0-test"}, "conn": conn}
	case "files/list":
		out = map[string]any{"path": "/home/ada/a/rather/deep/folder/structure/with-long-segment-names", "sep": "/", "parent": "/home/ada", "entries": []any{
			map[string]any{"name": "Documents", "display": "Documents", "dir": true, "mtime": now},
			map[string]any{"name": long, "display": long, "size": 1234567, "mtime": now},
			map[string]any{"name": "二〇二六年第三季度财务报告草稿最终版本含审阅意见和全部附录请勿外传的超长文件名称示例文档.docx",
				"display": "二〇二六年第三季度财务报告草稿最终版本含审阅意见和全部附录请勿外传的超长文件名称示例文档.docx", "size": 52428800, "mtime": now},
			map[string]any{"name": "notes.txt", "display": "notes.txt", "size": 512, "mtime": now},
		}}
	case "term/sessions":
		out = map[string]any{"sessions": []any{map[string]any{"name": "s1", "attached": false}}}
	default:
		w.WriteHeader(http.StatusNotFound)
		out = map[string]any{"error": map[string]any{"code": "not_found", "message": "no such API call"}}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// The web console's layout in a real browser, in English and Chinese, at
// 1280, 900 and 390 pixels wide: no page that scrolls sideways, no control
// outside its tab, View only sitting on the Desktop toolbar's row like its
// buttons (not with a form check box's margins), each file's actions on
// one line at the end of its row so they line up (on a phone, one column
// of equal buttons), the date on one line, no fine print under the fields
// or the file list, a phone's dialog buttons filling their rows, a saved
// host's state line in the text face, and the version labelled RemoHop.
func TestConsoleLayoutBrowser(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if err := exec.Command("node", "-e", "require('playwright')").Run(); err != nil {
		t.Skip("the playwright module is not available to node (NODE_PATH)")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/", layoutGateway)
	mux.HandleFunc("/assets/", func(w http.ResponseWriter, r *http.Request) {
		switch name := strings.TrimPrefix(r.URL.Path, "/assets/"); name {
		case "pointer.js", "audio.js":
			w.Header().Set("Content-Type", "text/javascript")
			if name == "audio.js" {
				w.Write(desktop.AudioJS)
			} else {
				w.Write(desktop.PointerJS)
			}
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
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", filepath.Join("testdata", "layout_js.js"))
	cmd.Env = append(os.Environ(), "PAGE_URL=http://"+ln.Addr().String()+"/")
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
	if res.Checked < 54 {
		t.Errorf("only %d checks ran", res.Checked)
	}
	for _, p := range res.Problems {
		t.Error(p)
	}
}
