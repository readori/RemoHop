package dial

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/hostd"
)

// TestConfigListHidesSecrets: neither listing of the configuration shows
// the fixed password. `remohop config --json` did (audit, 2026-12), and
// a listing is what ends up in a bug report or a script's log.
func TestConfigListHidesSecrets(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	const pw = "a-fixed-password-of-the-test"
	if err := config.Set(hostd.SettingPassword, pw); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		env := &cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb}
		if code := runConfig(context.Background(), env, args); code != cli.ExitOK {
			t.Fatalf("config %v: exit %d: %s", args, code, errb.String())
		}
		return out.String()
	}
	for _, args := range [][]string{nil, {"--json"}} {
		out := run(args...)
		if strings.Contains(out, pw) {
			t.Errorf("`remohop config %s` prints the fixed password", strings.Join(args, " "))
		}
		if !strings.Contains(out, "(set)") {
			t.Errorf("`remohop config %s` does not say that a password is set:\n%s", strings.Join(args, " "), out)
		}
	}
	// Asked for by name, it is printed, as before.
	if out := run("get", hostd.SettingPassword); strings.TrimSpace(out) != pw {
		t.Errorf("`remohop config get` of the password printed %q", out)
	}
}
