//go:build !windows

package hostd

import (
	"net"
	"os"
	"path/filepath"
)

// ListenLocal opens the local channel called name of the settings folder
// dir: a Unix socket in it, for the folder's user alone. The caller has
// made sure that nobody serves the name (a socket left behind is replaced).
func ListenLocal(dir, name string) (net.Listener, error) {
	path := filepath.Join(dir, name+".sock")
	os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	os.Chmod(path, 0o600)
	return &unixControl{ln, path}, nil
}

// DialLocal connects to the local channel called name.
func DialLocal(dir, name string) (net.Conn, error) {
	return net.DialTimeout("unix", filepath.Join(dir, name+".sock"), localWait)
}
