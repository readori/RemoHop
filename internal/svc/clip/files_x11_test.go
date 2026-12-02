//go:build linux

package clip

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Files on a real X clipboard through xclip: what WriteFiles offers is a
// text/uri-list another client reads, and ReadFiles reads both that and
// the GNOME type a file manager offers.
func TestX11Files(t *testing.T) {
	display := startXvfb(t, "xclip")
	b := x11For(display, "xclip")
	ctx := context.Background()
	if _, err := b.ReadFiles(ctx); !errors.Is(err, ErrEmpty) {
		t.Fatalf("fresh X clipboard: %v", err)
	}
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "a b.txt"), filepath.Join(dir, "文件")}
	for _, p := range paths {
		os.WriteFile(p, []byte("x"), 0o600)
	}
	if err := b.WriteFiles(ctx, paths); err != nil {
		t.Fatal(err)
	}
	out, _, err := b.h.output(ctx, nil, "xclip", "-selection", "clipboard", "-o", "-t", "text/uri-list")
	if err != nil || !strings.HasPrefix(string(out), "file://"+filepath.ToSlash(dir)) {
		t.Fatalf("another client reads %q, %v", out, err)
	}
	if got, err := b.ReadFiles(ctx); err != nil || !slices.Equal(got, paths) {
		t.Errorf("read back %q, %v", got, err)
	}
	// What a GNOME file manager's Copy offers.
	gnome := "copy\n" + strings.TrimSpace(string(uriList(paths[:1])))
	if err := b.h.own(ctx, []byte(gnome), "xclip", "-selection", "clipboard", "-i", "-t", mimeGnomeFiles); err != nil {
		t.Fatal(err)
	}
	if err := confirmFiles(ctx, "x11", b, paths[:1]); err != nil {
		t.Errorf("GNOME files: %v", err)
	}
	// Text replaces them.
	if err := b.Write(ctx, Text("text")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReadFiles(ctx); !errors.Is(err, ErrEmpty) {
		t.Errorf("files after text: %v", err)
	}
	if err := x11For(display, "xsel").WriteFiles(ctx, paths); !errors.Is(err, ErrNoFileClipboard) {
		t.Errorf("xsel: %v", err)
	}
}
