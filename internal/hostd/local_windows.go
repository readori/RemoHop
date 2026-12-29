//go:build windows

package hostd

import (
	"net"
	"strings"
)

// localPipeName is the pipe of the local channel called name of the
// settings folder dir.
func localPipeName(dir, name string) string {
	return strings.Replace(frontPipeName(dir), "remohop-front-", "remohop-"+name+"-", 1)
}

// ListenLocal opens the local channel called name of the settings folder
// dir: a named pipe that this user (for SYSTEM: SYSTEM and the
// Administrators) may open, like the control channel. It fails while
// somebody serves the name.
func ListenLocal(dir, name string) (net.Listener, error) {
	sddl, err := controlPipeSDDL()
	if err != nil {
		return nil, err
	}
	return listenPipeBuffered(localPipeName(dir, name), sddl, frontPipeBuffer)
}

// DialLocal connects to the local channel called name, if the pipe is this
// user's, SYSTEM's or the Administrators'.
func DialLocal(dir, name string) (net.Conn, error) {
	return dialFrontPipe(localPipeName(dir, name))
}
