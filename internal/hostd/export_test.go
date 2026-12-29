package hostd

import (
	"time"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/peer"
)

// Test hooks for the external test package.

// SilenceNotifications stops approval requests from showing desktop
// notifications on the machine running the tests.
func SilenceNotifications() { notifyDesktop = nil }

// EnforceGrants runs the periodic grant check now.
func (h *Host) EnforceGrants() int { return h.enforceGrants() }

// SetSessionBuiltHook makes f run in every new session between building its
// connection and serving it, and returns a function that removes it.
func SetSessionBuiltHook(f func()) (restore func()) {
	testHookSessionBuilt = f
	return func() { testHookSessionBuilt = nil }
}

// ApprovalAnswer applies a line typed at the host's terminal (cmd.go).
func ApprovalAnswer(h *Host, text string, shown int) string { return approvalAnswer(h, text, shown) }

// SetTOTPSetupHooks makes `config totp on` treat stdin as a terminal, and
// stdout as one if stdoutTerminal, and set up secret instead of a random
// one; it returns a function that undoes all three.
func SetTOTPSetupHooks(secret []byte, stdoutTerminal bool) (restore func()) {
	oldSecret, oldInteractive, oldTerminal := newTOTPSecret, interactive, toTerminal
	newTOTPSecret = func() ([]byte, error) { return secret, nil }
	interactive = func(*cli.Env) bool { return true }
	toTerminal = func(*cli.Env) bool { return stdoutTerminal }
	return func() { newTOTPSecret, interactive, toTerminal = oldSecret, oldInteractive, oldTerminal }
}

// SetFrontRetry sets how long a front end waits before it attaches again,
// and returns a function that puts the old wait back.
func SetFrontRetry(d time.Duration) (restore func()) {
	old := frontRetry
	frontRetry = d
	return func() { frontRetry = old }
}

// ConnOf returns the connection of a host-side session.
func ConnOf(s *Session) *peer.Conn { return s.conn }

// LoginWaits is how long a connection with this round trip has for its
// hello and for the rest of its login.
func LoginWaits(rtt time.Duration) (hello, login time.Duration) { return loginWaits(rtt) }

// SetUDPAgainTiming sets how soon and how often a host that is registered
// through the websocket bridge looks whether UDP works, and how long the
// bridge must have been quiet for it to move; it returns a function that
// puts the old values back.
func SetUDPAgainTiming(first, most, quiet time.Duration) (restore func()) {
	of, om, oq := udpAgainFirst, udpAgainMax, udpAgainQuiet
	udpAgainFirst, udpAgainMax, udpAgainQuiet = first, most, quiet
	return func() { udpAgainFirst, udpAgainMax, udpAgainQuiet = of, om, oq }
}

// BridgeConnected reports whether the websocket of the host's bridge is
// open.
func BridgeConnected(h *Host) bool { return h.wc != nil && h.wc.Connected() }

// SetQuietTiming makes sessions quiet after d without a stream.
func SetQuietTiming(d, every time.Duration) (restore func()) {
	oldAfter, oldCheck := quietAfter, quietCheck
	quietAfter, quietCheck = d, every
	return func() { quietAfter, quietCheck = oldAfter, oldCheck }
}

// SetNetworkCheckEvery makes a host that waits to register look for a
// change of network this often.
func SetNetworkCheckEvery(d time.Duration) (restore func()) {
	old := networkCheckEvery
	networkCheckEvery = d
	return func() { networkCheckEvery = old }
}
