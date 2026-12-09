package desktop

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/readori/RemoHop/internal/config"
)

// Documents printed on a host (remote printing) that the user opens from
// the Desktop tab: the app's web view may have no PDF viewer (WebKitGTK)
// and opens no tabs, so the gateway hands each one here
// (web.Config.OpenDocument). It is written to a folder of its own under
// the config directory's "printed" folder, readable only by this user,
// and opened with the computer's PDF viewer, as a double click would. A
// day later it is deleted.

// PrintedDir, in the config directory, holds the documents opened.
const PrintedDir = "printed"

// printedKeep is how long an opened document is kept.
const printedKeep = 24 * time.Hour

// openWithSystem opens a file with the program the system has for its
// type; the tests replace it.
var openWithSystem = func(path string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("/usr/bin/open", path)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", path)
	default:
		cmd = exec.Command("xdg-open", path)
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return errors.New("this computer has no program to open PDF documents with; use Save")
		}
		return err
	}
	go cmd.Wait()
	return nil
}

// openPrinted writes the document r, titled name, to its own folder and
// opens it.
func (a *App) openPrinted(name string, r io.Reader) error {
	base := a.cfg.Dir
	if base == "" {
		d, err := config.Dir()
		if err != nil {
			return err
		}
		base = d
	}
	dir := filepath.Join(base, PrintedDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	sweepPrinted(dir, time.Now())
	sub, err := os.MkdirTemp(dir, "doc-")
	if err != nil {
		return err
	}
	path := filepath.Join(sub, printedFileName(name))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, err = io.Copy(f, r)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err == nil {
		err = openWithSystem(path)
	}
	if err != nil {
		os.RemoveAll(sub)
		return err
	}
	return nil
}

// sweepPrinted deletes the documents opened more than printedKeep ago.
func sweepPrinted(dir string, now time.Time) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "doc-") {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > printedKeep {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

// printedFileName makes a file name from a document's title: letters,
// digits and a few marks kept, the rest "_", at most 80 characters, and
// always ending in ".pdf", so that whatever the title says the file is
// opened as a PDF and nothing else. Names Windows keeps for devices get
// a "_" in front.
func printedFileName(title string) string {
	var b strings.Builder
	n := 0
	for _, r := range title {
		if n >= 80 {
			break
		}
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(" -_.,()[]&+'", r):
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
		n++
	}
	s := strings.Trim(b.String(), " ._")
	if strings.HasSuffix(strings.ToLower(s), ".pdf") {
		s = strings.TrimRight(s[:len(s)-4], " .")
	}
	if s == "" {
		s = "document"
	}
	stem, _, _ := strings.Cut(strings.ToUpper(s), ".")
	switch strings.TrimSpace(stem) {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		s = "_" + s
	}
	return s + ".pdf"
}
