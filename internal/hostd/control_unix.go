//go:build !windows

package hostd

import (
	"net"
	"os"
	"path/filepath"
	"time"
)

// listenControl opens the control channel of the host on dir: the Unix
// socket controlSocket in it.
func listenControl(dir string) (net.Listener, error) {
	path := filepath.Join(dir, controlSocket)
	os.Remove(path) // left by a host that died; a live one holds the status lock
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	os.Chmod(path, 0o600)
	return &unixControl{ln, path}, nil
}

// unixControl removes its socket when closed.
type unixControl struct {
	net.Listener
	path string
}

func (u *unixControl) Close() error {
	err := u.Listener.Close()
	os.Remove(u.path)
	return err
}

// dialControl connects to the control channel of the host running on dir.
func dialControl(dir string) (net.Conn, error) {
	return net.DialTimeout("unix", filepath.Join(dir, controlSocket), 2*time.Second)
}
