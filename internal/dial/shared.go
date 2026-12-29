package dial

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/bg"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
)

// One connection for many commands.
//
// `remohop <ID> shell -c ...` used to connect, log in, run one command and
// hang up. A script or an AI agent that works on a computer through such
// commands connected hundreds of times an hour, and the computer it worked
// on showed a device that came and went all day.
//
// So commands that follow one another share a connection, as ssh's
// ControlMaster does it. The second command to a host within a few minutes
// starts a background process (`remohop shared-connection`) that logs in
// and keeps the session; it and the later ones open their streams through
// that process, over a local channel (internal/hostd, local.go), without a
// login of their own. A single command connects by itself, as before: it
// leaves no process behind, and nobody connected at the other end.
//
// The connection stays until one side ends it:
//
//   - here: `remohop <ID> disconnect`, `remohop stop`, switching
//     keep-connection off, or forgetting the host;
//   - at the host: its Disconnect, a revoked pairing, or anything else it
//     hangs up with a reason for. The process ends then and does not log in
//     again by itself.
//
// When the connection is lost (the network, sleep, a host that restarts)
// the process logs in again, for sharedGiveUp at most.
//
// Nothing here gives a command more than it had. Only a login that is
// saved for the host is used, by the same user, who can read it; the
// channel is open to that user alone. The host sees one session and applies
// its rules to every stream of it, as ever.
//
// A command that cannot have the shared connection, for whatever reason,
// connects by itself.

// SettingKeepConnection turns the shared connection off.
const SettingKeepConnection = "keep-connection"

// keepConnectionEnv set to 0 does the same for one command.
const keepConnectionEnv = "REMOHOP_KEEP_CONNECTION"

const (
	sharedKind    = "connection"        // in `remohop ps`
	sharedCommand = "shared-connection" // the background process
)

// Variables for tests.
var (
	// sharedAfter: a command within this time of the last one starts the
	// shared connection.
	sharedAfter = 10 * time.Minute
	// sharedCheck is how often the process looks whether it should end.
	sharedCheck = 5 * time.Second
	// sharedGiveUp is how long a lost connection is tried for.
	sharedGiveUp = 10 * time.Minute
	// sharedStart is how long a command waits for the process to listen.
	sharedStart = 5 * time.Second
	// sharedShort: a process that vanished without a word before this age
	// was killed with the command that started it (see killed).
	sharedShort = 30 * time.Second
	// startShared starts the process.
	startShared = func(s shared) error {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		argv := []string{exe}
		if s.signal != "" {
			argv = append(argv, "--signal", s.signal)
		}
		_, err = bg.StartDetached(append(argv, sharedCommand, s.target), s.dir)
		return err
	}
)

// sharedKilledFor is how long commands connect by themselves after the
// process was found killed.
const sharedKilledFor = time.Hour

// sharable are the commands that may use a shared connection: those that
// ask something of the host and finish. The others hold a connection for
// as long as they run anyway (forwards, mounts, vpn, desktop, ...), take
// streams the host opens, or are about the login itself (pair, restart).
var sharable = map[string]bool{
	"shell": true, "spawn": true, "jobs": true, "logs": true, "kill": true,
	"cp": true, "sync": true, "ls": true, "send": true,
	"screenshot": true, "click": true, "move": true, "type": true, "press": true, "scroll": true,
	"info": true, "limits": true, "ping": true,
}

func init() {
	config.RegisterSetting(config.Setting{Key: SettingKeepConnection, Default: "on", Validate: config.ValidateOnOff,
		Help: "commands to the same host that follow one another share one connection, which stays until `remohop <ID> disconnect` or until the host ends it"})
	cli.Register(&cli.Command{Name: sharedCommand, Summary: "keep a connection for other commands (started by them)", Hidden: true, Run: runShared,
		Usage: "Usage: remohop " + sharedCommand + " TARGET\n\nStarted by commands that share a connection; not meant to be run by hand.\n"})
	cli.Register(&cli.Command{Name: "disconnect", Summary: "end the connection that commands to a host share", Usage: disconnectUsage, Remote: true, Run: runDisconnect})
	bg.End[sharedKind] = endShared
}

const disconnectUsage = `Usage: remohop <ID> disconnect

End the connection to a host that commands share.

A second command to the same host within 10 minutes starts a connection in
the background that later commands use, so that they start at once and the
host sees one connection instead of one for each command. It needs a saved
login (` + "`remohop <ID> pair`" + `) and stays until this command, until the host
disconnects it, or until this computer is switched off. ` + "`remohop ps`" + ` lists it.

It does not touch what holds a connection of its own: forwards, mounts, the
desktop app, ` + "`remohop mcp`" + `.

To have every command connect by itself, as before:
  remohop config set keep-connection off
or for one command, REMOHOP_KEEP_CONNECTION=0.

Example:
  remohop office disconnect
`

// shared names a shared connection.
type shared struct {
	dir    string // the settings folder
	target string // canonical
	signal string // --signal of the command
	name   string // the local channel's name
}

// sharedFor is the shared connection for commands like this one: to the
// same host, over the same rendezvous server, with the same RemoHop
// environment (which can change how a connection is made).
func sharedFor(dir, target, signal string, environ []string) shared {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00", target, signal)
	var env []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case !strings.HasPrefix(name, "REMOHOP_"), strings.HasPrefix(name, "REMOHOP_BG_"),
			name == "REMOHOP_CONFIG_DIR", name == "REMOHOP_QUIET", name == keepConnectionEnv:
		default:
			env = append(env, kv)
		}
	}
	slices.Sort(env)
	h.Write([]byte(strings.Join(env, "\x00")))
	return shared{dir: dir, target: target, signal: signal, name: "shared-" + hex.EncodeToString(h.Sum(nil)[:6])}
}

// file is one of the connection's files in the run folder.
func (s shared) file(ext string) string { return filepath.Join(s.dir, "run", s.name+ext) }

// recent reports whether a command connected to the host a moment ago.
func (s shared) recent() bool {
	fi, err := os.Stat(s.file(".last"))
	return err == nil && time.Since(fi.ModTime()) < sharedAfter
}

// note remembers that a command connected now.
func (s shared) note() {
	if _, err := config.SubDir("run"); err == nil {
		os.WriteFile(s.file(".last"), nil, 0o600)
	}
}

// killed reports whether the process, when last started, was ended from
// outside after a moment: some programs end everything a command has
// started once the command is done. Starting it again for each command
// would leave the host a dead session every time, which it notices only
// after some twenty seconds.
func (s shared) killed() bool {
	b, err := os.ReadFile(s.file(".run"))
	fi, serr := os.Stat(s.file(".run"))
	var started time.Time
	if err != nil || serr != nil || started.UnmarshalText(b) != nil {
		return false
	}
	return fi.ModTime().Sub(started) < sharedShort && time.Since(fi.ModTime()) < sharedKilledFor
}

// What a command says first on the channel, and what it hears.
type sharedHello struct {
	Version string `json:"version"`
	// End asks the process to end the connection.
	End bool `json:"end,omitempty"`
}

type sharedReply struct {
	OK   bool  `json:"ok"`
	Info *Info `json:"info,omitempty"`
	// Error is why there is no connection. Direct says that the command
	// should try by itself: it may ask its user for a password, or is of
	// another version.
	Error  string `json:"error,omitempty"`
	Direct bool   `json:"direct,omitempty"`
}

// keepsConnections reports whether commands may share connections.
func keepsConnections() bool {
	if os.Getenv(keepConnectionEnv) == "0" {
		return false
	}
	v, err := config.Get(SettingKeepConnection)
	return err == nil && config.Bool(v, true)
}

// savedLogin reports whether p can be logged in to without anybody typing.
func savedLogin(p Peer) bool {
	return p.HostKey != "" && (p.Paired() || p.KeyLogin || p.SavedPassword())
}

// dialCommand is the session a command runs on: the shared one, or its own.
func dialCommand(ctx context.Context, env *cli.Env, opts Options) (*peer.Conn, error) {
	s, ok := sharedOf(env, opts)
	if ok {
		if conn, err := s.use(ctx); conn != nil || err != nil {
			return conn, err
		}
	}
	conn, err := Dial(ctx, env.Target, opts)
	if ok && err == nil {
		s.note()
	}
	return conn, err
}

// sharedOf is the shared connection a command may use, if it may.
func sharedOf(env *cli.Env, opts Options) (s shared, ok bool) {
	if !sharable[env.Command] || opts.Password != "" || opts.TOTPCode != "" || env.Globals.Verbose || !keepsConnections() {
		return s, false
	}
	d, err := newDialer(opts)
	if err != nil {
		return s, false
	}
	t, err := d.resolve(env.Target)
	if err != nil || !savedLogin(t.saved) {
		return s, false
	}
	return sharedFor(d.dir, t.canonical, opts.Signal, os.Environ()), true
}

// use returns a command's connection through the shared one, starting that
// if it is time; nil and no error when the command has to connect by
// itself.
func (s shared) use(ctx context.Context) (*peer.Conn, error) {
	c, err := hostd.DialLocal(s.dir, s.name)
	if err != nil {
		if !s.recent() || s.killed() || startShared(s) != nil {
			return nil, nil
		}
		for deadline := time.Now().Add(sharedStart); err != nil; c, err = hostd.DialLocal(s.dir, s.name) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if time.Now().After(deadline) {
				return nil, nil
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	link, rep, err := s.ask(ctx, c, sharedHello{Version: cli.Version})
	switch {
	case ctx.Err() != nil:
		if link != nil {
			link.Close("")
		}
		return nil, ctx.Err()
	case err != nil:
		return nil, nil
	case !rep.OK || rep.Info == nil:
		link.Close("")
		if rep.Direct || rep.Error == "" {
			return nil, nil
		}
		return nil, errors.New(rep.Error)
	}
	conn := link.Conn(s.target)
	conn.SetValue(infoKey{}, rep.Info)
	return conn, nil
}

// ask opens the channel on c and says hello. The answer comes when the
// process has a connection, or has none for sure.
func (s shared) ask(ctx context.Context, c net.Conn, hello sharedHello) (*hostd.LocalLink, sharedReply, error) {
	var rep sharedReply
	jctx, cancel := context.WithTimeout(ctx, sharedStart)
	link, err := hostd.JoinLocal(jctx, c)
	cancel()
	if err != nil {
		return nil, rep, err
	}
	if err := link.Ask(ctx, hello, &rep); err != nil {
		link.Close("")
		return nil, rep, err
	}
	return link, rep, nil
}

// endShared asks the process in describes to end.
func endShared(in bg.Info) error {
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	s := shared{dir: dir, target: in.Target, name: in.Channel}
	c, err := hostd.DialLocal(s.dir, s.name)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), sharedStart)
	defer cancel()
	link, _, err := s.ask(ctx, c, sharedHello{Version: cli.Version, End: true})
	if link != nil {
		link.Close("")
	}
	return err
}

func runDisconnect(_ context.Context, env *cli.Env, args []string) int {
	if len(args) > 0 {
		env.Errorf("disconnect: unexpected argument %q", args[0])
		return cli.ExitUsage
	}
	d, err := newDialer(Options{})
	if err != nil {
		env.Errorf("disconnect: %v", err)
		return cli.ExitError
	}
	t, err := d.resolve(env.Target)
	if err != nil {
		env.Errorf("disconnect: %v", err)
		return cli.ExitUsage
	}
	infos, err := bg.List()
	if err != nil {
		env.Errorf("disconnect: %v", err)
		return cli.ExitError
	}
	n := 0
	for _, in := range infos {
		if in.Kind != sharedKind || in.Target != t.canonical {
			continue
		}
		if err := bg.Stop(in.PID); err != nil {
			env.Errorf("disconnect: %v", err)
			return cli.ExitError
		}
		n++
	}
	if n == 0 {
		fmt.Fprintf(env.Stdout, "no shared connection to %s\n", t.display)
		return cli.ExitOK
	}
	fmt.Fprintf(env.Stdout, "disconnected from %s\n", t.display)
	return cli.ExitOK
}

// ---- The background process ----

// sharer keeps the connection and lends it to commands.
type sharer struct {
	shared
	log *slog.Logger
	// end ends the process; why is for its log.
	end func(why string)

	mu    sync.Mutex
	conn  *peer.Conn
	err   error         // why the last attempt failed
	ready chan struct{} // closed when conn or err holds; new while an attempt is made
	users int           // commands on the connection
	stale string        // set: end when no command uses the connection
	kick  chan struct{} // try again now
	asked bool          // the host asks its owner before it lets this machine in
}

func runShared(ctx context.Context, env *cli.Env, args []string) int {
	if len(args) != 1 {
		env.Errorf("usage: remohop %s TARGET", sharedCommand)
		return cli.ExitUsage
	}
	dir, err := config.Dir()
	if err == nil {
		_, err = config.SubDir("run")
	}
	if err != nil {
		env.Errorf("%v", err)
		return cli.ExitError
	}
	s := sharedFor(dir, args[0], env.Globals.Signal, os.Environ())
	// The log of the last run stays: it says why the connection ended.
	log := slog.Default()
	if f, err := os.OpenFile(s.file(".log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err == nil {
		defer f.Close()
		log = slog.New(slog.NewTextHandler(f, nil))
	}
	if err := serveShared(ctx, s, Options{Signal: s.signal, Logger: log}, log); err != nil {
		log.Error("no shared connection", "err", err)
		return cli.ExitError
	}
	return cli.ExitOK
}

// serveShared serves s until its connection has ended for good.
func serveShared(ctx context.Context, s shared, opts Options, log *slog.Logger) error {
	ln, err := s.listen()
	if ln == nil {
		return err // or somebody serves it already
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	h := &sharer{shared: s, log: log, ready: make(chan struct{}), kick: make(chan struct{}, 1),
		end: func(why string) { cancel(errors.New(why)) }}

	started, _ := time.Now().MarshalText()
	os.WriteFile(s.file(".run"), started, 0o600)
	defer os.Remove(s.file(".run"))
	defer bg.Ready(bg.Info{Kind: sharedKind, Target: s.target, Detail: "shared by commands", Channel: s.name}, "")()

	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { h.serve(ctx, c) })
		}
	})
	wg.Go(func() { h.watch(ctx) })
	h.keep(ctx, opts)
	if why := context.Cause(ctx); why != nil {
		log.Info("the shared connection ends", "why", why)
	}
	// Commands that wait for an answer get it; no new ones come.
	ln.Close()
	cancel(errors.New("the connection has ended"))
	wg.Wait()
	return nil
}

// listen takes the channel; nil when somebody else serves it.
func (s shared) listen() (net.Listener, error) {
	unlock, err := config.Lock(s.file(""))
	if err != nil {
		return nil, err
	}
	defer unlock()
	if c, err := hostd.DialLocal(s.dir, s.name); err == nil {
		c.Close()
		return nil, nil
	}
	return hostd.ListenLocal(s.dir, s.name)
}

// keep holds the connection until ctx ends or there is no point in it any
// more.
func (h *sharer) keep(ctx context.Context, opts Options) {
	opts.Notify = func(msg string) {
		if strings.Contains(msg, "approval") {
			h.mu.Lock()
			h.asked = true
			h.mu.Unlock()
		}
	}
	const minWait, maxWait = time.Second, 30 * time.Second
	wait, had, lost := minWait, false, time.Time{}
	for {
		conn, err := Dial(ctx, h.target, opts)
		h.decide(conn, err)
		if err != nil {
			h.mu.Lock()
			asked := h.asked
			h.mu.Unlock()
			// Not to be tried again without somebody asking for it: the
			// first attempt, a login that is refused, a login the host's
			// owner is asked about.
			if ctx.Err() != nil || !had || asked || refused(err) || time.Since(lost) > sharedGiveUp {
				h.log.Info("no connection", "err", err)
				os.Remove(h.file(".last"))
				return
			}
			h.log.Info("no connection; trying again", "err", err, "in", wait)
			select {
			case <-ctx.Done():
				return
			case <-h.kick:
			case <-time.After(wait):
				h.undecide()
			}
			wait = min(wait*2, maxWait)
			continue
		}
		had, wait = true, minWait
		h.log.Info("connected", "target", h.target)
		select {
		case <-ctx.Done():
			conn.Close()
			return
		case <-conn.Done():
		}
		reason, byHost := peer.ClosedByPeer(conn)
		conn.Close() // frees a relay
		if byHost && reason != hostShuttingDown {
			// The host's owner disconnected it, or the pairing was
			// revoked, or a grant ran out: logging straight back in
			// would undo that. The next command may, as ever.
			h.log.Info("the host ended the connection", "reason", reason)
			os.Remove(h.file(".last"))
			h.decide(nil, errors.New("the host ended the connection: "+reason))
			return
		}
		h.log.Info("the connection was lost; connecting again")
		h.undecide()
		lost = time.Now()
	}
}

// hostShuttingDown is what a host says when it stops or restarts.
const hostShuttingDown = "host shutting down"

// refused reports whether a login failed in a way that another attempt
// does not change.
func refused(err error) bool {
	switch auth.CodeOf(err) {
	case "", auth.CodeBusy, auth.CodeProtocol:
		return errors.Is(err, ErrNoCredential) || errors.Is(err, ErrHostKeyChanged)
	}
	return true
}

// decide says how an attempt ended to the commands that wait for it.
func (h *sharer) decide(conn *peer.Conn, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.conn, h.err = conn, err
	select {
	case <-h.ready:
	default:
		close(h.ready)
	}
}

// undecide: an attempt is being made; whoever asks now waits for it.
func (h *sharer) undecide() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.undecideLocked()
}

func (h *sharer) undecideLocked() {
	select {
	case <-h.ready:
		h.conn, h.err, h.ready = nil, nil, make(chan struct{})
	default:
	}
}

// session returns the connection for a command, waiting for the attempt
// under way, or for a new one if the last one failed.
func (h *sharer) session(ctx context.Context) (*peer.Conn, error) {
	h.mu.Lock()
	select {
	case <-h.ready:
		if h.err != nil {
			h.undecideLocked()
			select {
			case h.kick <- struct{}{}:
			default:
			}
		} else if h.conn.Context().Err() != nil {
			h.undecideLocked() // lost just now; keep connects again
		}
	default:
	}
	ready := h.ready
	h.mu.Unlock()
	select {
	case <-ready:
	case <-ctx.Done():
		// Decided at the last moment, or the process ends.
		select {
		case <-ready:
		default:
			return nil, context.Cause(ctx)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn == nil && h.err == nil {
		return nil, errors.New("the connection was lost")
	}
	return h.conn, h.err
}

// serve lends the connection to one command.
func (h *sharer) serve(ctx context.Context, c net.Conn) {
	hctx, cancel := context.WithTimeout(ctx, sharedStart)
	link, err := hostd.AcceptLocal(hctx, c)
	var hello sharedHello
	var reply func(any) error
	if err == nil {
		defer link.Close("the shared connection has ended")
		reply, err = link.Answer(hctx, &hello)
	}
	cancel()
	if err != nil {
		return
	}
	// refuse gives the command time to read the answer: closing the
	// channel at once could overtake it.
	refuse := func(r sharedReply) {
		reply(r)
		select {
		case <-link.Done():
		case <-time.After(2 * time.Second):
		}
	}
	switch {
	case hello.End:
		os.Remove(h.file(".last")) // the next command is a first one again
		refuse(sharedReply{OK: true})
		h.end("asked to")
		return
	case hello.Version != cli.Version:
		h.retire("a command of version " + hello.Version + " came")
		refuse(sharedReply{Direct: true})
		return
	}
	defer h.leave()
	h.enter()
	conn, err := h.session(ctx)
	if err != nil {
		refuse(sharedReply{Error: err.Error(), Direct: refused(err) || ctx.Err() != nil})
		return
	}
	if reply(sharedReply{OK: true, Info: InfoOf(conn)}) == nil {
		link.Relay(conn)
	}
}

func (h *sharer) enter() {
	h.mu.Lock()
	h.users++
	h.mu.Unlock()
}

func (h *sharer) leave() {
	h.mu.Lock()
	h.users--
	stale := h.stale
	last := h.users == 0
	h.mu.Unlock()
	if last && stale != "" {
		h.end(stale)
	}
}

// retire ends the process as soon as no command uses the connection.
func (h *sharer) retire(why string) {
	h.enter()
	h.mu.Lock()
	if h.stale == "" {
		h.stale = why
	}
	h.mu.Unlock()
	h.leave()
}

// watch ends the process when it should not be there any more: the user
// switched shared connections off, forgot the host or replaced the
// login, or put another version of this program in place.
func (h *sharer) watch(ctx context.Context) {
	exe, _ := os.Executable()
	was, _ := os.Stat(exe)
	saved, ok := h.savedPeer(Peer{})
	if !ok {
		h.end("no saved login for the host")
		return
	}
	tick := time.NewTicker(sharedCheck)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			os.Chtimes(h.file(".run"), now, now) // still here (killed)
		}
		if v, err := config.Get(SettingKeepConnection); err == nil && !config.Bool(v, true) {
			h.end("switched off")
			return
		}
		p, ok := h.savedPeer(saved)
		if !ok {
			h.end("the saved login is gone")
			return
		}
		if p.HostKey != saved.HostKey || p.TokenID != saved.TokenID {
			h.retire("the saved login was replaced")
		}
		if is, err := os.Stat(exe); was != nil && err == nil && (is.Size() != was.Size() || !is.ModTime().Equal(was.ModTime())) {
			h.retire("the program was replaced")
		}
	}
}

// savedPeer is the host's entry in the store (last, if the store cannot
// be read just now); ok is false when there is no login in it.
func (h *sharer) savedPeer(last Peer) (p Peer, ok bool) {
	st, err := OpenStore(h.dir)
	if err != nil {
		return last, true
	}
	p, found, err := st.Get(h.target)
	if err != nil {
		return last, true
	}
	return p, found && savedLogin(p)
}
