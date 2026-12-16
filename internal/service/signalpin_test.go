package service

import (
	"crypto/ed25519"
	"strings"
	"testing"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
)

func testKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return auth.EncodeKey(pub)
}

// --signal-pin goes onto the host's command line, after --signal; it must
// be a key, and is not for --no-signal or a rendezvous server.
func TestSignalPin(t *testing.T) {
	pin := testKey(t)
	o := Options{Signal: "nas.local:21116", SignalPin: pin}
	if err := o.validate(); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(o.hostArgs(), " "), "host --signal nas.local:21116 --signal-pin "+pin; got != want {
		t.Errorf("hostArgs: %q, want %q", got, want)
	}
	for _, bad := range []Options{
		{Signal: "nas.local", SignalPin: "not-a-key"},
		{Signal: "nas.local", SignalPin: pin + "\nExecStart=/bin/sh"},
		{NoSignal: true, SignalPin: pin},
		{Role: RoleSignal, SignalPin: pin},
	} {
		if bad.validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}

	b := &systemd{euid: 1000}
	code, out, _ := runCLI(t, b, "print", "--exe", "/usr/bin/remohop", "--signal", "nas.local", "--signal-pin", pin)
	if code != 0 || !strings.Contains(out, "ExecStart=/usr/bin/remohop host --signal nas.local --signal-pin "+pin) {
		t.Errorf("print: %d %s", code, out)
	}
	for _, args := range [][]string{
		{"print", "--signal", "nas.local", "--signal-pin", "nope"},
		{"print", "--no-signal", "--signal-pin", pin},
		{"print", "--role", "signal", "--exe", "/usr/local/bin/remohop", "--signal-pin", pin},
	} {
		if code, _, errOut := runCLI(t, b, args...); code != cli.ExitUsage || !strings.Contains(errOut, "--signal-pin") {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}
	if !strings.Contains(usage, "--signal-pin") {
		t.Error("the usage does not mention --signal-pin")
	}
}
