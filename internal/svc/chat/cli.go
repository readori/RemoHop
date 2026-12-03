package chat

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/hostd"
)

const usage = `Usage: remohop chat TARGET
       remohop TARGET chat

Chat with the person at the host TARGET. Each line you type is sent when
you press Enter; the host's messages print as they arrive. End with
Ctrl-D (end of input) or Ctrl-C.

A message is at most 2000 characters, and the host takes at most a few
messages a second. The host's owner can switch chat off with
` + "`remohop config feature chat off`" + `. Messages are kept in memory only, on
both ends: nothing is written to disk.

The person at a host answers in the RemoHop app, or with ` + "`remohop host chat`" + `.`

const hostUsage = `Usage: remohop host chat [--to N]

Read and answer the chat messages of the viewers connected to the host
running on this machine (` + "`remohop host`" + `). Messages print as
"N NAME> text", N being the viewer's session; what has arrived since the
host started prints first. Each line you type goes to the viewer who wrote
last, or to session N after "/to N" (or --to N).

Lines starting with "/" are commands:
  /to N    answer session N from now on
  /list    list the conversations
  /quit    leave (Ctrl-D does the same)

Messages are kept in the host's memory only, never on disk or in its log.`

func init() {
	cli.Register(&cli.Command{
		Name:    "chat",
		Summary: "chat with the person at a host",
		Usage:   usage,
		Run: func(ctx context.Context, env *cli.Env, args []string) int {
			if len(args) == 0 || strings.HasPrefix(args[0], "-") {
				env.Errorf("chat: name the host: remohop chat TARGET")
				return cli.ExitUsage
			}
			env.Target = cli.NormalizeTarget(args[0])
			defer env.Close()
			return runChat(ctx, env, args[1:])
		},
		RemoteRun: runChat,
	})
	hostd.RegisterSubcommand("chat", runHostChat)
	hostd.RegisterControl("chat-read", func(_ *hostd.Host, args json.RawMessage) (any, error) {
		var a readArgs
		if len(args) > 0 {
			if err := json.Unmarshal(args, &a); err != nil {
				return nil, err
			}
		}
		return Default.since(a.After), nil
	})
	hostd.RegisterControl("chat-send", func(_ *hostd.Host, args json.RawMessage) (any, error) {
		var a sendArgs
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, err
		}
		m, err := Default.Send(a.Session, a.Text)
		if err != nil {
			return nil, err
		}
		return m, nil
	})
}

type readArgs struct {
	After uint64 `json:"after"`
}

type sendArgs struct {
	Session int    `json:"session"`
	Text    string `json:"text"`
}

// readResult is the threads with only their messages after a number.
type readResult struct {
	Threads []Thread `json:"threads"`
}

func (h *Hub) since(after uint64) readResult {
	ts := h.Threads()
	for i := range ts {
		ms := ts[i].Messages[:0]
		for _, m := range ts[i].Messages {
			if m.N > after {
				ms = append(ms, m)
			}
		}
		ts[i].Messages = ms
	}
	return readResult{Threads: ts}
}

// printText writes one message: the prefix, then the text with every line
// passed through the terminal sanitiser and continuation lines indented.
func printText(w io.Writer, prefix, text string) {
	for i, line := range strings.Split(text, "\n") {
		if i > 0 {
			prefix = strings.Repeat(" ", len(prefix))
		}
		fmt.Fprintf(w, "%s%s\n", prefix, cli.Sanitize(line))
	}
}

// lines reads stdin into a channel, closed at end of input.
func lines(r io.Reader) <-chan string {
	ch := make(chan string)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64<<10), MaxMessage)
		for sc.Scan() {
			ch <- sc.Text()
		}
	}()
	return ch
}

func runChat(ctx context.Context, env *cli.Env, args []string) int {
	fs := cli.NewFlagSet(env, "chat", usage)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cli.ExitOK
		}
		return cli.ExitUsage
	}
	if fs.NArg() > 0 {
		env.Errorf("chat: unexpected argument %q (see `remohop help chat`)", fs.Arg(0))
		return cli.ExitUsage
	}
	conn, err := env.Conn(ctx)
	if err != nil {
		env.Errorf("%v", err)
		return cli.ExitConnect
	}
	c, err := Open(ctx, conn)
	if err != nil {
		env.Errorf("%v", err)
		return cli.ExitError
	}
	defer c.Close()
	fmt.Fprintf(env.Stderr, "chat with %s: type a message and press Enter; Ctrl-D ends.\n", cli.Sanitize(env.Target))
	in := lines(env.Stdin)
	for {
		select {
		case <-ctx.Done():
			return cli.ExitOK
		case m, ok := <-c.Messages():
			if !ok {
				if err := c.Err(); errors.Is(err, ErrOff) {
					env.Errorf("%v", err)
					return cli.ExitError
				}
				fmt.Fprintln(env.Stderr, "chat: the host ended the conversation.")
				return cli.ExitOK
			}
			printText(env.Stdout, m.At.Format("15:04")+" host> ", m.Text)
		case line, ok := <-in:
			if !ok {
				return cli.ExitOK
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := c.Send(sctx, line)
			cancel()
			if err != nil {
				env.Errorf("%v", err)
				if errors.Is(err, ErrOff) || errors.Is(err, ErrClosed) {
					return cli.ExitError
				}
			}
		}
	}
}

func runHostChat(ctx context.Context, env *cli.Env, args []string) int {
	fs := cli.NewFlagSet(env, "host chat", hostUsage)
	to := fs.Int("to", 0, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cli.ExitOK
		}
		return cli.ExitUsage
	}
	if fs.NArg() > 0 {
		env.Errorf("host chat: unexpected argument %q (see `remohop host chat --help`)", fs.Arg(0))
		return cli.ExitUsage
	}
	dir, err := config.Dir()
	if err != nil {
		env.Errorf("host chat: %v", err)
		return cli.ExitError
	}
	return hostChat(ctx, env, *to, 500*time.Millisecond, func(op string, args, out any) error {
		return hostd.ControlCall(dir, op, args, out)
	})
}

// hostChat is `remohop host chat`, with call reaching the host.
func hostChat(ctx context.Context, env *cli.Env, to int, every time.Duration, call func(op string, args, out any) error) int {
	var after uint64
	last := 0 // the session that wrote last
	type seen struct{ open, ended bool }
	known := map[int]seen{}
	mine := map[uint64]bool{}
	poll := func() error {
		var res readResult
		if err := call("chat-read", readArgs{After: after}, &res); err != nil {
			return err
		}
		for _, t := range res.Threads {
			name := cli.Sanitize(t.Name)
			k, had := known[t.Session]
			if !had {
				fmt.Fprintf(env.Stderr, "-- %d %s is in a session\n", t.Session, name)
			}
			if t.Ended && !k.ended {
				fmt.Fprintf(env.Stderr, "-- %d %s: the session ended\n", t.Session, name)
			}
			known[t.Session] = seen{open: t.Open, ended: t.Ended}
			for _, m := range t.Messages {
				after = max(after, m.N)
				if mine[m.N] {
					continue
				}
				if m.From == FromViewer {
					last = t.Session
					printText(env.Stdout, fmt.Sprintf("%d %s> ", t.Session, name), m.Text)
				} else {
					printText(env.Stdout, fmt.Sprintf("%d you> ", t.Session), m.Text)
				}
			}
		}
		return nil
	}
	if err := poll(); err != nil {
		env.Errorf("host chat: %v", err)
		return cli.ExitError
	}
	fmt.Fprintln(env.Stderr, "-- type a line to answer; /to N picks the viewer, /list lists them, Ctrl-D ends")
	in := lines(env.Stdin)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return cli.ExitOK
		case <-tick.C:
			if err := poll(); err != nil {
				env.Errorf("host chat: %v", err)
				return cli.ExitError
			}
		case line, ok := <-in:
			if !ok {
				return cli.ExitOK
			}
			cmd := strings.TrimSpace(line)
			switch {
			case cmd == "":
				continue
			case cmd == "/quit":
				return cli.ExitOK
			case cmd == "/list":
				for id, k := range known {
					state := "chat open"
					switch {
					case k.ended:
						state = "ended"
					case !k.open:
						state = "no chat open"
					}
					fmt.Fprintf(env.Stderr, "-- %d: %s\n", id, state)
				}
				continue
			case strings.HasPrefix(cmd, "/to"):
				n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(cmd, "/to")))
				if err != nil || n <= 0 {
					env.Errorf("host chat: /to takes a session number")
					continue
				}
				to = n
				fmt.Fprintf(env.Stderr, "-- answering session %d\n", to)
				continue
			case strings.HasPrefix(cmd, "/"):
				env.Errorf("host chat: unknown command %q (/to N, /list, /quit)", cli.Sanitize(cmd))
				continue
			}
			target := to
			if target == 0 {
				target = last
			}
			if target == 0 {
				env.Errorf("host chat: nobody has written yet; pick a session with /to N")
				continue
			}
			var m Message
			if err := call("chat-send", sendArgs{Session: target, Text: line}, &m); err != nil {
				env.Errorf("host chat: %v", err)
				continue
			}
			mine[m.N] = true
		}
	}
}
