//go:build !windows

package hostd

import (
	"net"
	"os"
	"path/filepath"
	"time"
)

// frontSocket is the front channel (front.go) of the host on a directory:
// a Unix socket in it, for the host's user alone, like the directory.
const frontSocket = "front.sock"

// listenFront opens the front channel of the host on dir.
func listenFront(dir string) (net.Listener, error) {
	path := filepath.Join(dir, frontSocket)
	os.Remove(path) // left by a host that died; a live one holds the status lock
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	os.Chmod(path, 0o600)
	return &unixControl{ln, path}, nil
}

// dialFront connects to the front channel of the host that runs on dir.
func dialFront(dir string) (net.Conn, error) {
	return net.DialTimeout("unix", filepath.Join(dir, frontSocket), 2*time.Second)
}
