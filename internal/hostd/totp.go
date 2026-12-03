package hostd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/qrcode"
)

// The two-step check of password logins (docs/design/host-totp.md). The
// secret is auth.TOTPFile in the config directory, never config.json.

// TOTPLabel is the name an authenticator app shows for this host: its
// device name, else an ID it was given, else "host".
func TOTPLabel(dir string) string {
	if n := DeviceName(); n != "" {
		return n
	}
	ids := map[string]string{}
	if b, err := config.ReadFile(filepath.Join(dir, idsFile)); err == nil {
		json.Unmarshal(b, &ids)
	}
	var list []string
	for _, id := range ids {
		list = append(list, id)
	}
	sort.Strings(list)
	if len(list) > 0 {
		return list[0]
	}
	return "host"
}

// TOTPSetup is a secret being set up: shown to the owner, saved only once
// they have typed a code from their app (Confirm).
type TOTPSetup struct {
	secret []byte
	// URI is the otpauth:// URI the app scans; Secret the same secret in
	// base32 for typing; QR the URI's QR code as rows of '1' and '0'.
	URI    string
	Secret string
	QR     []string
}

// newTOTPSecret makes setup secrets; tests replace it.
var newTOTPSecret = auth.NewTOTPSecret

// NewTOTPSetup starts setting the check up for the config directory dir.
// Nothing is saved yet.
func NewTOTPSetup(dir string) (*TOTPSetup, error) {
	secret, err := newTOTPSecret()
	if err != nil {
		return nil, err
	}
	s := &TOTPSetup{secret: secret, URI: auth.TOTPURI(secret, TOTPLabel(dir)), Secret: groupSecret(auth.EncodeTOTPSecret(secret))}
	if s.QR, err = qrcode.Rows(s.URI); err != nil {
		return nil, err
	}
	return s, nil
}

// Confirm checks the code the owner typed from their app and, if it is
// right, saves the secret in dir: the check is on from then on.
func (s *TOTPSetup) Confirm(dir, code string) (bool, error) {
	if !auth.VerifyTOTPSetup(s.secret, code, time.Now()) {
		return false, nil
	}
	return true, auth.OpenTOTPStore(dir).Enable(s.secret)
}

// groupSecret splits a base32 secret into groups of four for typing.
func groupSecret(s string) string {
	var parts []string
	for len(s) > 4 {
		parts = append(parts, s[:4])
		s = s[4:]
	}
	return strings.Join(append(parts, s), " ")
}

// TOTPStatus reports whether the check is on in dir; err is set when it is
// on but its file cannot be used (password logins are then refused).
func TOTPStatus(dir string) (on bool, since time.Time, err error) {
	return auth.OpenTOTPStore(dir).Status()
}

// DisableTOTP switches the check off in dir and deletes the secret.
func DisableTOTP(dir string) error { return auth.OpenTOTPStore(dir).Disable() }

// interactive reports whether env's stdin is a terminal, and toTerminal
// whether its stdout is; tests replace them.
var (
	interactive = func(env *cli.Env) bool {
		f, ok := env.Stdin.(*os.File)
		return ok && term.IsTerminal(int(f.Fd()))
	}
	toTerminal = func(env *cli.Env) bool {
		f, ok := env.Stdout.(*os.File)
		return ok && term.IsTerminal(int(f.Fd()))
	}
)

const totpUsage = "usage: remohop config totp on [--print-secret] | off | status"

// RunTOTPConfig is `remohop config totp on|off|status`. Cancelling ctx (an
// interrupt) ends the wait for the setup code.
func RunTOTPConfig(ctx context.Context, env *cli.Env, args []string) int {
	printSecret := false
	if len(args) == 2 && args[0] == "on" && args[1] == "--print-secret" {
		args, printSecret = args[:1], true
	}
	if len(args) != 1 {
		env.Errorf("%s", totpUsage)
		return cli.ExitUsage
	}
	dir, err := config.Dir()
	if err != nil {
		env.Errorf("config: %v", err)
		return cli.ExitError
	}
	switch args[0] {
	case "status":
		on, since, err := TOTPStatus(dir)
		switch {
		case err != nil:
			fmt.Fprintf(env.Stdout, "totp: on, but %v: password logins are refused until you run `remohop config totp off`\n", err)
		case on:
			fmt.Fprintf(env.Stdout, "totp: on since %s (password logins need a code from the authenticator app)\n", since.Local().Format("2006-01-02 15:04"))
		default:
			fmt.Fprintln(env.Stdout, "totp: off")
		}
		return cli.ExitOK
	case "off":
		if err := DisableTOTP(dir); err != nil {
			env.Errorf("config: %v", err)
			return cli.ExitError
		}
		fmt.Fprintln(env.Stdout, "totp: off (password logins need only the password; the secret is deleted)")
		return cli.ExitOK
	case "on":
		return runTOTPOn(ctx, env, dir, printSecret)
	}
	env.Errorf("%s", totpUsage)
	return cli.ExitUsage
}

func runTOTPOn(ctx context.Context, env *cli.Env, dir string, printSecret bool) int {
	if on, _, err := TOTPStatus(dir); on && err == nil {
		fmt.Fprintln(env.Stdout, "totp: already on. For a new secret (a new phone), run `remohop config totp off` and then `on` again.")
		return cli.ExitOK
	}
	if !interactive(env) {
		env.Errorf("config: `totp on` shows a QR code to scan and asks for a code from the app: run it in a terminal")
		return cli.ExitUsage
	}
	if !toTerminal(env) && !printSecret {
		// Redirected to a file or a pipe, the secret would outlive the
		// setup somewhere nobody chose to keep it.
		env.Errorf("config: the output is not a terminal, and `totp on` prints the secret; " +
			"run it in a terminal, or pass --print-secret to print it there anyway")
		return cli.ExitUsage
	}
	s, err := NewTOTPSetup(dir)
	if err != nil {
		env.Errorf("config: %v", err)
		return cli.ExitError
	}
	qr, err := qrcode.Terminal(s.URI)
	if err != nil {
		env.Errorf("config: %v", err)
		return cli.ExitError
	}
	if f, ok := env.Stdout.(*os.File); ok {
		qrcode.EnableColors(f)
	}
	// The text first and short, the QR code last: in a 24-line window the
	// code and the prompt under it must be on screen together.
	w := env.Stdout
	fmt.Fprintln(w, "Scan the QR code below with an authenticator app, then type the code it shows.")
	fmt.Fprintln(w, "Keep it to yourself: it makes the codes, and it is not shown again.")
	fmt.Fprintf(w, "Without a camera, add this key by hand: %s\n", s.Secret)
	fmt.Fprintf(w, "URI: %s\n", s.URI)
	fmt.Fprint(w, qr)
	// The lines are read apart, so that an interrupt (Ctrl+C, SIGTERM:
	// they cancel ctx) ends the wait; the reader stays parked on stdin
	// until the process exits, which is what follows.
	type input struct {
		line string
		err  error
	}
	lines := make(chan input)
	go func() {
		in := bufio.NewReader(env.Stdin)
		for {
			line, err := in.ReadString('\n')
			select {
			case lines <- input{line, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	for try := 0; try < 3; try++ {
		fmt.Fprint(env.Stderr, "Code from the app (to switch the check on): ")
		var got input
		select {
		case got = <-lines:
		case <-ctx.Done():
			// Nothing was saved: the secret is written only once a
			// code is confirmed.
			fmt.Fprintln(env.Stderr)
			env.Errorf("config: canceled; the check stays off")
			return cli.ExitError
		}
		if got.err != nil && got.line == "" {
			fmt.Fprintln(env.Stderr)
			env.Errorf("config: no code given; the check stays off")
			return cli.ExitError
		}
		ok, err := s.Confirm(dir, got.line)
		if err != nil {
			env.Errorf("config: %v", err)
			return cli.ExitError
		}
		if ok {
			fmt.Fprintln(w, "totp: on. Password logins to this host now need a code from the app;")
			fmt.Fprintln(w, "paired devices and authorised keys log in as before. If the phone is lost,")
			fmt.Fprintln(w, "run `remohop config totp off` here.")
			return cli.ExitOK
		}
		fmt.Fprintln(env.Stderr, "That code is not right (is the phone's clock correct?).")
	}
	env.Errorf("config: three wrong codes; the check stays off")
	return cli.ExitError
}
