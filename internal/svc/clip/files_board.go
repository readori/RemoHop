package clip

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// The FileBoard side of each clipboard backend; see files.go.

// ---- the virtual clipboard ----

// ReadFiles implements FileBoard.
func (m *MemoryBoard) ReadFiles(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.files) == 0 {
		return nil, ErrEmpty
	}
	return slices.Clone(m.files), nil
}

// WriteFiles implements FileBoard. The files replace any text or image, as
// on a system clipboard.
func (m *MemoryBoard) WriteFiles(_ context.Context, paths []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files = slices.Clone(paths)
	m.cur = Content{}
	return nil
}

// ---- the host daemon's clipboard, detected again when it goes away ----

func (redetecting) ReadFiles(ctx context.Context) ([]string, error) {
	b := currentHostBoard(ctx)
	p, err := readFiles(ctx, b)
	if stale(err) {
		forgetHostBoard(b)
		if nb := currentHostBoard(ctx); nb != b {
			return readFiles(ctx, nb)
		}
	}
	return p, err
}

func (redetecting) WriteFiles(ctx context.Context, paths []string) error {
	b := currentHostBoard(ctx)
	err := writeFiles(ctx, b, paths)
	if stale(err) {
		forgetHostBoard(b)
		if nb := currentHostBoard(ctx); nb != b {
			return writeFiles(ctx, nb, paths)
		}
	}
	return err
}

// ---- text/uri-list (RFC 2483), as X11 and Wayland file managers use ----

// uriList is paths as a text/uri-list of file: URIs.
func uriList(paths []string) []byte {
	var b strings.Builder
	for _, p := range paths {
		b.WriteString((&url.URL{Scheme: "file", Path: p}).String())
		b.WriteString("\r\n")
	}
	return []byte(b.String())
}

// parseURIList reads the local files of a text/uri-list: comments and
// anything that is not a file: URI on this machine are left out.
func parseURIList(data []byte) []string {
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || !strings.HasPrefix(u.Path, "/") {
			continue
		}
		out = append(out, u.Path)
	}
	return out
}

// parseGnomeFiles reads x-special/gnome-copied-files: "copy" or "cut" on
// the first line, then one URI per line.
func parseGnomeFiles(data []byte) []string {
	_, rest, ok := bytes.Cut(data, []byte("\n"))
	if !ok {
		return nil
	}
	return parseURIList(rest)
}

const (
	mimeURIList    = "text/uri-list"
	mimeGnomeFiles = "x-special/gnome-copied-files"
)

// confirmFiles waits until fb reads back paths; see confirmWrite.
func confirmFiles(ctx context.Context, name string, fb FileBoard, paths []string) error {
	deadline := time.Now().Add(confirmTimeout)
	for {
		if got, err := fb.ReadFiles(ctx); err == nil && slices.Equal(got, paths) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s: %w within %s", name, errNotTaken, confirmTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// ---- X11 ----

func (b *x11Board) ReadFiles(ctx context.Context) ([]string, error) {
	if b.tool != "xclip" {
		return nil, ErrNoFileClipboard
	}
	out, stderr, err := b.h.output(ctx, nil, "xclip", "-selection", "clipboard", "-o", "-t", "TARGETS")
	if err != nil {
		if cantConnect(stderr) {
			return nil, fmt.Errorf("%w: %s", errUnavailable, stderr)
		}
		return nil, ErrEmpty
	}
	targets := strings.Fields(string(out))
	for _, t := range []string{mimeURIList, mimeGnomeFiles} {
		if !slices.Contains(targets, t) {
			continue
		}
		data, _, err := b.h.output(ctx, nil, "xclip", "-selection", "clipboard", "-o", "-t", t)
		if err != nil {
			return nil, ErrEmpty
		}
		var p []string
		if t == mimeURIList {
			p = parseURIList(data)
		} else {
			p = parseGnomeFiles(data)
		}
		if len(p) == 0 {
			return nil, ErrEmpty
		}
		return p, nil
	}
	return nil, ErrEmpty
}

// WriteFiles offers the files as text/uri-list, the one type xclip can
// serve at a time; see the design note for the file managers that read
// only the GNOME type.
func (b *x11Board) WriteFiles(ctx context.Context, paths []string) error {
	if b.tool != "xclip" {
		return ErrNoFileClipboard
	}
	if err := b.h.own(ctx, uriList(paths), "xclip", "-selection", "clipboard", "-i", "-t", mimeURIList); err != nil {
		if cantConnect(err.Error()) {
			return fmt.Errorf("%w: %v", errUnavailable, err)
		}
		return err
	}
	return confirmFiles(ctx, b.Name(), b, paths)
}

// ---- Wayland ----

func (b *waylandBoard) ReadFiles(ctx context.Context) ([]string, error) {
	out, stderr, err := b.h.output(ctx, nil, "wl-paste", "--list-types")
	if err != nil {
		if cantConnect(stderr) {
			return nil, fmt.Errorf("%w: %s", errUnavailable, stderr)
		}
		return nil, ErrEmpty
	}
	types := strings.Fields(string(out))
	for _, t := range []string{mimeURIList, mimeGnomeFiles} {
		if !slices.Contains(types, t) {
			continue
		}
		data, _, err := b.h.output(ctx, nil, "wl-paste", "--no-newline", "--type", t)
		if err != nil {
			return nil, ErrEmpty
		}
		var p []string
		if t == mimeURIList {
			p = parseURIList(data)
		} else {
			p = parseGnomeFiles(data)
		}
		if len(p) == 0 {
			return nil, ErrEmpty
		}
		return p, nil
	}
	return nil, ErrEmpty
}

func (b *waylandBoard) WriteFiles(ctx context.Context, paths []string) error {
	if err := b.h.own(ctx, uriList(paths), "wl-copy", "--type", mimeURIList); err != nil {
		return err
	}
	return confirmFiles(ctx, b.Name(), b, paths)
}

// ---- macOS: NSPasteboard file URLs through JavaScript for Automation ----

// jxaReadFiles prints the file URLs on the general pasteboard as a JSON
// array of paths.
const jxaReadFiles = `ObjC.import('AppKit');
var out = [];
try {
  var pb = $.NSPasteboard.generalPasteboard;
  var opts = $.NSDictionary.dictionaryWithObjectForKey($.NSNumber.numberWithBool(true), $('NSPasteboardURLReadingFileURLsOnlyKey'));
  var urls = pb.readObjectsForClassesOptions($.NSArray.arrayWithObject($.NSURL), opts);
  var n = urls ? urls.count : 0;
  for (var i = 0; i < n; i++) out.push(urls.objectAtIndex(i).path.js);
} catch (e) {}
JSON.stringify(out);`

// jxaWriteFiles puts its arguments, absolute paths, on the general
// pasteboard as file URLs (what Finder's Copy puts there).
const jxaWriteFiles = `function run(argv) {
  ObjC.import('AppKit');
  var pb = $.NSPasteboard.generalPasteboard;
  var a = $.NSMutableArray.array;
  for (var i = 0; i < argv.length; i++) a.addObject($.NSURL.fileURLWithPath(argv[i]));
  pb.clearContents;
  return pb.writeObjects(a) ? 'ok' : 'refused';
}`

func (b *macBoard) ReadFiles(ctx context.Context) ([]string, error) {
	out, stderr, err := b.h.output(ctx, nil, "osascript", "-l", "JavaScript", "-e", jxaReadFiles)
	if err != nil {
		return nil, fmt.Errorf("osascript: %w %s", err, stderr)
	}
	var paths []string
	if json.Unmarshal(bytes.TrimSpace(out), &paths) != nil || len(paths) == 0 {
		return nil, ErrEmpty
	}
	return paths, nil
}

func (b *macBoard) WriteFiles(ctx context.Context, paths []string) error {
	args := append([]string{"-l", "JavaScript", "-e", jxaWriteFiles}, paths...)
	out, stderr, err := b.h.output(ctx, nil, "osascript", args...)
	if err != nil {
		return fmt.Errorf("osascript: %w %s", err, stderr)
	}
	if strings.TrimSpace(string(out)) != "ok" {
		return errors.New("the pasteboard did not take the files")
	}
	return nil
}

// ---- Windows: CF_HDROP through Windows Forms ----

// Paths cross the process boundary as base64 UTF-8, one per line.
const psReadFiles = `
if ([Windows.Forms.Clipboard]::ContainsFileDropList()) {
  foreach ($p in [Windows.Forms.Clipboard]::GetFileDropList()) {
    [Console]::Out.Write([Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($p)) + "` + "`n" + `")
  }
}`

const psWriteFiles = `$c=New-Object Collections.Specialized.StringCollection
foreach ($l in ([Console]::In.ReadToEnd() -split "` + "`n" + `")) { $l=$l.Trim(); if ($l) { [void]$c.Add([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($l))) } }
[Windows.Forms.Clipboard]::SetFileDropList($c)`

func (b *winBoard) ReadFiles(ctx context.Context) ([]string, error) {
	out, stderr, err := b.h.output(ctx, nil, b.exe, psArgs(psReadFiles)...)
	if err != nil {
		return nil, fmt.Errorf("powershell: %w %s", err, stderr)
	}
	paths, err := decodeLines(out)
	if err != nil || len(paths) == 0 {
		return nil, ErrEmpty
	}
	return paths, nil
}

func (b *winBoard) WriteFiles(ctx context.Context, paths []string) error {
	if _, stderr, err := b.h.output(ctx, encodeLines(paths), b.exe, psArgs(psWriteFiles)...); err != nil {
		return fmt.Errorf("powershell: %w %s", err, stderr)
	}
	return nil
}

// encodeLines and decodeLines carry strings as base64 lines.
func encodeLines(ss []string) []byte {
	var b bytes.Buffer
	for _, s := range ss {
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(s)))
		b.WriteByte('\n')
	}
	return b.Bytes()
}

func decodeLines(data []byte) ([]string, error) {
	var out []string
	for _, l := range bytes.Fields(data) {
		s, err := base64.StdEncoding.DecodeString(string(l))
		if err != nil {
			return nil, err
		}
		out = append(out, string(s))
	}
	return out, nil
}
