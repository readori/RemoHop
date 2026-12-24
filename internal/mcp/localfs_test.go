package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// swapCase returns s with the case of every ASCII letter changed.
func swapCase(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z':
			return r - 'A' + 'a'
		}
		return r
	}, s)
}

// TestGuardLocalConfigDir: no spelling of a path into the configuration
// directory gets past the guard. The directory is recognized by what it
// is, not by its name: on a file system that ignores case, another
// capitalization of its name opens the same files, and comparing names
// let the identity key be read through one (audit, 2026-12).
func TestGuardLocalConfigDir(t *testing.T) {
	base := t.TempDir()
	cfg := filepath.Join(base, "RemoHop Config")
	t.Setenv("REMOHOP_CONFIG_DIR", cfg)
	if err := os.MkdirAll(filepath.Join(cfg, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(cfg, "identity.key")
	if err := os.WriteFile(key, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}

	refused := func(name, p string) {
		t.Helper()
		if _, err := guardLocal(p); err == nil || !strings.Contains(err.Error(), "configuration directory") {
			t.Errorf("%s: guardLocal(%q) = %v, want it refused as inside the configuration directory", name, p, err)
		}
	}
	refused("the directory", cfg)
	refused("a file in it", key)
	refused("a file to be made in it", filepath.Join(cfg, "new.txt"))
	refused("a file to be made in a directory of it", filepath.Join(cfg, "sub", "new.txt"))
	for _, p := range []string{other, filepath.Join(other, "new.txt"), filepath.Join(base, "RemoHop Config 2"), filepath.Join(other, "missing", "deeper", "new.txt")} {
		if _, err := guardLocal(p); err != nil {
			t.Errorf("guardLocal(%q) = %v, want it allowed", p, err)
		}
	}

	link := filepath.Join(other, "link")
	if err := os.Symlink(cfg, link); err == nil {
		refused("through a link to the directory", filepath.Join(link, "identity.key"))
	} else {
		t.Logf("no symbolic links here (%v): that case is not tried", err)
	}

	// The same files under another capitalization, where the file system
	// has them.
	if _, err := os.Stat(swapCase(key)); err != nil {
		t.Logf("this file system tells %q from %q: the capitalization cases are not tried", swapCase(key), key)
		return
	}
	swapped := filepath.Join(base, swapCase("RemoHop Config"))
	// For the record, what comparing names made of it (the check as it
	// was): on macOS the resolved path keeps the capitalization it was
	// given, so the names differ.
	if real, err := resolve(filepath.Join(swapped, "IDENTITY.KEY")); err == nil {
		cfgReal, _ := filepath.EvalSymlinks(cfg)
		t.Logf("by its name alone, %q is inside %q: %v", real, cfgReal, strings.HasPrefix(real, cfgReal+string(filepath.Separator)))
	}
	refused("the directory, capitalized differently", swapped)
	refused("a file in it, capitalized differently", filepath.Join(swapped, "IDENTITY.KEY"))
	refused("a file to be made in it, capitalized differently", filepath.Join(swapped, "NEW.TXT"))
	refused("a file to be made in a directory of it, capitalized differently", filepath.Join(swapped, "SUB", "new.txt"))
}

// TestWithin: a path is within a directory by what the files are.
func TestWithin(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "dir")
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "dir2"), 0o700); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{
		dir:                                     true,
		filepath.Join(dir, "a", "b"):            true,
		filepath.Join(dir, "a", "missing", "f"): true,
		filepath.Join(dir, "a", "..", "..", "dir", "a"): true,
		base:                                   false,
		filepath.Join(base, "dir2"):            false,
		filepath.Join(base, "dir2", "missing"): false,
		filepath.Join(base, "missing", "dir"):  false,
	} {
		if got := within(p, dir); got != want {
			t.Errorf("within(%q, dir) = %v, want %v", p, got, want)
		}
	}
	if within(dir, filepath.Join(base, "missing")) {
		t.Error("within a directory that does not exist")
	}
}
