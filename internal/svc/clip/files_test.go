package clip

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/grant"
	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/perm"
)

func TestFilesServiceIsAFileFeature(t *testing.T) {
	if f, ok := perm.Of(FilesService); !ok || f != perm.File {
		t.Fatalf("%s is in feature %q (%v), want %q", FilesService, f, ok, perm.File)
	}
}

// filesRig is a client and a host whose clipboard is a MemoryBoard, with
// the staging folders in a temporary directory.
func filesRig(t *testing.T) (*MemoryBoard, *rig, string) {
	t.Helper()
	r := newRig(t)
	root := filepath.Join(t.TempDir(), "stage")
	knobs.Lock()
	knobs.root = root
	knobs.Unlock()
	t.Cleanup(func() { knobs.Lock(); knobs.root = ""; knobs.poll = 1500 * time.Millisecond; knobs.Unlock() })
	return r.remote, r, root
}

func touch(t *testing.T, p string) string {
	t.Helper()
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFilesSetGet(t *testing.T) {
	board, r, _ := filesRig(t)
	ctx := context.Background()
	dir := t.TempDir()
	a := touch(t, filepath.Join(dir, "a b.txt"))
	sub := filepath.Join(dir, "folder 文件")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := GetFiles(ctx, r.client); err != nil || len(got) != 0 {
		t.Fatalf("empty clipboard: %v, %v", got, err)
	}
	if err := board.Write(ctx, Text("before")); err != nil {
		t.Fatal(err)
	}
	if err := SetFiles(ctx, r.client, []string{a, sub}); err != nil {
		t.Fatal(err)
	}
	if _, err := board.Read(ctx); !errors.Is(err, ErrEmpty) {
		t.Errorf("the files did not replace the text: %v", err)
	}
	got, err := GetFiles(ctx, r.client)
	if err != nil {
		t.Fatal(err)
	}
	want := []HostFile{{Path: a, Name: "a b.txt", Size: 1}, {Path: sub, Name: "folder 文件", Dir: true}}
	if !slices.Equal(got, want) {
		t.Errorf("files: %+v, want %+v", got, want)
	}
	// Text replaces the files again.
	if err := board.Write(ctx, Text("after")); err != nil {
		t.Fatal(err)
	}
	if got, _ := GetFiles(ctx, r.client); len(got) != 0 {
		t.Errorf("files after copying text: %+v", got)
	}
}

func TestFilesSetRefuses(t *testing.T) {
	board, r, _ := filesRig(t)
	ctx := context.Background()
	dir := t.TempDir()
	ok := touch(t, filepath.Join(dir, "ok"))
	many := make([]string, MaxClipFiles+1)
	for i := range many {
		many[i] = ok
	}
	for name, paths := range map[string][]string{
		"none":     nil,
		"relative": {"ok"},
		"missing":  {filepath.Join(dir, "missing")},
		"newline":  {ok + "\nx"},
		"too many": many,
	} {
		if err := SetFiles(ctx, r.client, paths); err == nil || !strings.HasPrefix(err.Error(), "remote: ") {
			t.Errorf("%s: %v, want the host's refusal", name, err)
		}
	}
	if _, err := board.ReadFiles(ctx); !errors.Is(err, ErrEmpty) {
		t.Errorf("a refused set changed the clipboard: %v", err)
	}
}

func TestFilesStage(t *testing.T) {
	_, r, root := filesRig(t)
	ctx := context.Background()
	if err := os.MkdirAll(filepath.Join(root, "old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "recent"), 0o700); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-stageMaxAge() - time.Hour)
	os.Chtimes(filepath.Join(root, "old"), past, past)
	a, err := StageFiles(ctx, r.client)
	if err != nil {
		t.Fatal(err)
	}
	b, err := StageFiles(ctx, r.client)
	if err != nil {
		t.Fatal(err)
	}
	if a == b || filepath.Dir(a) != root || filepath.Dir(b) != root {
		t.Errorf("staging folders %q and %q, want two new ones in %q", a, b, root)
	}
	if ents, _ := os.ReadDir(a); len(ents) != 0 {
		t.Errorf("a new staging folder holds %d entries", len(ents))
	}
	if _, err := os.Stat(filepath.Join(root, "old")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an old staging folder was kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "recent")); err != nil {
		t.Errorf("a recent staging folder was removed: %v", err)
	}
}

func TestFilesWatch(t *testing.T) {
	board, r, _ := filesRig(t)
	knobs.Lock()
	knobs.poll = 20 * time.Millisecond
	knobs.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	before := touch(t, filepath.Join(dir, "before"))
	copied := touch(t, filepath.Join(dir, "copied"))
	board.WriteFiles(ctx, []string{before})

	var mu sync.Mutex
	var seen [][]HostFile
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- WatchFiles(ctx, r.client, func() { close(ready) }, func(f []HostFile) {
			mu.Lock()
			seen = append(seen, f)
			mu.Unlock()
		})
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("watch ended: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("watch never got ready")
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(seen) }

	// What a paste put there (a staging folder) is not offered back.
	stage, err := StageFiles(ctx, r.client)
	if err != nil {
		t.Fatal(err)
	}
	pasted := touch(t, filepath.Join(stage, "pasted"))
	if err := SetFiles(ctx, r.client, []string{pasted}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * filesPoll())
	if n := count(); n != 0 {
		t.Fatalf("watch reported the clipboard as it was, or a paste's files: %+v", seen)
	}
	board.WriteFiles(ctx, []string{copied})
	eventually(t, "the copied file", func() bool { return count() == 1 })
	board.Write(ctx, Text("text now"))
	eventually(t, "no files", func() bool { return count() == 2 })
	mu.Lock()
	if len(seen[0]) != 1 || seen[0][0].Name != "copied" || len(seen[1]) != 0 {
		t.Errorf("watch saw %+v", seen)
	}
	mu.Unlock()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("watch ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not end with its context")
	}
}

// A board without files: watch and set say so.
func TestFilesNoFileClipboard(t *testing.T) {
	r := newRig(t)
	SetHostBoard(struct{ Board }{r.remote})
	ctx := context.Background()
	err := WatchFiles(ctx, r.client, nil, func([]HostFile) {})
	if err == nil || !strings.Contains(err.Error(), ErrNoFileClipboard.Error()) {
		t.Errorf("watch: %v", err)
	}
	p := touch(t, filepath.Join(t.TempDir(), "f"))
	if err := SetFiles(ctx, r.client, []string{p}); err == nil || !strings.Contains(err.Error(), ErrNoFileClipboard.Error()) {
		t.Errorf("set: %v", err)
	}
}

// A session on a grant (here: one whose grant state was never set, which
// refuses everything) gets no files on the clipboard.
func TestFilesRefusedOnGrant(t *testing.T) {
	SetHostBoard(NewMemoryBoard())
	t.Cleanup(func() { SetHostBoard(nil) })
	client, host := peertest.Pair(t)
	grant.Attach(host, nil)
	if _, err := GetFiles(context.Background(), client); err == nil || !strings.Contains(err.Error(), "grant") {
		t.Errorf("get on a grant: %v", err)
	}
}

func TestURIList(t *testing.T) {
	paths := []string{"/home/u/a b.txt", "/tmp/文件#1?.png", "/x/100%"}
	data := uriList(paths)
	if !strings.HasPrefix(string(data), "file:///home/u/a%20b.txt\r\n") {
		t.Errorf("uri list: %q", data)
	}
	if got := parseURIList(data); !slices.Equal(got, paths) {
		t.Errorf("round trip: %q", got)
	}
	in := "# a comment\r\nfile://localhost/etc/hosts\r\nhttp://example.com/x\r\nfile://otherhost/x\r\n\r\nfile:///ok\n"
	if got := parseURIList([]byte(in)); !slices.Equal(got, []string{"/etc/hosts", "/ok"}) {
		t.Errorf("parse: %q", got)
	}
	if got := parseGnomeFiles([]byte("copy\nfile:///a\nfile:///b%20c")); !slices.Equal(got, []string{"/a", "/b c"}) {
		t.Errorf("gnome: %q", got)
	}
	if got := parseGnomeFiles([]byte("copy")); got != nil {
		t.Errorf("gnome without files: %q", got)
	}
}

func TestBase64Lines(t *testing.T) {
	in := []string{`C:\Users\u\a b.txt`, `D:\文件\x`}
	got, err := decodeLines(encodeLines(in))
	if err != nil || !slices.Equal(got, in) {
		t.Errorf("round trip: %q, %v", got, err)
	}
}
