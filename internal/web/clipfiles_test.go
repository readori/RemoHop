package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/svc/clip"
	"github.com/readori/RemoHop/internal/svc/desktop"
)

// A file dropped on the picture: files/dest names the host's Downloads,
// and the Files tab's upload puts it there, keeping a file of the same
// name.
func TestFilesDest(t *testing.T) {
	r := newRig(t, peertest.Options{})
	dl := filepath.Join(t.TempDir(), "Downloads")
	t.Setenv("REMOHOP_DOWNLOADS_DIR", dl)
	var j struct{ Dir, Sep string }
	if code := r.jsonCall("GET", "api/v1/files/dest?"+r.q(), nil, &j); code != 200 || j.Dir != dl || j.Sep != "/" {
		t.Fatalf("dest: %d %+v", code, j)
	}
	if fi, err := os.Stat(dl); err != nil || !fi.IsDir() {
		t.Fatalf("the host did not make its Downloads folder: %v", err)
	}
	os.WriteFile(filepath.Join(dl, "a.txt"), []byte("old"), 0o600)
	var up uploadResult
	code := r.jsonCall("POST", "api/v1/files/upload?"+r.q("dir", j.Dir, "name", "a.txt", "overwrite", "0"), []byte("new"), &up)
	if code != 200 || !up.Renamed || up.Name == "a.txt" {
		t.Fatalf("upload next to a file of the same name: %d %+v", code, up)
	}
	if b, _ := os.ReadFile(filepath.Join(dl, "a.txt")); string(b) != "old" {
		t.Errorf("the existing file was overwritten")
	}
}

// Files pasted into the picture: a staging folder, the upload, and the
// host's clipboard holding them as files.
func TestClipStageAndSet(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	r := newRig(t, peertest.Options{})
	board := clip.NewMemoryBoard()
	clip.SetHostBoard(board)
	var st struct{ Dir, Sep string }
	if code := r.jsonCall("POST", "api/v1/files/clip/stage", map[string]any{"c": r.key}, &st); code != 200 || st.Dir == "" {
		t.Fatalf("stage: %d %+v", code, st)
	}
	if !strings.HasPrefix(st.Dir, os.TempDir()) {
		t.Errorf("staging folder %q is not in the host's temporary directory", st.Dir)
	}
	var up uploadResult
	if code := r.jsonCall("POST", "api/v1/files/upload?"+r.q("dir", st.Dir, "name", "photo 1.jpg", "overwrite", "0"), []byte("jpeg"), &up); code != 200 {
		t.Fatalf("upload: %d", code)
	}
	var ok map[string]any
	if code := r.jsonCall("POST", "api/v1/files/clip/set", map[string]any{"c": r.key, "paths": []string{up.Path}}, &ok); code != 200 {
		t.Fatalf("set: %d %v", code, ok)
	}
	got, err := board.ReadFiles(context.Background())
	if err != nil || !slices.Equal(got, []string{filepath.Join(st.Dir, "photo 1.jpg")}) {
		t.Fatalf("host clipboard holds %q, %v", got, err)
	}
	var e struct{ Error apiError }
	if code := r.jsonCall("POST", "api/v1/files/clip/set", map[string]any{"c": r.key, "paths": []string{"relative"}}, &e); code != 409 || e.Error.Code != "host_refused" {
		t.Errorf("a relative path: %d %+v", code, e)
	}
	if code := r.jsonCall("POST", "api/v1/files/clip/set", map[string]any{"c": r.key, "paths": []string{}}, &e); code != 400 {
		t.Errorf("no paths: %d %+v", code, e)
	}
}

// Without the file feature nothing goes: the host's refusal, with the
// feature_off code the page offers "Request file access" for.
func TestClipFilesFeatureOff(t *testing.T) {
	const why = "the host does not allow %s (feature \"file\" is switched off; its owner can allow it with `remohop config feature file on`)"
	_, reg := newFakeDesktop(t, desktop.Hello{Input: true})
	r := newRigServing(t, peertest.Options{Authorize: func(service string) error {
		if service == "fs" || service == clip.FilesService {
			return errors.New(strings.Replace(why, "%s", service, 1))
		}
		return nil
	}}, reg)
	var e struct{ Error apiError }
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"GET", "api/v1/files/dest?" + r.q(), nil},
		{"POST", "api/v1/files/clip/stage", map[string]any{"c": r.key}},
		{"POST", "api/v1/files/clip/set", map[string]any{"c": r.key, "paths": []string{"/x"}}},
	} {
		if code := r.jsonCall(c.method, c.path, c.body, &e); code != http.StatusForbidden || e.Error.Code != "feature_off" {
			t.Errorf("%s: %d %+v", c.path, code, e)
		}
	}
	ws := openDesk(t, r)
	defer ws.Close()
	readControl(t, ws, "hello")
	sendTerm(t, ws, map[string]any{"type": "host_files", "on": true})
	m := readControl(t, ws, "host_files")
	if m["code"] != "feature_off" || !strings.Contains(m["error"].(string), "switched off") || m["files"] != nil {
		t.Errorf("copy offer without the file feature: %v", m)
	}
}

// Files copied on the host reach the page while it asks for them.
func TestDesktopHostFiles(t *testing.T) {
	_, reg := newFakeDesktop(t, desktop.Hello{Input: true})
	r := newRigServing(t, peertest.Options{}, reg)
	board := clip.NewMemoryBoard()
	clip.SetHostBoard(board)
	dir := t.TempDir()
	a := filepath.Join(dir, "report <b>.pdf")
	os.WriteFile(a, bytes.Repeat([]byte("x"), 1234), 0o600)
	os.Mkdir(filepath.Join(dir, "photos"), 0o700)

	ws := openDesk(t, r)
	defer ws.Close()
	readControl(t, ws, "hello")
	sendTerm(t, ws, map[string]any{"type": "host_files", "on": true})
	// Give the host its first look, which is not reported.
	time.Sleep(300 * time.Millisecond)
	board.WriteFiles(context.Background(), []string{a, filepath.Join(dir, "photos")})
	m := readControl(t, ws, "host_files")
	files, _ := m["files"].([]any)
	if len(files) != 2 {
		t.Fatalf("host_files: %v", m)
	}
	f0, f1 := files[0].(map[string]any), files[1].(map[string]any)
	if f0["path"] != a || f0["size"] != float64(1234) || f0["dir"] != nil || f1["dir"] != true || f1["name"] != "photos" {
		t.Errorf("files: %v", files)
	}
	// Off: nothing more, even when the clipboard changes.
	sendTerm(t, ws, map[string]any{"type": "host_files", "on": false})
	time.Sleep(200 * time.Millisecond)
	board.Write(context.Background(), clip.Text("x"))
	if m := readControlWithin(t, ws, "host_files", 3*time.Second); m != nil {
		t.Errorf("host_files after off: %v", m)
	}
}

// readControlWithin is readControl that gives up after d (nil).
func readControlWithin(t *testing.T, ws *websocket.Conn, typ string, d time.Duration) map[string]any {
	t.Helper()
	end := time.Now().Add(d)
	for {
		ws.SetReadDeadline(end)
		var msg []byte
		if err := websocket.Message.Receive(ws, &msg); err != nil {
			return nil
		}
		var m map[string]any
		if json.Unmarshal(msg, &m) == nil && m["type"] == typ {
			return m
		}
	}
}
