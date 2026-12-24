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
		// Who is connected to the service.
		{`{"id":"123456789","online":true,"sessions":[{"name":"Ann's laptop","identity":"ab12:cd34","since":1700000000}],"more_sessions":2}`,
			Public{ID: "123456789", Online: true, Sessions: []PublicSession{{Name: "Ann's laptop", Identity: "ab12:cd34", Since: 1700000000}}, More: 2}, true},
		{`{"id":"123456789","sessions":[{"name":"a\nb"}]}`, Public{}, false},
		{`{"id":"123456789","sessions":[{"name":"a\u001b[2J"}]}`, Public{}, false},
		{`{"id":"123456789","sessions":[{"name":""}]}`, Public{}, false},
		{`{"id":"123456789","sessions":[{"name":" padded "}]}`, Public{}, false},
		{`{"id":"123456789","sessions":[{"name":"x","identity":"a b"}]}`, Public{}, false},
		{`{"id":"123456789","sessions":[{"name":"1"},{"name":"2"},{"name":"3"},{"name":"4"},{"name":"5"},{"name":"6"},{"name":"7"},{"name":"8"},{"name":"9"}]}`, Public{}, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, PublicFile), []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, ok := ReadPublic(dir); ok != c.ok || !got.Equal(c.want) {
			t.Errorf("%s: %+v, %v; want %+v, %v", c.body, got, ok, c.want, c.ok)
		}
	}
}
