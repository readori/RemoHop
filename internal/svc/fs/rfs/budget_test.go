package rfs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/wire"
)

// TestHandlesAreCountedPerSession: the open files of a session are counted
// over all its control streams. Counted for each stream, a session could
// hold open as many as it liked by opening more streams (audit, 2026-12).
func TestHandlesAreCountedPerSession(t *testing.T) {
	old := maxHandles
	maxHandles = 6
	t.Cleanup(func() { maxHandles = old })

	dir := t.TempDir()
	name := filepath.Join(dir, "f")
	if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	conn, _ := peertest.Pair(t)
	ctx := tctx(t)
	a, err := NewClient(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	b, err := NewClient(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })

	var open []*File
	for i := range maxHandles {
		c := a
		if i%2 == 1 {
			c = b
		}
		f, err := c.Open(ctx, name)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		open = append(open, f)
	}
	for _, c := range []*Client{a, b} {
		if _, err := c.Open(ctx, name); !errors.Is(err, syscall.EMFILE) {
			t.Fatalf("one more than the session may have open: %v, want EMFILE", err)
		}
	}
	// A handle closed on one stream is free for the other.
	if err := open[0].Close(); err != nil { // one of a's
		t.Fatal(err)
	}
	f, err := b.Open(ctx, name)
	if err != nil {
		t.Fatalf("after a close on the other stream: %v", err)
	}
	if _, err := a.Open(ctx, name); !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("full again: %v, want EMFILE", err)
	}
	f.Close()
	// A stream that ends gives all of its handles back.
	b.Close()
	deadline := time.Now().Add(5 * time.Second)
	for n := 0; n < maxHandles/2; {
		if _, err := a.Open(ctx, name); err == nil {
			n++
		} else if !errors.Is(err, syscall.EMFILE) || time.Now().After(deadline) {
			t.Fatalf("after the other stream ended, %d more opened: %v", n, err)
		} else {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// TestRequestsAreCountedPerSession: what the host holds in memory for a
// session, requests and their answers, is bounded over all its control
// streams. Bounded for each stream, a session that sent reads on many
// streams and took no answer had the host hold them all (audit, 2026-12).
func TestRequestsAreCountedPerSession(t *testing.T) {
	old := maxSessInflight
	maxSessInflight = 2
	t.Cleanup(func() { maxSessInflight = old })

	dir := t.TempDir()
	name := filepath.Join(dir, "big")
	if err := os.WriteFile(name, make([]byte, MaxIO), 0o600); err != nil {
		t.Fatal(err)
	}
	conn, _ := peertest.Pair(t)
	ctx := tctx(t)
	meta, _ := json.Marshal(&request{Path: name})

	// One stream asks for the file many times and reads no answer: its
	// answers fill what the stream may carry unread, and stay with the host.
	hog, err := conn.Open(ctx, ServiceControl, openReq{Version: protoVersion})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hog.Close() })
	const asked = 48
	for i := range asked {
		if _, err := hog.Write(appendMsg(opReadFile, uint32(i+1), meta, nil)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(500 * time.Millisecond)

	// Another stream of the same session now waits for its turn.
	other, err := conn.Open(ctx, ServiceControl, openReq{Version: protoVersion})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	if _, err := other.Write(appendMsg(opStat, 7, meta, nil)); err != nil {
		t.Fatal(err)
	}
	answered := make(chan error, 1)
	go func() {
		_, payload, err := wire.ReadFrame(other, nil)
		if err == nil {
			var id uint32
			if id, _, _, err = parseMsg(payload); err == nil && id != 7 {
				err = errors.New("an answer to another request")
			}
		}
		answered <- err
	}()
	select {
	case err := <-answered:
		t.Fatalf("a second stream was served while the session's requests were all held (%v): the bound is not the session's", err)
	case <-time.After(700 * time.Millisecond):
	}

	// Once the first stream's answers are read, the other is served.
	go func() {
		for range asked {
			if _, _, err := wire.ReadFrame(hog, nil); err != nil {
				return
			}
		}
	}()
	select {
	case err := <-answered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the second stream was not served after the first one's answers were read")
	}
}

// TestOversizeRequestIsNotHeld: a control frame larger than any request
// is answered E2BIG without being taken into memory, and the stream goes
// on.
func TestOversizeRequestIsNotHeld(t *testing.T) {
	conn, _ := peertest.Pair(t)
	ctx := tctx(t)
	st, err := conn.Open(ctx, ServiceControl, openReq{Version: protoVersion})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	meta, _ := json.Marshal(&request{Path: t.TempDir()})
	go func() {
		st.Write(appendMsg(opWrite, 5, meta, make([]byte, maxRequest)))
		st.Write(appendMsg(opStat, 6, meta, nil))
	}()
	for _, want := range []struct {
		id  uint32
		typ byte
	}{{5, stErr}, {6, stOK}} {
		typ, payload, err := wire.ReadFrame(st, nil)
		if err != nil {
			t.Fatal(err)
		}
		id, m, _, err := parseMsg(payload)
		if err != nil || id != want.id || typ != want.typ {
			t.Fatalf("answer %d: id %d type %d (%s) %v", want.id, id, typ, m, err)
		}
		if want.typ == stErr {
			var rep reply
			if json.Unmarshal(m, &rep); rep.Code != "E2BIG" {
				t.Fatalf("an oversize request was answered %q, want E2BIG", rep.Code)
			}
		}
	}
	_ = context.Background
}
