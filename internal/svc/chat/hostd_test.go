package chat

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
)

// realHost runs a real host (feature switches, sessions, the control
// socket) on loopback with its own config directory, logging into logs,
// and logs in to it. It serves this process's Default hub.
func realHost(t *testing.T, logs *syncBuf) (conn *peer.Conn, hostDir, clientDir string) {
	t.Helper()
	hostDir, clientDir = t.TempDir(), t.TempDir()
	t.Setenv("REMOHOP_CONFIG_DIR", hostDir)
	noLocals := func() []netip.Addr { return nil }
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	old := slog.Default()
	slog.SetDefault(log)
	t.Cleanup(func() { slog.SetDefault(old) })
	h, err := hostd.New(hostd.Config{Dir: hostDir, Listen: "127.0.0.1:0", Locals: noLocals, Control: true, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	dctx, dcancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer dcancel()
	conn, err = dial.Dial(dctx, h.Addr().String(), dial.Options{Dir: clientDir, Password: h.Password(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, hostDir, clientDir
}

func setChat(t *testing.T, on bool) {
	t.Helper()
	v := "off"
	if on {
		v = "on"
	}
	if err := config.Set(hostd.FeatureSetting(perm.Chat), v); err != nil {
		t.Fatal(err)
	}
}

func TestRealHostFeatureOff(t *testing.T) {
	var logs syncBuf
	conn, _, _ := realHost(t, &logs)
	setChat(t, false)
	if _, err := Open(ctx(t), conn); !errors.Is(err, ErrOff) || Code(err) != CodeOff {
		t.Fatalf("chat off: %v", err)
	}
	setChat(t, true)
	c, err := Open(ctx(t), conn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Send(ctx(t), "before"); err != nil {
		t.Fatal(err)
	}
	// Switched off while open: the stream ends, and says why.
	setChat(t, false)
	select {
	case <-c.Done():
		if !errors.Is(c.Err(), ErrOff) {
			t.Fatalf("ended with %v, want ErrOff", c.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the chat stayed open after chat was switched off")
	}
	if err := c.Send(ctx(t), "after"); !errors.Is(err, ErrOff) {
		t.Fatalf("send after: %v", err)
	}
}

// TestRealHostNothingOnDisk: a conversation leaves no trace of its text in
// the host's or the client's config directory (audit log, status file,
// settings) or in the host's log, at debug level; the audit log records
// that chat was used.
func TestRealHostNothingOnDisk(t *testing.T) {
	var logs syncBuf
	conn, hostDir, clientDir := realHost(t, &logs)
	const fromViewer, fromHost = "viewer-secret-7f3a", "host-secret-91c2"
	c, err := Open(ctx(t), conn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Send(ctx(t), fromViewer); err != nil {
		t.Fatal(err)
	}
	// The host's person answers through the control socket, as
	// `remohop host chat` does.
	var res readResult
	if err := hostd.ControlCall(hostDir, "chat-read", readArgs{}, &res); err != nil {
		t.Fatal(err)
	}
	session := 0
	for _, th := range res.Threads {
		for _, m := range th.Messages {
			if m.Text == fromViewer {
				session = th.Session
			}
		}
	}
	if session == 0 {
		t.Fatalf("chat-read: %+v", res)
	}
	var sent Message
	if err := hostd.ControlCall(hostDir, "chat-send", sendArgs{Session: session, Text: fromHost}, &sent); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-c.Messages():
		if m.Text != fromHost {
			t.Fatalf("got %q", m.Text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the host's message did not arrive")
	}
	if err := hostd.ControlCall(hostDir, "chat-send", sendArgs{Session: session + 1000, Text: "x"}, nil); err == nil {
		t.Fatal("chat-send to no session succeeded")
	}
	c.Close()
	conn.Close()
	time.Sleep(200 * time.Millisecond)

	for _, dir := range []string{hostDir, clientDir} {
		filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Type()&fs.ModeSocket != 0 || d.Type()&fs.ModeNamedPipe != 0 {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			for _, s := range []string{fromViewer, fromHost} {
				if bytes.Contains(b, []byte(s)) {
					t.Errorf("%s holds message text", path)
				}
			}
			return nil
		})
	}
	for _, s := range []string{fromViewer, fromHost} {
		if bytes.Contains([]byte(logs.String()), []byte(s)) {
			t.Errorf("the log holds message text: %s", logs.String())
		}
	}
	entries, err := hostd.ReadAudit(hostDir, 100)
	if err != nil {
		t.Fatal(err)
	}
	used := false
	for _, e := range entries {
		if e.Event == "feature" && e.Fields["feature"] == string(perm.Chat) {
			used = true
		}
	}
	if !used {
		t.Fatalf("the audit log does not record that chat was used: %+v", entries)
	}
}
