package desktop

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPrintedFileName(t *testing.T) {
	for in, want := range map[string]string{
		"Invoice 2026":            "Invoice 2026.pdf",
		"report.PDF":              "report.pdf",
		"setup.exe":               "setup.exe.pdf",
		`..\..\Windows\evil`:      "Windows_evil.pdf",
		"a/b:c*d?e\"f<g>h|i":      "a_b_c_d_e_f_g_h_i.pdf",
		"":                        "document.pdf",
		" . ":                     "document.pdf",
		"CON":                     "_CON.pdf",
		"nul.txt":                 "_nul.txt.pdf",
		"Rechnung für März":       "Rechnung für März.pdf",
		"请假单":                     "请假单.pdf",
		strings.Repeat("x", 200):  strings.Repeat("x", 80) + ".pdf",
		"evil.pdf‮gpj.exe":        "evil.pdf_gpj.exe.pdf",
		"tab\there\nnewline.pdf ": "tab_here_newline.pdf",
	} {
		if got := printedFileName(in); got != want {
			t.Errorf("printedFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOpenPrinted(t *testing.T) {
	dir := t.TempDir()
	a := &App{cfg: Config{Dir: dir}}
	var opened []string
	orig := openWithSystem
	t.Cleanup(func() { openWithSystem = orig })
	openWithSystem = func(path string) error { opened = append(opened, path); return nil }

	// An old document goes when the next is opened.
	old := filepath.Join(dir, PrintedDir, "doc-old")
	os.MkdirAll(old, 0o700)
	os.WriteFile(filepath.Join(old, "x.pdf"), []byte("%PDF-"), 0o600)
	past := time.Now().Add(-printedKeep - time.Hour)
	os.Chtimes(old, past, past)

	if err := a.openPrinted("Invoice", strings.NewReader("%PDF-1.4 body")); err != nil {
		t.Fatal(err)
	}
	if err := a.openPrinted("Invoice", strings.NewReader("%PDF-1.4 other")); err != nil {
		t.Fatal(err)
	}
	if len(opened) != 2 || opened[0] == opened[1] || filepath.Base(opened[0]) != "Invoice.pdf" {
		t.Fatalf("opened %q", opened)
	}
	for i, want := range []string{"%PDF-1.4 body", "%PDF-1.4 other"} {
		b, err := os.ReadFile(opened[i])
		if err != nil || string(b) != want {
			t.Fatalf("document %d: %q %v", i, b, err)
		}
		if rel, err := filepath.Rel(filepath.Join(dir, PrintedDir), opened[i]); err != nil || strings.HasPrefix(rel, "..") {
			t.Fatalf("document %d outside the folder: %s", i, opened[i])
		}
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("the old document stayed: %v", err)
	}

	// The viewer failing: nothing is left behind.
	openWithSystem = func(string) error { return errors.New("no viewer") }
	if err := a.openPrinted("Failing", strings.NewReader("%PDF-")); err == nil || err.Error() != "no viewer" {
		t.Fatalf("failing viewer: %v", err)
	}
	ents, _ := os.ReadDir(filepath.Join(dir, PrintedDir))
	if len(ents) != 2 {
		t.Fatalf("folders left: %d, want the two opened", len(ents))
	}
}
