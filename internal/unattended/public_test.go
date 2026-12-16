package unattended

import (
	"os"
	"path/filepath"
	"testing"
)

// The desktop app reads the service's public file as it finds it: a file
// that is not one, or holds what no service writes, is no ID.
func TestReadPublic(t *testing.T) {
	dir := t.TempDir()
	if _, ok := ReadPublic(dir); ok {
		t.Fatal("a public file where there is none")
	}
	for _, c := range []struct {
		body string
		want Public
		ok   bool
	}{
		{`{"id":"123456789","online":true,"signal":"nas.local:21116"}`, Public{ID: "123456789", Online: true, Signal: "nas.local:21116"}, true},
		{`{"online":false}`, Public{}, true}, // not registered yet
		{`{"id":"123456789","signal":"nas.local","signal_pin":"bm90IGEga2V5IGJ1dCBwbGFpbg"}`, Public{ID: "123456789", Signal: "nas.local", Pin: "bm90IGEga2V5IGJ1dCBwbGFpbg"}, true},
		{`{"id":"123456789","signal_pin":"a\nb"}`, Public{}, false},
		{`{"id":"12345678x"}`, Public{}, false},
		{`{"id":"123456789","signal":"a b"}`, Public{}, false},
		{`{"id":"123456789","signal":"a\u001b[2J"}`, Public{}, false},
		{`not json`, Public{}, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, PublicFile), []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, ok := ReadPublic(dir); ok != c.ok || got != c.want {
			t.Errorf("%s: %+v, %v; want %+v, %v", c.body, got, ok, c.want, c.ok)
		}
	}
}
