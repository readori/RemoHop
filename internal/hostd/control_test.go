package hostd

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The control channel's transport (a Unix socket; a named pipe on
// Windows): a request and its reply cross it, a file an earlier host left
// under the socket's name is no obstacle, a peer that says nothing is given
// up at the deadline, and closing the listener ends Accept and the channel.
func TestControlChannel(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, controlSocket), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := dialControl(dir); err == nil {
		c.Close()
		t.Fatal("dialControl reached a host where none runs")
	}
	ln, err := listenControl(dir)
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan error, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				accepted <- err
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				if line == "wait\n" {
					time.Sleep(2 * time.Second)
				}
				fmt.Fprintf(c, "you said %s", line)
			}()
		}
	}()

	for i := 0; i < 3; i++ {
		c, err := dialControl(dir)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(c, "hello %d\n", i)
		got, err := bufio.NewReader(c).ReadString('\n')
		if want := fmt.Sprintf("you said hello %d\n", i); err != nil || got != want {
			t.Fatalf("reply %q, %v; want %q", got, err, want)
		}
		c.Close()
	}

	// A host that does not answer in time.
	c, err := dialControl(dir)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(c, "wait\n")
	c.SetDeadline(time.Now().Add(200 * time.Millisecond))
	start := time.Now()
	if _, err := bufio.NewReader(c).ReadString('\n'); err == nil {
		t.Error("a read past its deadline returned data")
	} else if d := time.Since(start); d > time.Second {
		t.Errorf("the read's deadline of 200 ms took %v: %v", d, err)
	}
	c.Close()

	if err := ln.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	select {
	case err := <-accepted:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept after Close: %v, want net.ErrClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not end Accept")
	}
	if c, err := dialControl(dir); err == nil {
		c.Close()
		t.Error("dialControl reached the host after its channel closed")
	}
	// The next host on the directory.
	ln2, err := listenControl(dir)
	if err != nil {
		t.Fatalf("listen again: %v", err)
	}
	ln2.Close()
}
