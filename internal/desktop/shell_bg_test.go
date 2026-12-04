package desktop

import (
	"os"
	"regexp"
	"testing"
)

// The main window's colour before the page draws must be the page's own
// background, or the window flashes another colour as it opens.
func TestPageBackgroundMatchesCSS(t *testing.T) {
	css, err := os.ReadFile("assets/style.css")
	if err != nil {
		t.Fatal(err)
	}
	bg := regexp.MustCompile(`--bg: (#[0-9a-fA-F]{6});`).FindAllSubmatch(css, -1)
	if len(bg) < 2 {
		t.Fatalf("found %d --bg values in style.css", len(bg))
	}
	// The first is :root (light), the second the dark scheme.
	if got := string(bg[0][1]); got != pageBg {
		t.Errorf("light --bg is %s, pageBg %s", got, pageBg)
	}
	if got := string(bg[1][1]); got != pageBgDark {
		t.Errorf("dark --bg is %s, pageBgDark %s", got, pageBgDark)
	}
	for _, v := range bg[2:] {
		if s := string(v[1]); s != pageBg && s != pageBgDark {
			t.Errorf("another --bg value %s: update pageBg/pageBgDark", s)
		}
	}
}
