package dial

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
)

const restartUsage = `Usage: remohop restart TARGET [--wait]
       remohop <ID> restart [--wait]

Restart the host's computer. This machine's session must be allowed to
control the host (the host's input feature); the host's owner is not asked
again. The host answers, then restarts about 5 seconds later.

A host that is only the desktop app (or ` + "`remohop host`" + `) under a user's
account is reachable again only after someone logs in and RemoHop starts;
without unattended access (` + "`remohop service install`" + `) it does not come
back by itself. The command says so before it asks.

  --wait   wait for the host to come back: log in again 20 seconds after
           the restart, then every 10 to 15 seconds, for at most 10
           minutes, with the same credential (the saved pairing or key,
           or the password typed for this run) and the same host key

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
		env.Errorf("usage: remohop restart TARGET [--wait]")
		return cli.ExitUsage
	}
	env.Target = cli.NormalizeTarget(target)
	defer env.Close()
	return runRestart(ctx, env, rest)
}

// runRestart is `remohop <ID> restart [--wait]`.
func runRestart(ctx context.Context, env *cli.Env, args []string) int {
	fs := newFlags(env, "restart", restartUsage)
	wait := fs.Bool("wait", false, "")
	if err := fs.Parse(args); err != nil {
		return cli.ExitUsage
	}
	if fs.NArg() > 0 {
		env.Errorf("usage: remohop restart TARGET [--wait]")
		return cli.ExitUsage
	}
	return restartWith(ctx, env, restartLogin(env), *wait, defaultRestartWait)
}

// restartLogin logs in to env.Target as any command does, and again after
// the restart with the same credential: the password typed for this run,
// if the host asked for one, is kept in memory for that.
func restartLogin(env *cli.Env) func(context.Context) (*peer.Conn, error) {
	opts := OptionsFromEnv(env)
	var typed string
	if prompt := opts.Prompt; prompt != nil {
		opts.Prompt = func(ctx context.Context, req PromptRequest) (string, error) {
			pw, err := prompt(ctx, req)
			if err == nil {
				typed = pw
			}
			return pw, err
		}
	}
	return func(ctx context.Context) (*peer.Conn, error) {
		o := opts
		if typed != "" {
			o.Password = typed
		}
		if err := rendezvousFirst(env.Target, o); err != nil {
			return nil, err
		}
		return Dial(ctx, env.Target, o)
	}
}

func restartWith(ctx context.Context, env *cli.Env, login func(context.Context) (*peer.Conn, error), wait bool, sched restartWait) int {
	conn, err := login(ctx)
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
		env.Errorf("restart: %s cannot restart its computer: %s", who, restartText(&hostd.RestartError{Code: in.Code, Message: in.Error}))
		return cli.ExitError
	}
	if !in.Unattended {
		env.Errorf("note: %s runs as an app under a user's account: it is reachable again only after someone logs in and RemoHop starts; without unattended access it does not come back by itself", who)
	}
	asked := time.Now()
	in, err = hostd.Restart(ctx, conn)
	conn.Close()
	if err != nil {
		env.Errorf("restart: %s", restartText(err))
		return cli.ExitError
	}
	fmt.Fprintf(env.Stdout, "%s is restarting (in %d seconds)\n", who, (in.DelayMS+999)/1000)
	if !wait {
		return cli.ExitOK
	}
	fmt.Fprintf(env.Stdout, "waiting for %s to come back (at most %s)\n", who, sched.limit)
	back, err := waitBack(ctx, asked, sched, login)
	if err != nil {
		env.Errorf("restart: %v", err)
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

// errRestartTimeout: the host did not come back within the limit.
var errRestartTimeout = errors.New("the host did not come back in time")

// waitBack logs in again on the restart schedule until it works, a failure
// another attempt cannot fix, or the limit.
func waitBack(ctx context.Context, asked time.Time, sched restartWait, login func(context.Context) (*peer.Conn, error)) (*peer.Conn, error) {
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
		cancel()
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if restartFinal(err) {
			return nil, err
		}
		last = err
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
	}[e.Code]
	switch {
	case why == "":
		return e.Message
	case e.Message != "" && e.Code != hostd.RestartNoControl:
		return why + ": " + e.Message
	}
	return why
}
