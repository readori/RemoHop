package hostd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/signal"
)

// `remohop host --signal-pin KEY` pins the rendezvous server's key also for
// a server given with --signal, which takes no pin from the config file;
// a key that is not one, and one with --no-signal, are refused.
func TestHostSignalPin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("REMOHOP_CONFIG_DIR", dir)
	key := func() string {
		pub, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return auth.EncodeKey(pub)
	}
	pin, configured := key(), key()
	if err := config.Set(signal.SettingAddr, "127.0.0.1:19"); err != nil {
		t.Fatal(err)
	}
	if err := config.Set(signal.SettingPin, configured); err != nil {
		t.Fatal(err)
	}
	host := cli.Lookup("host")
	run := func(ctx context.Context, args ...string) (int, string) {
		var errb bytes.Buffer
		code := host.Run(ctx, &cli.Env{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &errb}, args)
		return code, errb.String()
	}
	for _, args := range [][]string{
		{"--signal", "127.0.0.1:9", "--signal-pin", "not-a-key"},
		{"--no-signal", "--signal-pin", pin},
	} {
		if code, errOut := run(context.Background(), args...); code != cli.ExitUsage || !strings.Contains(errOut, "--signal-pin") {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}

	// The pin the running host insists on, as its status says.
	pinned := func(args ...string) string {
		t.Helper()
		ctx, stop := context.WithCancel(context.Background())
		exited := make(chan int, 1)
		go func() {
			code, _ := run(ctx, append(args, "--listen", "127.0.0.1:0")...)
			exited <- code
		}()
		defer func() { stop(); <-exited }()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if st, _ := ReadStatus(dir); st != nil {
				return st.SignalPin
			}
		}
		t.Fatalf("%v: the host did not come up", args)
		return ""
	}
	if got := pinned("--signal", "127.0.0.1:9", "--signal-pin", pin); got != pin {
		t.Errorf("with --signal-pin: pinned %q, want %q", got, pin)
	}
	if got := pinned("--signal", "127.0.0.1:9"); got != "" {
		t.Errorf("a server on the command line took the configured server's pin %q", got)
	}
	if got := pinned(); got != configured {
		t.Errorf("the configured server: pinned %q, want %q", got, configured)
	}
}
