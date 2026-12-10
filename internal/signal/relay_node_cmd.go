package signal

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
)

// nodeKeyFile holds a relay node's key in its data directory.
const nodeKeyFile = "relay-node.key"

// nodeFlags are the `remohop signal` flags a relay node takes; every
// other flag is the rendezvous server's.
var nodeFlags = []string{"relay-node", "upstream", "upstream-pin", "public-addr", "listen", "data", "relay-ports", "relay-kbps",
	"relay-total-kbps", "relay-max", "show-key", "print-firewall"}

type relayNodeOptions struct {
	upstream, pin, listen, data string
	publicAddr                  string
	ports                       PortRange
	kbps, totalKbps, max        int
	showKey, printFW            bool
}

// runRelayNode is `remohop signal --relay-node`.
func runRelayNode(ctx context.Context, env *cli.Env, fs *flag.FlagSet, o relayNodeOptions) int {
	var other []string
	fs.Visit(func(f *flag.Flag) {
		if !slices.Contains(nodeFlags, f.Name) {
			other = append(other, "--"+f.Name)
		}
	})
	if len(other) > 0 {
		env.Errorf("signal: %s: not for a relay node (it takes %s)", strings.Join(other, ", "), "--upstream, --upstream-pin, --public-addr, --listen, --data, --relay-ports, --relay-kbps, --relay-total-kbps and --relay-max")
		return cli.ExitUsage
	}
	if o.printFW {
		plan, err := firewallPlanFor(o.listen, "off", true, o.ports, "")
		if err != nil {
			env.Errorf("signal: %v", err)
			return cli.ExitUsage
		}
		printFirewall(env.Stdout, plan, osFamily("/etc/os-release"))
		return cli.ExitOK
	}
	dir := o.data
	if dir == "" {
		var err error
		if dir, err = config.SubDir("relay-node"); err != nil {
			env.Errorf("signal: %v", err)
			return cli.ExitError
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		env.Errorf("signal: %v", err)
		return cli.ExitError
	}
	id, err := auth.LoadIdentityFile(filepath.Join(dir, nodeKeyFile))
	if err != nil {
		env.Errorf("signal: %v", err)
		return cli.ExitError
	}
	if o.showKey {
		printNodeKey(env.Stdout, auth.EncodeKey(id.Public()))
		return cli.ExitOK
	}
	if o.upstream == "" || o.pin == "" {
		env.Errorf("signal: a relay node needs --upstream SERVER and --upstream-pin KEY (the server's key, from `remohop signal --show-key` there)")
		return cli.ExitUsage
	}
	pin, err := auth.DecodeKey(o.pin)
	if err != nil {
		env.Errorf("signal: --upstream-pin: %v", err)
		return cli.ExitUsage
	}
	var public netip.AddrPort
	if o.publicAddr != "" {
		var ok bool
		if public, ok = parseNodeAddr(o.publicAddr); !ok {
			env.Errorf("signal: --public-addr %q: want an IP address peers can reach, or IP:PORT", o.publicAddr)
			return cli.ExitUsage
		}
	}
	if o.kbps <= 0 || o.totalKbps <= 0 || o.max <= 0 {
		env.Errorf("signal: the relay limits must be positive")
		return cli.ExitUsage
	}
	host, _, err := net.SplitHostPort(o.listen)
	if err != nil {
		env.Errorf("signal: --listen %q: %v", o.listen, err)
		return cli.ExitUsage
	}
	listen := func() (net.PacketConn, error) { return net.ListenPacket("udp", net.JoinHostPort(host, "0")) }
	maxSessions := o.max
	if o.ports.Lo != 0 {
		listen = PortRangeListener(host, o.ports)
		maxSessions = min(maxSessions, o.ports.Size())
	}
	level := slog.LevelInfo
	if env.Globals.Verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(env.Stderr, &slog.HandlerOptions{Level: level}))
	conn, err := net.ListenPacket("udp", o.listen)
	if err != nil {
		env.Errorf("signal: %v", err)
		return cli.ExitError
	}
	fmt.Fprintf(env.Stdout, "relay node listening on %s for the rendezvous server %s\n", conn.LocalAddr(), o.upstream)
	fmt.Fprintf(env.Stdout, "relay: up to %d sessions, %d kbit/s each, %d kbit/s in total", maxSessions, o.kbps, o.totalKbps)
	if o.ports.Lo != 0 {
		fmt.Fprintf(env.Stdout, ", ports %s\n", o.ports)
	} else {
		fmt.Fprintln(env.Stdout)
		logger.Warn("relay node without --relay-ports: each relayed session gets a random high UDP port, so the firewall must allow all of 1024-65535/udp; use --relay-ports LO-HI to confine them")
	}
	printNodeKey(env.Stdout, auth.EncodeKey(id.Public()))
	err = RunNode(ctx, NodeConfig{Server: o.upstream, Pin: pin, Identity: id, Conn: conn, Listen: listen, PublicAddr: public,
		MaxSessions: maxSessions, Rate: o.kbps * 125, TotalRate: o.totalKbps * 125, Logger: logger})
	if err != nil {
		env.Errorf("signal: %v", err)
		return cli.ExitError
	}
	return cli.ExitOK
}

func printNodeKey(w io.Writer, key string) {
	fmt.Fprintf(w, "relay node key: %s\n", key)
	fmt.Fprintf(w, "on the rendezvous server, add this line to its --relay-nodes file:\n  %s  NAME\n", key)
	fmt.Fprintln(w, "  (NAME: any short name for its logs, e.g. the node's city)")
}
