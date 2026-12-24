package mount

import (
	"context"
	"fmt"
	"os"
	"testing"
)

// TestShadowSpaceComesBack: the space desktop metadata takes in memory is
// given back when a file is rewritten or removed. It never was: a
// .DS_Store that Finder wrote again and again used the 64 MiB up, and the
// mount then refused all metadata until it was mounted again.
func TestShadowSpaceComesBack(t *testing.T) {
	d := newDavFS("/", nil, false)
	ctx := context.Background()
	buf := make([]byte, 1<<20)
	put := func(name string, n int) error {
		f, err := d.OpenFile(ctx, name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		for ; n > 0; n -= len(buf) {
			if _, err := f.Write(buf[:min(n, len(buf))]); err != nil {
				return err
			}
		}
		return nil
	}

	// One file written again and again, three times the limit in all.
	for i := range 3 * shadowMax >> 20 {
		if err := put("/.DS_Store", 1<<20); err != nil {
			t.Fatalf("rewrite %d of a 1 MiB .DS_Store: %v", i+1, err)
		}
	}
	// Files that come and go, in a directory that is renamed in between.
	if err := d.shadow.Mkdir(ctx, "/.Trashes", 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 3 * shadowMax >> 20 {
		if err := put("/.Trashes/._a", 1<<20); err != nil {
			t.Fatalf("file %d that comes and goes: %v", i+1, err)
		}
		if i%2 == 0 {
			if err := d.RemoveAll(ctx, "/.Trashes/._a"); err != nil {
				t.Fatal(err)
			}
		} else if err := d.Rename(ctx, "/.Trashes/._a", "/.Trashes/._b"); err != nil {
			t.Fatal(err)
		}
	}

	// The limit holds as before: what stays cannot go past it.
	var kept int
	for i := range 2 * shadowMax >> 22 {
		if err := put(fmt.Sprintf("/._keep%d", i), 4<<20); err != nil {
			break
		}
		kept += 4 << 20
	}
	if total := shadowSize(d.shadow, "/"); total > shadowMax || kept == 0 || kept > shadowMax {
		t.Errorf("the shadow holds %d bytes (%d of them written last), over its limit of %d", total, kept, shadowMax)
	}
	// And a write in place, which makes nothing grow, goes through when
	// the shadow is full.
	f, err := d.OpenFile(ctx, "/.DS_Store", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(buf[:4096]); err != nil {
		t.Errorf("a write in place in a full shadow: %v", err)
	}
}
