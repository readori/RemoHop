package dial

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"golang.org/x/term"
)

const restartUsage = `Usage: remohop restart TARGET [--wait] [--yes]
       remohop <ID> restart [--wait] [--yes]

Restart the host's computer. This machine's session must be allowed to
control the host (the host's input feature); the host's owner is not asked
again. The host answers, then restarts about 5 seconds later.

A host that is only the desktop app (or ` + "`remohop host`" + `) under a user's
account is reachable again only after someone logs in and RemoHop starts;
without unattended access (` + "`remohop service install`" + `) it does not come
back by itself. The command says so, and asks before it restarts such a
host (or one that is locked, whose open applications a restart closes
without saving, or one this run logged in to with its temporary password,
which changes); without a terminal to ask at, it needs --yes.

  --wait   wait for the host to come back: log in again 20 seconds after
           the restart, then every 10 to 15 seconds, for at most 10
           minutes, with the same credential (the saved pairing or key,
           or the password typed for this run; for the host's temporary
           password, a pairing made for the purpose and kept in memory)
           and the same host key; a host that answers without having
           restarted is not "back"
  --yes    restart without asking

Exit status: 0 when the restart was accepted (and, with --wait, the host
is back), 1 when the host refused or did not come back in time, 2 for
usage errors, 3 when the host could not be reached.
`

func init() {
	cli.Register(&cli.Command{Name: "restart", Summary: "restart a host's computer (and wait for it to come back)", Usage: restartUsage,
		Run: runRestartLocal, RemoteRun: runRestart})
}

// restartWait is the schedule of the logins after a restart, as the web
// gateway's (internal/web/restart.go).
type restartWait struct {
	first, every, jitter, limit time.Duration
}

var defaultRestartWait = restartWait{first: 20 * time.Second, every: 10 * time.Second, jitter: 5 * time.Second, limit: 10 * time.Minute}

// runRestartLocal is `remohop restart TARGET [--wait]`.
func runRestartLocal(ctx context.Context, env *cli.Env, args []string) int {
	var target string
	var rest []string
	for _, a := range args {
		if target == "" && a != "" && a[0] != '-' {
			target = a
			continue
		}
		rest = append(rest, a)
	}
	if target == "" {
		env.Errorf("usage: remohop restart TARGET [--wait] [--yes]")
		return cli.ExitUsage
	}
	env.Target = cli.NormalizeTarget(target)
	defer env.Close()
	return runRestart(ctx, env, rest)
}

// runRestart is `remohop <ID> restart [--wait] [--yes]`.
func runRestart(ctx context.Context, env *cli.Env, args []string) int {
	fs := newFlags(env, "restart", restartUsage)
	wait := fs.Bool("wait", false, "")
	yes := fs.Bool("yes", false, "")
	if err := fs.Parse(args); err != nil {
		return cli.ExitUsage
	}
	if fs.NArg() > 0 {
		env.Errorf("usage: remohop restart TARGET [--wait] [--yes]")
		return cli.ExitUsage
	}
	o := restartOpts{wait: *wait, yes: *yes}
	if f, ok := env.Stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		o.confirm = func(q string) bool {
			fmt.Fprintf(env.Stderr, "%s [y/N] ", q)
			line, _ := bufio.NewReader(f).ReadString('\n')
			a := strings.ToLower(strings.TrimSpace(line))
			return a == "y" || a == "yes"
		}
	}
	return restartWith(ctx, env, newRelogin(env), o, defaultRestartWait)
}

// restartOpts are the command's choices: wait for the host, and the user's
// consent (--yes, or confirm's answer on a terminal; confirm is nil
// without one).
type restartOpts struct {
	wait, yes bool
	confirm   func(question string) bool
}

// relogin logs in to env.Target as any command does, and again after the
// restart with the same credential: the password typed for this run, if
// the host asked for one, or a pairing made for the purpose, both kept in
// memory only.
type relogin struct {
	target  string
	opts    Options
	typed   string
	pairing *hostd.Pairing
	// dial is Dial; tests count or replace it.
	dial func(ctx context.Context, target string, o Options) (*peer.Conn, error)
}

func newRelogin(env *cli.Env) *relogin {
	r := &relogin{target: env.Target, opts: OptionsFromEnv(env), dial: Dial}
	if prompt := r.opts.Prompt; prompt != nil {
		r.opts.Prompt = func(ctx context.Context, req PromptRequest) (string, error) {
			pw, err := prompt(ctx, req)
			if err == nil {
				r.typed = pw
			}
			return pw, err
		}
	}
	return r
}

func (r *relogin) login(ctx context.Context) (*peer.Conn, error) {
	o := r.opts
	if r.typed != "" {
		o.Password = r.typed
	}
	if r.pairing != nil {
		o.Pairing, o.Password = r.pairing, ""
	}
	if err := rendezvousFirst(r.target, o); err != nil {
		return nil, err
	}
	return r.dial(ctx, r.target, o)
}

// errNewPassword: the host is back, but the session logged in with its
// temporary password, which it replaced when it started.
var errNewPassword = errors.New("the host is back, but it has a new password since it restarted (this run logged in with its temporary password); connect with the new one")

func restartWith(ctx context.Context, env *cli.Env, rl *relogin, o restartOpts, sched restartWait) int {
	conn, err := rl.login(ctx)
	if err != nil {
		env.Errorf("%v", err)
		return cli.ExitConnect
	}
	who := displayTarget(env.Target)
	var hostKey string
	if info := InfoOf(conn); info != nil && len(info.HostKey) > 0 {
		hostKey = auth.Fingerprint(info.HostKey)
	}
	in, err := hostd.QueryRestart(ctx, conn)
	if err != nil {
		conn.Close()
		env.Errorf("restart: %s", restartText(err))
		return cli.ExitError
	}
	if !in.Supported {
		conn.Close()
		env.Errorf("restart: %s cannot restart its computer: %s", who, restartText(&hostd.RestartError{Code: in.Code, Message: in.Error, Hint: in.Hint}))
		return cli.ExitError
	}
	newPassword := !in.Relogin && !(o.wait && in.Pairable)
	if !in.Unattended {
		env.Errorf("note: %s runs as an app under a user's account: it is reachable again only after someone logs in and RemoHop starts; without unattended access it does not come back by itself", who)
	}
	if in.Force {
		env.Errorf("note: %s is locked: restarting it closes its open applications without saving", who)
	}
	if newPassword {
		env.Errorf("note: this run logged in with %s's temporary password, which changes when it restarts: you will need the new one to connect again", who)
	}
	if !in.Unattended || in.Force || newPassword {
		switch {
		case o.yes:
		case o.confirm == nil:
			conn.Close()
			env.Errorf("restart: not restarted: add --yes to restart %s anyway", who)
			return cli.ExitUsage
		case !o.confirm(fmt.Sprintf("Restart %s?", who)):
			conn.Close()
			env.Errorf("restart: not restarted")
			return cli.ExitError
		}
	}
	if o.wait && !in.Relogin && in.Pairable {
		// Log in again with a pairing, kept in memory for this run: the
		// temporary password goes with the restart.
		if p, err := hostd.PairForRestart(ctx, conn); err == nil {
			rl.pairing = p
		} else {
			newPassword = true
			env.Errorf("note: the host did not pair (%v): you may need its new password to connect again", err)
		}
	}
	asked := time.Now()
	in, err = hostd.Restart(ctx, conn, in.Force)
	conn.Close()
	if err != nil {
		env.Errorf("restart: %s", restartText(err))
		return cli.ExitError
	}
	fmt.Fprintf(env.Stdout, "%s is restarting (in %d seconds)\n", who, (in.DelayMS+999)/1000)
	if !o.wait {
		return cli.ExitOK
	}
	fmt.Fprintf(env.Stdout, "waiting for %s to come back (at most %s)\n", who, sched.limit)
	back, err := waitBack(ctx, asked, sched, rl.login, restartedCheck(in))
	if err != nil {
		if newPassword && auth.CodeOf(err) == auth.CodeAuthFailed {
			err = errNewPassword
		}
		env.Errorf("restart: %s", restartText(err))
		return cli.ExitError
	}
	defer back.Close()
	if hostKey != "" {
		if info := InfoOf(back); info == nil || auth.Fingerprint(info.HostKey) != hostKey {
			env.Errorf("restart: %v: %s came back with another identity", ErrHostKeyChanged, who)
			return cli.ExitError
		}
	}
	fmt.Fprintf(env.Stdout, "%s is back after %s\n", who, time.Since(asked).Round(time.Second))
	return cli.ExitOK
}

// restartedCheck tells, on a new login, whether the host really restarted:
// its boot ID changed since the restart's answer. The same boot with a
// failed outcome for this restart ends the wait with the host's reason;
// the same boot without one is not back yet (the restart is still under
// way, or held up).
func restartedCheck(in *hostd.RestartInfo) func(context.Context, *peer.Conn) (bool, error) {
	return func(ctx context.Context, c *peer.Conn) (bool, error) {
		if in.Boot == "" {
			return true, nil // nothing to compare with
		}
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		r, err := hostd.Ping(pctx, c, hostd.PingOptions{Count: 1})
		if err != nil {
			return false, nil // try again later
		}
		if r.Info.Boot != in.Boot {
			return true, nil
		}
		if o := r.Info.Restart; o != nil && o.ID == in.ID {
			return false, &hostd.RestartError{Code: o.Code, Message: o.Error, Hint: o.Hint}
		}
		return false, nil
	}
}

// errRestartTimeout: the host did not come back within the limit.
var errRestartTimeout = errors.New("the host did not come back in time")

// errNotRestarted: logins kept reaching the host as it was before the
// restart.
var errNotRestarted = errors.New("the host answered, but has not restarted")

// waitBack logs in again on the restart schedule until a login reaches the
// restarted host (restarted says, and may end the wait with an error), a
// failure another attempt cannot fix, or the limit.
func waitBack(ctx context.Context, asked time.Time, sched restartWait, login func(context.Context) (*peer.Conn, error),
	restarted func(context.Context, *peer.Conn) (bool, error)) (*peer.Conn, error) {
	deadline := asked.Add(sched.limit)
	next := asked.Add(sched.first)
	var last error
	for {
		if next.After(deadline) {
			next = deadline
		}
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		if !time.Now().Before(deadline) {
			if last != nil {
				return nil, fmt.Errorf("%w (%s; last attempt: %v)", errRestartTimeout, sched.limit, last)
			}
			return nil, fmt.Errorf("%w (%s)", errRestartTimeout, sched.limit)
		}
		lctx, cancel := context.WithDeadline(ctx, deadline)
		conn, err := login(lctx)
		if err == nil {
			back, rerr := restarted(lctx, conn)
			cancel()
			if back {
				return conn, nil
			}
			conn.Close()
			if rerr != nil {
				return nil, rerr
			}
			last = errNotRestarted
		} else {
			cancel()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if restartFinal(err) {
				return nil, err
			}
			// An attempt that the limit cut short says nothing new: keep
			// what the attempts before it found (the host answering as it
			// was, most usefully).
			if last == nil || time.Now().Before(deadline) {
				last = err
			}
		}
		next = time.Now().Add(sched.every + rand.N(sched.jitter+1))
	}
}

// restartFinal reports whether a failed login after a restart is not worth
// repeating: the host's key changed, or it refused the credential.
func restartFinal(err error) bool {
	if errors.Is(err, ErrHostKeyChanged) || errors.Is(err, ErrNoCredential) {
		return true
	}
	switch auth.CodeOf(err) {
	case auth.CodeAuthFailed, auth.CodeDenied, auth.CodeUnknownToken, auth.CodeUnknownKey, auth.CodeNoPassword,
		auth.CodeWrongHost, auth.CodeBadVersion:
		return true
	}
	return false
}

// restartText explains a refused restart.
func restartText(err error) string {
	e, ok := errors.AsType[*hostd.RestartError](err)
	if !ok {
		return err.Error()
	}
	why := map[string]string{
		hostd.RestartNoControl:    "this machine may not control the host (its owner did not allow input for this session)",
		hostd.RestartNotPermitted: "the host's account may not restart the computer",
		hostd.RestartUnsupported:  "the host cannot restart its computer",
		hostd.RestartBusy:         "a restart is already under way",
		hostd.RestartChanged:      "the computer locked or unlocked meanwhile; ask again",
		hostd.RestartFailed:       "the restart failed",
	}[e.Code]
	switch {
	case why == "":
		return e.Message
	case e.Message != "" && e.Code != hostd.RestartNoControl:
		return why + ": " + e.Message
	}
	return why
}
